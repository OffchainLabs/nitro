// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
use std::sync::Arc;

use alloy_primitives::B256;
use parking_lot::{Mutex, RwLock};

#[derive(Default)]
struct FinalityMarkers {
    safe: Option<B256>,
    finalized: Option<B256>,
    validated: Option<B256>,
}

#[derive(Default)]
pub(crate) struct FinalityTracker {
    markers: Mutex<FinalityMarkers>,
    validated_watcher: Mutex<Option<Arc<RwLock<B256>>>>,
}

impl FinalityTracker {
    pub(crate) fn markers(&self) -> (Option<B256>, Option<B256>, Option<B256>) {
        let markers = self.markers.lock();
        (markers.safe, markers.finalized, markers.validated)
    }

    pub(crate) fn update(
        &self,
        safe: Option<B256>,
        finalized: Option<B256>,
        validated: Option<B256>,
    ) {
        let mut markers = self.markers.lock();
        if safe.is_some() {
            markers.safe = safe;
        }
        if finalized.is_some() {
            markers.finalized = finalized;
        }
        if validated.is_some() {
            markers.validated = validated;
        }
    }

    pub(crate) fn publish_validated(&self, validated: Option<B256>) {
        if let Some(hash) = validated
            && let Some(watcher) = self.validated_watcher.lock().as_ref()
        {
            *watcher.write() = hash;
        }
    }

    pub(crate) fn attach_validated_watcher(&self, watcher: Arc<RwLock<B256>>) {
        *self.validated_watcher.lock() = Some(watcher);
    }
}
