// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

use std::sync::{Arc, Mutex};

use arbutil::evm::{
    api::{EVM_API_METHOD_REQ_OFFSET, EvmApiMethod, Gas, VecReader},
    req::RequestHandler,
};

use super::{CothreadInput, CothreadYield, MessageFromCothread, MessageQueue, MessageToCothread};
use crate::yielder::Yielder;

pub struct CothreadRequestor {
    queue: Arc<Mutex<MessageQueue>>,
    yielder: Option<Yielder<CothreadInput, CothreadYield>>,
}

impl CothreadRequestor {
    pub fn new(queue: Arc<Mutex<MessageQueue>>) -> Self {
        Self {
            queue,
            yielder: None,
        }
    }

    pub fn set_yielder(&mut self, yielder: Yielder<CothreadInput, CothreadYield>) {
        assert!(self.yielder.is_none());
        self.yielder = Some(yielder);
    }

    pub fn send_from_cothread(&mut self, msg: MessageFromCothread) {
        self.queue.lock().expect("lock").send_from_cothread(msg);
    }

    fn wait_next_message(&mut self) -> MessageToCothread {
        self.read_response().unwrap_or_else(|| {
            self.yielder.as_ref().unwrap().suspend(None);
            self.read_response()
                .expect("cothread resumed without a response")
        })
    }

    fn read_response(&self) -> Option<MessageToCothread> {
        self.queue.lock().expect("lock").read_to_cothread()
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

#[cfg(test)]
mod tests {
    use arbutil::evm::api::DataReader;

    use super::*;

    /// The response is pre-queued because there is no event loop to answer a suspend: without
    /// it, `request` would try to yield. The test covers tagging and unpacking, not scheduling.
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
