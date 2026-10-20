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
use reth_tasks::TaskExecutor;
use reth_trie_common::{TrieInputSorted, prefix_set::TriePrefixSets, updates::TrieUpdates};
use reth_trie_parallel::root::ParallelStateRoot;

use crate::error::LauncherError;

static PARALLEL_STATE_ROOT: OnceLock<ParallelStateRootFn> = OnceLock::new();

type ParallelStateRootFn = Box<
    dyn Fn(Arc<TrieInputSorted>, TriePrefixSets) -> Result<(B256, TrieUpdates), LauncherError>
        + Send
        + Sync,
>;

pub fn install_parallel_state_root<N: ProviderNodeTypes>(
    provider_factory: ProviderFactory<N>,
    runtime: TaskExecutor,
) -> eyre::Result<()> {
    let compute: ParallelStateRootFn = Box::new(move |overlay, prefix_sets| {
        let factory = DbTipOverlayFactory {
            factory: provider_factory.clone(),
            overlay,
        };
        ParallelStateRoot::new(factory, prefix_sets, runtime.clone())
            .incremental_root_with_updates()
            .map_err(LauncherError::from)
    });
    PARALLEL_STATE_ROOT
        .set(compute)
        .map_err(|_| eyre!("parallel state root already initialized"))
}

pub fn compute_parallel_state_root(
    overlay: Arc<TrieInputSorted>,
    prefix_sets: TriePrefixSets,
) -> Result<(B256, TrieUpdates), LauncherError> {
    let compute = PARALLEL_STATE_ROOT
        .get()
        .ok_or(LauncherError::ParallelStateRootNotInitialized)?;
    compute(overlay, prefix_sets)
}

/// Applies an overlay on top of whatever block the DB is at, without reverts.
///
/// reth's `OverlayStateProviderFactory` anchors overlays to a block hash; the
/// producer's overlay is relative to the live DB tip instead.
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
