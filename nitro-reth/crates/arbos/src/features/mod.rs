// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
use std::marker::PhantomData;

use alloy_primitives::U256;
use arb_storage::{StorageBackedBigUint, StorageBackend, SystemStateBackend};

mod error;
pub use error::FeaturesError;

const INCREASED_CALLDATA: usize = 0;

/// Feature flags backed by a storage BigUint used as a bitmask.
pub struct Features<'a, D> {
    features: StorageBackedBigUint,
    // fn-pointer keeps Features Send + Sync now that State<D> holds a non-Sync state hook.
    _phantom: PhantomData<fn() -> &'a mut revm::database::State<D>>,
}

pub fn open_features<'a, D>(base_key: alloy_primitives::B256, offset: u64) -> Features<'a, D> {
    Features {
        features: StorageBackedBigUint::new(base_key, offset),
        _phantom: PhantomData,
    }
}

impl<D> Features<'_, D> {
    /// Sets the calldata-pricing feature bit, returning the resulting bitmask
    /// so callers can price the write by value.
    pub fn set_calldata_price_increase<B: StorageBackend>(
        &self,
        backend: &mut B,
        enabled: bool,
    ) -> Result<U256, FeaturesError> {
        self.set_bit(backend, INCREASED_CALLDATA, enabled)
    }

    pub fn is_increased_calldata_price_enabled<B: SystemStateBackend>(
        &self,
        backend: &mut B,
    ) -> Result<bool, FeaturesError> {
        self.is_set(backend, INCREASED_CALLDATA)
    }

    fn set_bit<B: StorageBackend>(
        &self,
        backend: &mut B,
        index: usize,
        enabled: bool,
    ) -> Result<U256, FeaturesError> {
        let mut val = self.features.get(backend)?;
        if enabled {
            val |= U256::from(1) << index;
        } else {
            val &= !(U256::from(1) << index);
        }
        self.features.set(backend, val)?;
        Ok(val)
    }

    fn is_set<B: SystemStateBackend>(
        &self,
        backend: &mut B,
        index: usize,
    ) -> Result<bool, FeaturesError> {
        let val = self.features.get(backend)?;
        Ok((val >> index) & U256::from(1) != U256::ZERO)
    }
}
