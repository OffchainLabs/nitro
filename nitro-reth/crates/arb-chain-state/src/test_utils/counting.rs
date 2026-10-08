// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
//! A resolver that counts, so a test can show what a read cost.

use alloy_primitives::B256;
use arb_da_provider::{PreimageType, Preimages};

use crate::{PreimageError, PreimageResolver};

/// Counts resolutions, so a test can show a read was served from cache.
pub struct CountingResolver {
    inner: Preimages,
    pub calls: usize,
}

impl CountingResolver {
    pub fn new(inner: Preimages) -> Self {
        Self { inner, calls: 0 }
    }
}

impl PreimageResolver for CountingResolver {
    fn resolve_typed_preimage(
        &mut self,
        preimage_type: PreimageType,
        hash: B256,
    ) -> Result<Vec<u8>, PreimageError> {
        self.calls += 1;
        self.inner.resolve_typed_preimage(preimage_type, hash)
    }
}
