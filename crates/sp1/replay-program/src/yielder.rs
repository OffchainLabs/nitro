// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

//! Communication primitives between the coroutines and the event loop.

use std::marker::PhantomData;

/// A single-threaded `Send` yielder: corosensei's own `Yielder` is not `Send`, but wasmer's
/// `FunctionEnv` payload must be. SP1 is single-threaded, so smuggling the pointer is sound.
pub struct Yielder<Input, Yield> {
    yielder: u64,
    _phantom: PhantomData<(Input, Yield)>,
}

impl<Input, Yield> Copy for Yielder<Input, Yield> {}

impl<Input, Yield> Clone for Yielder<Input, Yield> {
    fn clone(&self) -> Self {
        *self
    }
}

impl<Input, Yield> std::ops::Deref for Yielder<Input, Yield> {
    type Target = corosensei::Yielder<Input, Yield>;

    fn deref(&self) -> &Self::Target {
        unsafe { &*(self.yielder as *const _) }
    }
}

impl<Input, Yield> Yielder<Input, Yield> {
    pub fn new(yielder: &corosensei::Yielder<Input, Yield>) -> Self {
        Self {
            yielder: yielder as *const _ as u64,
            _phantom: PhantomData,
        }
    }
}

/// What replay's coroutine requests of the event loop when it suspends.
#[derive(Debug, Clone, PartialEq, Eq, Hash)]
pub enum YieldRequest {
    RunLastCothread,
}
