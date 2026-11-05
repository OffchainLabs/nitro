// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

use std::sync::{Arc, Mutex};

use arbutil::evm::{
    api::{EVM_API_METHOD_REQ_OFFSET, EvmApiMethod, Gas, VecReader},
    req::RequestHandler,
};

use super::{EvmChannel, EvmRequest, EvmResponse, ResumeInput, Suspend};
use crate::yielder::Yielder;

/// Serves a stylus program's EVM API calls by handing them to replay: it posts the request on
/// the channel, suspends the coroutine, and wakes up holding the response.
pub struct ReplayRequestor {
    channel: Arc<Mutex<EvmChannel>>,
    yielder: Option<Yielder<ResumeInput, Suspend>>,
}

impl ReplayRequestor {
    pub fn new(channel: Arc<Mutex<EvmChannel>>) -> Self {
        Self {
            channel,
            yielder: None,
        }
    }

    pub fn set_yielder(&mut self, yielder: Yielder<ResumeInput, Suspend>) {
        assert!(self.yielder.is_none());
        self.yielder = Some(yielder);
    }

    fn post_request(&mut self, request: EvmRequest) {
        self.channel.lock().expect("lock").post_request(request);
    }

    fn await_response(&mut self) -> EvmResponse {
        self.take_response().unwrap_or_else(|| {
            self.yielder
                .as_ref()
                .expect("yielder is set before the entrypoint runs")
                .suspend(Suspend::EvmRequest);
            self.take_response()
                .expect("coroutine resumed without a response")
        })
    }

    fn take_response(&self) -> Option<EvmResponse> {
        self.channel.lock().expect("lock").take_response()
    }
}

impl RequestHandler<VecReader> for ReplayRequestor {
    fn request(
        &mut self,
        req_type: EvmApiMethod,
        req_data: impl AsRef<[u8]>,
    ) -> (Vec<u8>, VecReader, Gas) {
        self.post_request(EvmRequest {
            req_type: req_type as u32 + EVM_API_METHOD_REQ_OFFSET,
            req_data: req_data.as_ref().to_vec(),
        });

        let response = self.await_response();
        (
            response.result,
            VecReader::new(response.raw_data),
            response.cost,
        )
    }
}

#[cfg(test)]
mod tests {
    use arbutil::evm::api::DataReader;

    use super::*;

    /// The response is pre-posted because there is no event loop to answer a suspend: without
    /// it, `request` would try to yield. The test covers tagging and unpacking, not scheduling.
    #[test]
    fn requestor_round_trips_through_the_channel() {
        let channel = EvmChannel::new();
        channel.lock().unwrap().post_response(EvmResponse {
            result: vec![42],
            raw_data: vec![1, 2, 3],
            cost: Gas(5),
        });

        let mut requestor = ReplayRequestor::new(channel.clone());
        let (result, reader, cost) = requestor.request(EvmApiMethod::GetBytes32, [8u8]);

        assert_eq!(result, vec![42]);
        assert_eq!(reader.slice(), &[1, 2, 3]);
        assert_eq!(cost, Gas(5));

        let sent = channel.lock().unwrap().peek_request().unwrap();
        assert_eq!(
            sent.req_type,
            EvmApiMethod::GetBytes32 as u32 + EVM_API_METHOD_REQ_OFFSET
        );
        assert_eq!(sent.req_data, vec![8]);
    }
}
