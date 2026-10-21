// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

//! Communication primitives between the coroutines and the event loop.

use corosensei::Yielder;

/// A single-threaded `Send` yielder: corosensei's own `Yielder` is not `Send`, but wasmer's
/// `FunctionEnv` payload must be. SP1 is single-threaded, so smuggling the pointer is sound.
#[derive(Copy, Clone)]
pub struct SendYielder {
    yielder: u64,
}

impl std::ops::Deref for SendYielder {
    type Target = Yielder<(), YieldRequest>;

    fn deref(&self) -> &Self::Target {
        self.yielder()
    }
}

impl SendYielder {
    pub fn new(yielder: &Yielder<(), YieldRequest>) -> Self {
        Self {
            yielder: yielder as *const _ as u64,
        }
    }

    pub fn yielder(&self) -> &Yielder<(), YieldRequest> {
        unsafe { &*(self.yielder as *const _) }
    }
}

/// What replay's coroutine requests of the event loop when it suspends.
#[derive(Debug, Clone, PartialEq, Eq, Hash)]
pub enum YieldRequest {
    RunLastCothread,
}
