// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
use std::sync::{Arc, OnceLock};

use alloy_primitives::B256;
use eyre::eyre;
use reth_chain_state::{AnchoredTrieInput, ComputedTrieData, DeferredTrieData, LazyOverlay};
use reth_provider::{
    ProviderFactory,
    providers::{OverlayStateProviderFactory, ProviderNodeTypes},
};
use reth_tasks::TaskExecutor;
use reth_trie_common::{TrieInputSorted, prefix_set::TriePrefixSets, updates::TrieUpdates};
use reth_trie_db::ChangesetCache;
use reth_trie_parallel::root::ParallelStateRoot;

use crate::error::LauncherError;

static STATE_ROOT_COMPUTERS: OnceLock<StateRootComputers> = OnceLock::new();

type StateRootFn = Box<
    dyn Fn(Arc<TrieInputSorted>, TriePrefixSets) -> Result<(B256, TrieUpdates), LauncherError>
        + Send
        + Sync,
>;

pub struct StateRootComputers {
    parallel: StateRootFn,
}

impl StateRootComputers {
    pub fn install<N: ProviderNodeTypes>(
        provider_factory: ProviderFactory<N>,
        changeset_cache: ChangesetCache,
        runtime: TaskExecutor,
    ) -> eyre::Result<()> {
        let computers = Self {
            parallel: Self::parallel(provider_factory, changeset_cache, runtime),
        };
        STATE_ROOT_COMPUTERS
            .set(computers)
            .map_err(|_| eyre!("state root computers already initialized"))
    }

    fn parallel<N: ProviderNodeTypes>(
        provider_factory: ProviderFactory<N>,
        changeset_cache: ChangesetCache,
        runtime: TaskExecutor,
    ) -> StateRootFn {
        Box::new(move |overlay, prefix_sets| {
            let factory =
                OverlayStateProviderFactory::new(provider_factory.clone(), changeset_cache.clone())
                    .with_lazy_overlay(Some(anchored_overlay(overlay)));
            ParallelStateRoot::new(factory, prefix_sets, runtime.clone())
                .incremental_root_with_updates()
                .map_err(LauncherError::from)
        })
    }

    fn get() -> Result<&'static Self, LauncherError> {
        STATE_ROOT_COMPUTERS
            .get()
            .ok_or(LauncherError::ParallelStateRootNotInitialized)
    }
}

pub fn compute_parallel_state_root(
    overlay: Arc<TrieInputSorted>,
    prefix_sets: TriePrefixSets,
) -> Result<(B256, TrieUpdates), LauncherError> {
    (StateRootComputers::get()?.parallel)(overlay, prefix_sets)
}

fn anchored_overlay(overlay: Arc<TrieInputSorted>) -> LazyOverlay {
    let anchor_hash = B256::ZERO;
    let computed = ComputedTrieData {
        hashed_state: Arc::clone(&overlay.state),
        trie_updates: Arc::clone(&overlay.nodes),
        anchored_trie_input: Some(AnchoredTrieInput {
            anchor_hash,
            trie_input: overlay,
        }),
    };
    LazyOverlay::new(anchor_hash, vec![DeferredTrieData::ready(computed)])
}
