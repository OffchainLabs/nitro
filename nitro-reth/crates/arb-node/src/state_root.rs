// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
use std::sync::{Arc, OnceLock, mpsc};

use alloy_primitives::{B256, map::B256Map};
use alloy_rlp::{BufMut, Encodable};
use eyre::eyre;
use reth_engine_tree::tree::TreeConfig;
use reth_execution_errors::StorageRootError;
use reth_metrics::{
    Metrics,
    metrics::{self, Histogram},
};
use reth_provider::{
    DBProvider, DatabaseProviderFactory, DatabaseProviderROFactory, ProviderError, ProviderFactory,
    ProviderResult, StorageSettingsCache,
    providers::{OverlayStateProvider, ProviderNodeTypes},
};
use reth_storage_errors::db::DatabaseError;
use reth_tasks::TaskExecutor;
use reth_trie::{
    HashBuilder, Nibbles, StateRoot, StorageRoot, StorageRootProgress, TRIE_ACCOUNT_RLP_MAX_SIZE,
    TrieType,
    hashed_cursor::HashedCursorFactory,
    metrics::TrieRootMetrics,
    node_iter::{TrieElement, TrieNodeIter},
    prefix_set::{PrefixSet, TriePrefixSets},
    stats::TrieTracker,
    trie_cursor::TrieCursorFactory,
    walker::TrieWalker,
};
use reth_trie_common::{TrieInputSorted, updates::TrieUpdates};

use crate::error::LauncherError;

static STATE_ROOT_COMPUTERS: OnceLock<StateRootComputers> = OnceLock::new();

type StateRootFn = Box<
    dyn Fn(Arc<TrieInputSorted>, TriePrefixSets) -> Result<(B256, TrieUpdates), LauncherError>
        + Send
        + Sync,
>;

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub(crate) enum StateRootStrategy {
    ParallelAfterExecution,
    SerialAfterExecution,
}

impl StateRootStrategy {
    /// reth v2.4 made its state-root task engine-private, so `use_state_root_task` only affects
    /// engine validation, not produced blocks.
    pub(crate) const fn from_config(config: &TreeConfig) -> Self {
        if config.state_root_fallback() {
            Self::SerialAfterExecution
        } else {
            Self::ParallelAfterExecution
        }
    }
}

pub struct StateRootComputers {
    parallel: StateRootFn,
    serial: StateRootFn,
}

impl StateRootComputers {
    pub fn install<N: ProviderNodeTypes>(
        provider_factory: ProviderFactory<N>,
        runtime: TaskExecutor,
    ) -> eyre::Result<()> {
        let computers = Self {
            parallel: Self::parallel(provider_factory.clone(), runtime),
            serial: Self::serial(provider_factory),
        };
        STATE_ROOT_COMPUTERS
            .set(computers)
            .map_err(|_| eyre!("state root computers already initialized"))
    }

    fn parallel<N: ProviderNodeTypes>(
        provider_factory: ProviderFactory<N>,
        runtime: TaskExecutor,
    ) -> StateRootFn {
        let metrics = ParallelStateRootMetrics::default();
        Box::new(move |overlay, prefix_sets| {
            let factory = DbTipOverlayFactory {
                factory: provider_factory.clone(),
                overlay,
            };
            parallel_root_with_updates(factory, prefix_sets, &runtime, &metrics)
        })
    }

