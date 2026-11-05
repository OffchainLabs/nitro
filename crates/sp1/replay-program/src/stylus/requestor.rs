// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

use arbutil::evm::{
    api::{EVM_API_METHOD_REQ_OFFSET, EvmApiMethod, Gas, VecReader},
    req::RequestHandler,
};

use super::{EvmRequest, ResumeInput, Suspend};
use crate::yielder::Yielder;

/// Serves a stylus program's EVM API calls by handing them to replay: it suspends the
/// coroutine carrying the request, and wakes up holding the response.
pub struct ReplayRequestor {
    yielder: Option<Yielder<ResumeInput, Suspend>>,
}

impl ReplayRequestor {
    pub(super) fn new() -> Self {
        Self { yielder: None }
    }

    pub fn set_yielder(&mut self, yielder: Yielder<ResumeInput, Suspend>) {
        assert!(self.yielder.is_none());
        self.yielder = Some(yielder);
    }
}

impl RequestHandler<VecReader> for ReplayRequestor {
    fn request(
        &mut self,
        req_type: EvmApiMethod,
        req_data: impl AsRef<[u8]>,
    ) -> (Vec<u8>, VecReader, Gas) {
        let request = EvmRequest {
            req_type: req_type as u32 + EVM_API_METHOD_REQ_OFFSET,
            req_data: req_data.as_ref().to_vec(),
        };

        let response = self
            .yielder
            .as_ref()
            .expect("yielder is set before the entrypoint runs")
            .suspend(Suspend::EvmRequest(request))
            .response
            .expect("coroutine resumed without a response");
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
    use corosensei::{Coroutine, CoroutineResult};

    use super::*;
    use crate::stylus::EvmResponse;

    /// Runs `request` inside a real coroutine and plays the event loop by hand: catch the
    /// suspended request, resume with a response, and check both survive the round trip.
    /// The instance pointer is null because nothing in this test dereferences it.
    #[test]
    fn request_round_trips_through_a_suspend() {
        let mut coroutine = Coroutine::new(|yielder, _: ResumeInput| {
            let mut requestor = ReplayRequestor::new();
            requestor.set_yielder(Yielder::new(yielder));
            requestor.request(EvmApiMethod::GetBytes32, [8u8])
        });

        let input = ResumeInput {
            instance: 0,
            response: None,
        };
        let CoroutineResult::Yield(Suspend::EvmRequest(sent)) = coroutine.resume(input) else {
            panic!("expected the requestor to suspend with an evm request");
        };
        assert_eq!(
            sent.req_type,
            EvmApiMethod::GetBytes32 as u32 + EVM_API_METHOD_REQ_OFFSET
        );
        assert_eq!(sent.req_data, vec![8]);

        let input = ResumeInput {
            instance: 0,
            response: Some(EvmResponse {
                result: vec![42],
                raw_data: vec![1, 2, 3],
                cost: Gas(5),
            }),
        };
        let CoroutineResult::Return((result, reader, cost)) = coroutine.resume(input) else {
            panic!("expected the entrypoint to finish");
        };
        assert_eq!(result, vec![42]);
        assert_eq!(reader.slice(), &[1, 2, 3]);
        assert_eq!(cost, Gas(5));
    }
}
