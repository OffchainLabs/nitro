// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

use arbutil::evm::{
    api::{EVM_API_METHOD_REQ_OFFSET, EvmApiMethod, Gas, VecReader},
    req::RequestHandler,
};
use wasmer_vm::install_unwinder;

use super::{EvmRequest, EvmResponse, Suspend, coroutine::install_trap_unwinder};
use crate::yielder::Yielder;

/// The stylus coroutine's own yielder is the `RequestHandler`: `request` serves an EVM API
/// call by suspending the coroutine carrying the request, and wakes up holding the response.
/// The impl lives here, not in `yielder`, to keep that module free of EVM specifics.
pub type ReplayRequestor = Yielder<Option<EvmResponse>, Suspend>;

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
    use std::sync::Mutex;

    use arbutil::evm::api::DataReader;
    use corosensei::{Coroutine, CoroutineResult};
    use wasmer_vm::raise_user_trap;

    use super::*;

    /// Wasmer's unwinder slot is process-global and cargo runs tests on parallel threads:
    /// every test that touches the slot serializes on this lock.
    static UNWINDER_SLOT: Mutex<()> = Mutex::new(());

    /// Runs `request` inside a real coroutine and plays the event loop by hand: catch the
    /// suspended request, resume with a response, and check both survive the round trip.
    #[test]
    fn request_round_trips_through_a_suspend() {
        let _slot = UNWINDER_SLOT.lock().unwrap();
        let mut coroutine = Coroutine::new(|yielder, _: Option<EvmResponse>| {
            let mut requestor = ReplayRequestor::new(yielder);
            let result = requestor.request(EvmApiMethod::GetBytes32, [8u8]);
            // The unwinder slot is global: don't leak this stack's callback past the test.
            install_unwinder(None);
            result
        });

        let CoroutineResult::Yield(Suspend::EvmRequest(sent)) = coroutine.resume(None) else {
            panic!("expected the requestor to suspend with an evm request");
        };
        assert_eq!(
            sent.req_type,
            EvmApiMethod::GetBytes32 as u32 + EVM_API_METHOD_REQ_OFFSET
        );
        assert_eq!(sent.req_data, vec![8]);

        let response = Some(EvmResponse {
            result: vec![42],
            raw_data: vec![1, 2, 3],
            cost: Gas(5),
        });
        let CoroutineResult::Return((result, reader, cost)) = coroutine.resume(response) else {
            panic!("expected the entrypoint to finish");
        };
        assert_eq!(result, vec![42]);
        assert_eq!(reader.slice(), &[1, 2, 3]);
        assert_eq!(cost, Gas(5));
    }

    /// The unwinder slot must track the running coroutine: a parent suspends on an EVM
    /// request, another program runs to completion meanwhile, and the woken parent then
    /// traps. The trap must suspend the parent through its own callback — a stale or
    /// missing one would run the finished coroutine's callback or panic inside wasmer.
    #[test]
    fn trap_after_another_coroutine_ran_reaches_the_parents_callback() {
        let _slot = UNWINDER_SLOT.lock().unwrap();

        let mut parent: Coroutine<Option<EvmResponse>, Suspend, ()> =
            Coroutine::new(|yielder, _| {
                install_trap_unwinder(Yielder::new(yielder));
                let mut requestor = ReplayRequestor::new(yielder);
                let _ = requestor.request(EvmApiMethod::GetBytes32, [1u8]);
                unsafe { raise_user_trap("deliberate test trap".into()) }
            });
        let mut child: Coroutine<Option<EvmResponse>, Suspend, ()> = Coroutine::new(|_, _| {
            install_unwinder(Some(Box::new(move |_| {
                unreachable!();
            })));
        });

        let CoroutineResult::Yield(Suspend::EvmRequest(_)) = parent.resume(None) else {
            panic!("expected the parent to suspend with an evm request");
        };
        let CoroutineResult::Return(()) = child.resume(None) else {
            panic!("expected the child to run to completion");
        };

        let response = Some(EvmResponse {
            result: vec![],
            raw_data: vec![],
            cost: Gas(0),
        });
        let CoroutineResult::Yield(Suspend::Unwind(_)) = parent.resume(response) else {
            panic!("expected the trap to suspend the parent");
        };
    }
}
