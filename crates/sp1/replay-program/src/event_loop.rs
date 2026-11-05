// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

//! The orchestration multiplexing replay's coroutine with the stylus coroutines it launches.

use corosensei::CoroutineResult;

use crate::replay::{self, RunLastProgram};

/// Runs replay.wasm to completion and halts.
pub fn run(wasmu: &'static [u8]) -> ! {
    let mut replay = replay::coroutine(wasmu);

    match replay.resume(()) {
        CoroutineResult::Yield(RunLastProgram) => {
            unreachable!("nothing launches stylus programs yet (NIT-6138)")
        }
        CoroutineResult::Return(()) => {
            unreachable!("replay's coroutine never returns (see `replay::coroutine`)")
        }
    }
}
