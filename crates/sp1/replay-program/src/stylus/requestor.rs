// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

use arbutil::evm::{
    api::{EVM_API_METHOD_REQ_OFFSET, EvmApiMethod, Gas, VecReader},
    req::RequestHandler,
};
use wasmer_vm::install_unwinder;

use super::{EvmRequest, ResumeInput, Suspend, coroutine::install_trap_unwinder};
use crate::yielder::Yielder;

/// The stylus coroutine's own yielder is the `RequestHandler`: `request` serves an EVM API
/// call by suspending the coroutine carrying the request, and wakes up holding the response.
/// The impl lives here, not in `yielder`, to keep that module free of EVM specifics.
pub type ReplayRequestor = Yielder<ResumeInput, Suspend>;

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

        install_unwinder(None);
        let response = self
            .suspend(Suspend::EvmRequest(request))
            .response
            .expect("coroutine resumed without a response");
        install_trap_unwinder(Yielder::new(self));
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
            let mut requestor = ReplayRequestor::new(yielder);
            let result = requestor.request(EvmApiMethod::GetBytes32, [8u8]);
            // The unwinder slot is global: don't leak this stack's callback past the test.
            install_unwinder(None);
            result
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
