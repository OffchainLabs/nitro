// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
//! A resolver that counts, so a test can show what a read cost.

use std::cell::Cell;

use alloy_primitives::B256;
use arb_da_provider::{PreimageType, Preimages};

use crate::{PreimageError, PreimageResolver};

/// Counts resolutions, so a test can show a read was served from cache.
pub struct CountingResolver {
    inner: Preimages,
    calls: Cell<usize>,
}

impl CountingResolver {
    pub fn new(inner: Preimages) -> Self {
        Self {
            inner,
            calls: Cell::new(0),
        }
    }

    /// How many resolutions have been asked of this resolver so far.
    pub fn calls(&self) -> usize {
        self.calls.get()
    }
}

impl PreimageResolver for CountingResolver {
    fn resolve_typed_preimage(
        &self,
        preimage_type: PreimageType,
        hash: B256,
    ) -> Result<Vec<u8>, PreimageError> {
        self.calls.set(self.calls.get() + 1);
        self.inner.resolve_typed_preimage(preimage_type, hash)
    }
}
