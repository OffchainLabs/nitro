// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
//! A resolver that counts, so a test can show what a read cost.

use std::cell::Cell;

use alloy_primitives::B256;
use arb_da_provider::{PreimageType, Preimages};

use crate::{PreimageError, PreimageResolver};

/// Counts resolutions, so a test can show a read was served from cache.
pub struct CountingResolver<'a> {
    inner: &'a Preimages,
    pub calls: Cell<usize>,
}

impl<'a> CountingResolver<'a> {
    pub fn new(inner: &'a Preimages) -> Self {
        Self {
            inner,
            calls: Cell::new(0),
        }
    }
}

impl PreimageResolver for CountingResolver<'_> {
    fn resolve_typed_preimage(
        &self,
        preimage_type: PreimageType,
        hash: B256,
    ) -> Result<Vec<u8>, PreimageError> {
        self.calls.set(self.calls.get() + 1);
        self.inner.resolve_typed_preimage(preimage_type, hash)
    }
}
