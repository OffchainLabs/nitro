// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

mod message_queue;
mod requestor;

use arbutil::evm::{EvmData, api::VecReader, req::EvmApiRequestor};
use caller_env::wasmer_traits::HasMemory;
use prover::programs::{
    config::{CompileConfig, PricingParams, StylusConfig},
    meter::{GasMeteredMachine, MachineMeter, MeterData, MeteredMachine},
};
use wasmer::{FunctionEnv, Instance, Memory, Store};
use wasmer_vm::UnwindReason;

pub use message_queue::{MessageFromCothread, MessageQueue, MessageToCothread};
pub use requestor::CothreadRequestor;

pub type CothreadYield = Option<UnwindReason>;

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

/// Data attached to a stylus program's wasmer `FunctionEnv`, shared by its host functions.
/// Provisional: `stylus::WasmEnv` + `HostioInfo` may replace it outright if the `UserHost`
/// adoption spike (NIT-6137) lands.
pub struct StylusEnv {
    pub memory: Option<Memory>,
    pub meter: Option<MeterData>,

    pub calldata: Vec<u8>,
    /// The compile-time config.
    pub compile: CompileConfig,
    /// The runtime config.
    pub config: StylusConfig,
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
        self.config.pricing
    }
}
