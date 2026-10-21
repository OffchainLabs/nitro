// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

//! Communication primitives between the coroutines and the event loop.

use std::marker::PhantomData;

use corosensei::Yielder;

/// A single-threaded `Send` yielder: corosensei's own `Yielder` is not `Send`, but wasmer's
/// `FunctionEnv` payload must be. SP1 is single-threaded, so smuggling the pointer is sound.
#[derive(Copy, Clone)]
pub struct SendYielder<Input, Yield> {
    yielder: u64,
    _phantom: PhantomData<(Input, Yield)>,
}

impl<Input, Yield> std::ops::Deref for SendYielder<Input, Yield> {
    type Target = Yielder<Input, Yield>;

    fn deref(&self) -> &Self::Target {
        self.yielder()
    }
}

impl<Input, Yield> SendYielder<Input, Yield> {
    pub fn new(yielder: &Yielder<Input, Yield>) -> Self {
        Self {
            yielder: yielder as *const _ as u64,
            _phantom: PhantomData,
        }
    }

    pub fn yielder(&self) -> &Yielder<Input, Yield> {
        unsafe { &*(self.yielder as *const _) }
    }
}

/// What replay's coroutine asks of the event loop when it suspends.
#[derive(Debug, Clone, PartialEq, Eq, Hash)]
pub enum MainYieldMessage {
    RunLastChild,
}
