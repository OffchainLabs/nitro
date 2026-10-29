// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

use std::{
    collections::VecDeque,
    sync::{Arc, Mutex},
};

use arbutil::evm::{
    EvmData,
    api::{EVM_API_METHOD_REQ_OFFSET, EvmApiMethod, Gas, VecReader},
    req::{EvmApiRequestor, RequestHandler},
};
use caller_env::wasmer_traits::HasMemory;
use corosensei::Yielder;
use prover::programs::{
    config::PricingParams,
    meter::{GasMeteredMachine, MachineMeter, MeteredMachine},
};
use wasmer::{FunctionEnv, Instance, Memory, Store};
use wasmer_vm::UnwindReason;

use crate::{JitConfig, MeterData};

pub type CothreadYield = Option<UnwindReason>;

/// The cothread-side twin of [`crate::yielder::SendYielder`], with the cothread channel's
/// types; the same single-threaded pointer-smuggling argument makes it sound.
#[derive(Copy, Clone)]
pub struct CothreadYielder {
    yielder: u64,
}

impl std::ops::Deref for CothreadYielder {
    type Target = Yielder<CothreadInput, CothreadYield>;

    fn deref(&self) -> &Self::Target {
        unsafe { &*(self.yielder as *const _) }
    }
}

impl CothreadYielder {
    pub fn new(yielder: &Yielder<CothreadInput, CothreadYield>) -> Self {
        Self {
            yielder: yielder as *const _ as u64,
        }
    }
}

#[derive(Clone)]
pub struct CothreadInput {
    store: usize,
    instance: usize,
    function_env: usize,
}

impl CothreadInput {
    pub fn new(store: &Store, instance: &Instance, function_env: &FunctionEnv<StylusEnv>) -> Self {
        Self {
            store: store as *const _ as usize,
            instance: instance as *const _ as usize,
            function_env: function_env as *const _ as usize,
        }
    }

    #[allow(clippy::mut_from_ref)]
    pub fn store_mut(&self) -> &mut Store {
        unsafe { &mut *(self.store as *mut _) }
    }

    #[allow(clippy::mut_from_ref)]
    pub fn function_env_mut(&self) -> &mut FunctionEnv<StylusEnv> {
        unsafe { &mut *(self.function_env as *mut _) }
    }

    pub fn instance(&self) -> &Instance {
        unsafe { &*(self.instance as *const _) }
    }
}

#[derive(Default)]
pub struct MessageQueue {
    tx: VecDeque<MessageToCothread>,
    rx: VecDeque<MessageFromCothread>,
}

impl MessageQueue {
    pub fn new() -> Arc<Mutex<Self>> {
        Arc::new(Mutex::new(Self::default()))
    }

    pub fn send_from_cothread(&mut self, msg: MessageFromCothread) {
        self.rx.push_back(msg);
    }

    pub fn peek_from_cothread(&self) -> Option<MessageFromCothread> {
        self.rx.front().cloned()
    }

    pub fn mark_read_from_cothread(&mut self) {
        self.rx.pop_front();
        assert!(self.rx.is_empty());
    }

    pub fn send_to_cothread(&mut self, msg: MessageToCothread) {
        self.tx.push_back(msg);
    }

    pub fn read_to_cothread(&mut self) -> Option<MessageToCothread> {
        self.tx.pop_front()
    }
}

pub struct CothreadRequestor {
    queue: Arc<Mutex<MessageQueue>>,
    pub yielder: Option<CothreadYielder>,
}

impl CothreadRequestor {
    pub fn new(queue: Arc<Mutex<MessageQueue>>) -> Self {
        Self {
            queue,
            yielder: None,
        }
    }

    fn send_from_cothread(&mut self, msg: MessageFromCothread) {
        self.queue.lock().expect("lock").send_from_cothread(msg);
    }

    fn wait_next_message(&mut self) -> MessageToCothread {
        const MAX_YIELD_ITERATIONS: usize = 10;
        for _ in 0..MAX_YIELD_ITERATIONS {
            if let Some(msg) = self.queue.lock().expect("lock").read_to_cothread() {
                return msg;
            }
            self.yielder.as_ref().unwrap().suspend(None);
        }
        panic!("did not receive message to cothread after {MAX_YIELD_ITERATIONS} iterations");
    }
}

impl RequestHandler<VecReader> for CothreadRequestor {
    fn request(
        &mut self,
        req_type: EvmApiMethod,
        req_data: impl AsRef<[u8]>,
    ) -> (Vec<u8>, VecReader, Gas) {
        let msg = MessageFromCothread {
            req_type: req_type as u32 + EVM_API_METHOD_REQ_OFFSET,
            req_data: req_data.as_ref().to_vec(),
        };
        self.send_from_cothread(msg);

        let res = self.wait_next_message();
        (res.result, VecReader::new(res.raw_data), res.cost)
    }
}