    fn serial<N: ProviderNodeTypes>(provider_factory: ProviderFactory<N>) -> StateRootFn {
        Box::new(move |overlay, prefix_sets| {
            let provider = DbTipOverlayFactory {
                factory: provider_factory.clone(),
                overlay,
            }
            .database_provider_ro()?;
            StateRoot::new(&provider, &provider)
                .with_prefix_sets(prefix_sets)
                .root_with_updates()
                .map_err(|err| LauncherError::Provider(err.into()))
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

pub fn compute_serial_state_root(
    overlay: Arc<TrieInputSorted>,
    prefix_sets: TriePrefixSets,
) -> Result<(B256, TrieUpdates), LauncherError> {
    (StateRootComputers::get()?.serial)(overlay, prefix_sets)
}

/// Port of reth v2.3 `ParallelStateRoot::incremental_root_with_updates`, removed in v2.4.
///
/// Storage roots of changed accounts are computed on blocking tasks while the account trie is
/// walked on the calling thread.
fn parallel_root_with_updates<F>(
    factory: F,
    prefix_sets: TriePrefixSets,
    runtime: &TaskExecutor,
    metrics: &ParallelStateRootMetrics,
) -> Result<(B256, TrieUpdates), LauncherError>
where
    F: DatabaseProviderROFactory<Provider: TrieCursorFactory + HashedCursorFactory>
        + Clone
        + Send
        + 'static,
{
    let tracker = TrieTracker::default();
    // Changed accounts and storage prefix sets overlap; the storage prefix set must win.
    let mut storage_root_targets: B256Map<PrefixSet> = prefix_sets
        .account_prefix_set
        .iter()
        .map(|nibbles| (B256::from_slice(&nibbles.pack()), PrefixSet::default()))
        .collect();
    storage_root_targets.extend(prefix_sets.storage_prefix_sets);
    let precomputed_storage_roots = storage_root_targets.len();

    let mut targets: Vec<_> = storage_root_targets.into_iter().collect();
    targets.sort_unstable_by_key(|(address, _)| *address);
    let handle = runtime.handle().clone();
    let mut storage_roots = B256Map::with_capacity_and_hasher(targets.len(), Default::default());
    for (hashed_address, prefix_set) in targets {
        let factory = factory.clone();
        let storage_metrics = metrics.storage_trie.clone();
        let (tx, rx) = mpsc::sync_channel(1);
        drop(handle.spawn_blocking(move || {
            let result = (|| -> Result<_, LauncherError> {
                let provider = factory.database_provider_ro()?;
                Ok(StorageRoot::new_hashed(
                    &provider,
                    &provider,
                    hashed_address,
                    prefix_set,
                    storage_metrics,
                )
                .calculate(true)?)
            })();
            let _ = tx.send(result);
        }));
        storage_roots.insert(hashed_address, rx);
    }

    let mut trie_updates = TrieUpdates::default();
    let provider = factory.database_provider_ro()?;
    let walker = TrieWalker::<_>::state_trie(
        provider
            .account_trie_cursor()
            .map_err(ProviderError::Database)?,
        prefix_sets.account_prefix_set,
    )
    .with_deletions_retained(true);
    let mut account_node_iter = TrieNodeIter::state_trie(
        walker,
        provider
            .hashed_account_cursor()
            .map_err(ProviderError::Database)?,
    );

    let mut missed_leaves = 0u64;
    let mut hash_builder = HashBuilder::default().with_updates(true);
    let mut account_rlp = Vec::with_capacity(TRIE_ACCOUNT_RLP_MAX_SIZE);
    while let Some(node) = account_node_iter
        .try_next()
        .map_err(ProviderError::Database)?
    {
        match node {
            TrieElement::Branch(node) => {
                hash_builder.add_branch(node.key, node.value, node.children_are_in_trie);
            }
            TrieElement::Leaf(hashed_address, account) => {
                let storage_root_result = match storage_roots.remove(&hashed_address) {
                    Some(rx) => rx.recv().map_err(|_| {
                        StorageRootError::Database(DatabaseError::Other(format!(
                            "channel closed for {hashed_address}"
                        )))
                    })??,
                    // Not every intermediate node is stored, so unmodified leaves can be re-added.
                    None => {
                        missed_leaves += 1;
                        StorageRoot::new_hashed(
                            &provider,
                            &provider,
                            hashed_address,
                            Default::default(),
                            metrics.storage_trie.clone(),
                        )
                        .calculate(true)?
                    }
                };

                let StorageRootProgress::Complete(storage_root, _, updates) = storage_root_result
                else {
                    return Err(StorageRootError::Database(DatabaseError::Other(
                        "StorageRoot returned Progress variant in parallel trie calculation"
                            .to_string(),
                    ))
                    .into());
                };
                trie_updates.insert_storage_updates(hashed_address, updates);

                account_rlp.clear();
                account
                    .into_trie_account(storage_root)
                    .encode(&mut account_rlp as &mut dyn BufMut);
                hash_builder.add_leaf(Nibbles::unpack(hashed_address), &account_rlp);
            }
        }
    }

    let root = hash_builder.root();
    let removed_keys = account_node_iter.walker.take_removed_keys();
    trie_updates.finalize(hash_builder, removed_keys, prefix_sets.destroyed_accounts);

    metrics.state_trie.record(tracker.finish());
    metrics
        .parallel
        .precomputed_storage_roots
        .record(precomputed_storage_roots as f64);
    metrics.parallel.missed_leaves.record(missed_leaves as f64);

    Ok((root, trie_updates))
}

struct ParallelStateRootMetrics {
    state_trie: TrieRootMetrics,
    storage_trie: TrieRootMetrics,
    parallel: ParallelTrieMetrics,
}

impl Default for ParallelStateRootMetrics {
    fn default() -> Self {
        Self {
            state_trie: TrieRootMetrics::new(TrieType::State),
            storage_trie: TrieRootMetrics::new(TrieType::Storage),
            parallel: ParallelTrieMetrics::new_with_labels(&[("type", "root")]),
        }
    }
}

#[derive(Metrics)]
#[metrics(scope = "trie_parallel")]
struct ParallelTrieMetrics {
    /// The number of storage roots computed in parallel.
    precomputed_storage_roots: Histogram,
    /// The number of leaves for which we did not pre-compute the storage roots.
    missed_leaves: Histogram,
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
