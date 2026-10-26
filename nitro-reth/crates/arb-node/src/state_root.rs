// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
use std::sync::{Arc, OnceLock};

use alloy_primitives::B256;
use eyre::eyre;
use reth_provider::{
    DBProvider, DatabaseProviderFactory, DatabaseProviderROFactory, ProviderFactory,
    ProviderResult, StorageSettingsCache,
    providers::{OverlayStateProvider, ProviderNodeTypes},
};
use reth_trie::StateRoot;
use reth_trie_common::{TrieInputSorted, prefix_set::TriePrefixSets, updates::TrieUpdates};

use crate::error::LauncherError;

static SERIAL_STATE_ROOT: OnceLock<StateRootFn> = OnceLock::new();

type StateRootFn = Box<
    dyn Fn(Arc<TrieInputSorted>, TriePrefixSets) -> Result<(B256, TrieUpdates), LauncherError>
        + Send
        + Sync,
>;

/// Installs the serial state root for produced blocks. reth v2.4 removed `ParallelStateRoot` and
/// made its state-root task engine-private.
pub fn install_serial_state_root<N: ProviderNodeTypes>(
    provider_factory: ProviderFactory<N>,
) -> eyre::Result<()> {
    let compute: StateRootFn = Box::new(move |overlay, prefix_sets| {
        let provider = DbTipOverlayFactory {
            factory: provider_factory.clone(),
            overlay,
        }
        .database_provider_ro()?;
        StateRoot::new(&provider, &provider)
            .with_prefix_sets(prefix_sets)
            .root_with_updates()
            .map_err(|err| LauncherError::Provider(err.into()))
    });
    SERIAL_STATE_ROOT
        .set(compute)
        .map_err(|_| eyre!("state root already initialized"))
}

pub fn compute_serial_state_root(
    overlay: Arc<TrieInputSorted>,
    prefix_sets: TriePrefixSets,
) -> Result<(B256, TrieUpdates), LauncherError> {
    let compute = SERIAL_STATE_ROOT
        .get()
        .ok_or(LauncherError::StateRootNotInitialized)?;
    compute(overlay, prefix_sets)
}

#[derive(Clone)]
struct DbTipOverlayFactory<F> {
    factory: F,
    overlay: Arc<TrieInputSorted>,
}

impl<F> DatabaseProviderROFactory for DbTipOverlayFactory<F>
where
    F: DatabaseProviderFactory<Provider: DBProvider + StorageSettingsCache>,
{
    type Provider = OverlayStateProvider<F::Provider>;

    fn database_provider_ro(&self) -> ProviderResult<Self::Provider> {
        let provider = self.factory.database_provider_ro()?;
        let is_v2 = provider.cached_storage_settings().is_v2();
        Ok(OverlayStateProvider::new(
            provider,
            Arc::clone(&self.overlay.nodes),
            Arc::clone(&self.overlay.state),
            is_v2,
        ))
    }
}
