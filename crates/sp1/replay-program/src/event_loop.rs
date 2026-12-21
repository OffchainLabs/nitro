// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

//! The orchestration multiplexing replay's coroutine with the stylus coroutines it launches.

use corosensei::CoroutineResult;

use crate::replay::{self, RunLastProgram};

/// Runs replay.wasm to completion and halts.
pub fn run(wasmu: &'static [u8]) -> ! {
    let mut replay = replay::coroutine(wasmu);
    let mut result = None;

    loop {
        match replay.resume(result) {
            CoroutineResult::Yield(RunLastProgram {
                coroutine,
                response,
            }) => {
                // SAFETY: the program sits on the launched-program stack in replay's `HostEnv`,
                // which replay cannot touch while suspended here, and which only grows under a
                // hostio that replay reaches by returning from this resume.
                result = Some(unsafe { &mut *coroutine }.resume(response));
            }
            CoroutineResult::Return(()) => {
                unreachable!("replay's coroutine never returns (see `replay::coroutine`)")
            }
        }
    }
}