pub struct StylusEnv {
    pub memory: Option<Memory>,
    pub meter: Option<MeterData>,

    pub calldata: Vec<u8>,
    pub config: JitConfig,
    pub evm_data: EvmData,
    pub outs: Vec<u8>,
    pub evm_api: EvmApiRequestor<VecReader, CothreadRequestor>,
}

impl HasMemory for StylusEnv {
    fn memory(&self) -> Memory {
        self.memory.clone().expect("memory not set in StylusEnv")
    }
}

impl StylusEnv {
    pub fn send_from_cothread(&mut self, msg: MessageFromCothread) {
        self.evm_api.request_handler().send_from_cothread(msg);
    }

    pub fn meter_mut(&mut self) -> &mut MeterData {
        self.meter.as_mut().expect("not metered")
    }

    pub fn meter(&self) -> &MeterData {
        self.meter.as_ref().expect("not metered")
    }
}

impl MeteredMachine for StylusEnv {
    fn ink_left(&self) -> MachineMeter {
        let vm = self.meter();
        match vm.status() {
            0 => MachineMeter::Ready(vm.ink()),
            _ => MachineMeter::Exhausted,
        }
    }

    fn set_meter(&mut self, meter: MachineMeter) {
        let vm = self.meter_mut();
        vm.set_ink(meter.ink());
        vm.set_status(meter.status());
    }
}

impl GasMeteredMachine for StylusEnv {
    fn pricing(&self) -> PricingParams {
        self.config.stylus.pricing
    }
}

#[derive(Clone)]
pub struct MessageToCothread {
    pub result: Vec<u8>,
    pub raw_data: Vec<u8>,
    pub cost: Gas,
}

#[derive(Clone)]
pub struct MessageFromCothread {
    pub req_type: u32,
    pub req_data: Vec<u8>,
}

#[cfg(test)]
mod tests {
    use arbutil::evm::api::DataReader;

    use super::*;

    fn to_msg(tag: u8) -> MessageToCothread {
        MessageToCothread {
            result: vec![tag],
            raw_data: vec![tag, tag],
            cost: Gas(tag as u64),
        }
    }

    #[test]
    fn queue_is_fifo_towards_the_cothread() {
        let mut q = MessageQueue::default();
        q.send_to_cothread(to_msg(1));
        q.send_to_cothread(to_msg(2));
        assert_eq!(q.read_to_cothread().unwrap().result, vec![1]);
        assert_eq!(q.read_to_cothread().unwrap().result, vec![2]);
        assert!(q.read_to_cothread().is_none());
    }

    #[test]
    fn peek_does_not_consume_and_mark_does() {
        let mut q = MessageQueue::default();
        q.send_from_cothread(MessageFromCothread {
            req_type: 7,
            req_data: vec![9],
        });
        assert_eq!(q.peek_from_cothread().unwrap().req_type, 7);
        assert_eq!(q.peek_from_cothread().unwrap().req_type, 7);
        q.mark_read_from_cothread();
        assert!(q.peek_from_cothread().is_none());
    }

    #[test]
    #[should_panic(expected = "assertion failed")]
    fn rendezvous_allows_a_single_inflight_message() {
        let mut q = MessageQueue::default();
        q.send_from_cothread(MessageFromCothread {
            req_type: 1,
            req_data: vec![],
        });
        q.send_from_cothread(MessageFromCothread {
            req_type: 2,
            req_data: vec![],
        });
        q.mark_read_from_cothread();
    }

    #[test]
    fn requestor_round_trips_through_the_queue() {
        let queue = MessageQueue::new();
        queue.lock().unwrap().send_to_cothread(MessageToCothread {
            result: vec![42],
            raw_data: vec![1, 2, 3],
            cost: Gas(5),
        });

        let mut requestor = CothreadRequestor::new(queue.clone());
        let (result, reader, cost) = requestor.request(EvmApiMethod::GetBytes32, [8u8]);

        assert_eq!(result, vec![42]);
        assert_eq!(reader.slice(), &[1, 2, 3]);
        assert_eq!(cost, Gas(5));

        let sent = queue.lock().unwrap().peek_from_cothread().unwrap();
        assert_eq!(
            sent.req_type,
            EvmApiMethod::GetBytes32 as u32 + EVM_API_METHOD_REQ_OFFSET
        );
        assert_eq!(sent.req_data, vec![8]);
    }
}
