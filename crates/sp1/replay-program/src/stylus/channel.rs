// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

use std::sync::{Arc, Mutex};

use arbutil::evm::api::Gas;

/// A rendezvous between replay's coroutine and a stylus coroutine: the protocol is strict
/// request/response, so each direction holds at most one message in flight.
#[derive(Default)]
pub struct EvmChannel {
    request: Option<EvmRequest>,
    response: Option<EvmResponse>,
}

impl EvmChannel {
    pub fn new() -> Arc<Mutex<Self>> {
        Arc::new(Mutex::new(Self::default()))
    }

    pub fn post_request(&mut self, request: EvmRequest) {
        let previous = self.request.replace(request);
        assert!(previous.is_none(), "evm request still in flight");
    }

    pub fn peek_request(&self) -> Option<EvmRequest> {
        self.request.clone()
    }

    pub fn mark_request_handled(&mut self) {
        self.request = None;
    }

    pub fn post_response(&mut self, response: EvmResponse) {
        let previous = self.response.replace(response);
        assert!(previous.is_none(), "evm response still in flight");
    }

    pub fn take_response(&mut self) -> Option<EvmResponse> {
        self.response.take()
    }
}

/// An EVM API call a stylus program needs replay to answer.
#[derive(Clone)]
pub struct EvmRequest {
    pub req_type: u32,
    pub req_data: Vec<u8>,
}

/// Replay's answer, priced with the gas the operation cost.
#[derive(Clone)]
pub struct EvmResponse {
    pub result: Vec<u8>,
    pub raw_data: Vec<u8>,
    pub cost: Gas,
}

#[cfg(test)]
mod tests {
    use super::*;

    fn response(tag: u8) -> EvmResponse {
        EvmResponse {
            result: vec![tag],
            raw_data: vec![tag, tag],
            cost: Gas(tag as u64),
        }
    }

    #[test]
    fn take_consumes_the_response() {
        let mut channel = EvmChannel::default();
        channel.post_response(response(1));
        assert_eq!(channel.take_response().unwrap().result, vec![1]);
        assert!(channel.take_response().is_none());
    }

    #[test]
    #[should_panic(expected = "evm response still in flight")]
    fn double_post_response_panics() {
        let mut channel = EvmChannel::default();
        channel.post_response(response(1));
        channel.post_response(response(2));
    }

    #[test]
    fn peek_does_not_consume_and_mark_does() {
        let mut channel = EvmChannel::default();
        channel.post_request(EvmRequest {
            req_type: 7,
            req_data: vec![9],
        });
        assert_eq!(channel.peek_request().unwrap().req_type, 7);
        assert_eq!(channel.peek_request().unwrap().req_type, 7);
        channel.mark_request_handled();
        assert!(channel.peek_request().is_none());
    }

    #[test]
    #[should_panic(expected = "evm request still in flight")]
    fn double_post_request_panics() {
        let mut channel = EvmChannel::default();
        channel.post_request(EvmRequest {
            req_type: 1,
            req_data: vec![],
        });
        channel.post_request(EvmRequest {
            req_type: 2,
            req_data: vec![],
        });
    }
}
