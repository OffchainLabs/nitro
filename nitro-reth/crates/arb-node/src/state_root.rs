// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
use std::{
    collections::hash_map::Entry,
    mem,
    sync::{
        Arc, OnceLock,
        atomic::{AtomicBool, Ordering},
        mpsc::RecvTimeoutError,
    },
    time::{Duration, Instant},
};

use alloy_consensus::BlockHeader;
use alloy_evm::block::{OnStateHook, StateChangeSource};
use alloy_primitives::{B256, keccak256};
use arb_evm::block_producer::BlockProducerError;
use arb_primitives::ArbPrimitives;
use eyre::eyre;
use parking_lot::Mutex;
use reth_chain_state::{
    AnchoredTrieInput, ComputedTrieData, DeferredTrieData, ExecutedBlock, LazyOverlay,
};
use reth_engine_tree::tree::{PayloadProcessor, TreeConfig, precompile_cache::PrecompileCacheMap};
use reth_evm::ConfigureEvm;
use reth_metrics::{
    Metrics,
    metrics::{self, Counter, Histogram},
};
use reth_provider::{
    DBProvider, DatabaseProviderFactory, DatabaseProviderROFactory, ProviderFactory,
    ProviderResult, StorageSettingsCache,
    providers::{
        OverlayBuilder, OverlayStateProvider, OverlayStateProviderFactory, ProviderNodeTypes,
    },
};
use reth_storage_api::StateProvider;
use reth_tasks::TaskExecutor;
use reth_trie::StateRoot;
use reth_trie_common::{
    HashedPostState, HashedStorage, TrieInputSorted, prefix_set::TriePrefixSets,
    updates::TrieUpdates,
};
use reth_trie_db::ChangesetCache;
use reth_trie_parallel::{
    root::{ParallelStateRoot, ParallelStateRootError},
    state_root_task::{
        StateRootComputeOutcome, StateRootHandle, StateRootMessage, evm_state_to_hashed_post_state,
    },
};
use revm::state::{Account, EvmState};
use tracing::debug;

use crate::error::LauncherError;

const STATE_UPDATE_BATCHES_PER_BLOCK: usize = 32;
const SMALL_BLOCK_TRANSACTIONS: usize = 30;

static STATE_ROOT_COMPUTERS: OnceLock<StateRootComputers> = OnceLock::new();

type StateRootFn = Box<
    dyn Fn(Arc<TrieInputSorted>, TriePrefixSets) -> Result<(B256, TrieUpdates), LauncherError>
        + Send
        + Sync,
>;

type StreamingStateRootFn = Box<
    dyn Fn(Option<LazyOverlay<ArbPrimitives>>, B256, B256, bool) -> StateRootHandle + Send + Sync,
>;

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub(crate) enum StateRootStrategy {
    Streaming,
    ParallelAfterExecution,
    SerialAfterExecution,
}

impl StateRootStrategy {
    pub(crate) const fn from_config(config: &TreeConfig) -> Self {
        if config.state_root_fallback() {
            Self::SerialAfterExecution
        } else if config.use_state_root_task() {
            Self::Streaming
        } else {
            Self::ParallelAfterExecution
        }
    }
}

pub struct StateRootComputers {
    parallel: StateRootFn,
    serial: StateRootFn,
    streaming: StreamingStateRootFn,
    state_root_task_timeout: Option<Duration>,
}

impl StateRootComputers {
    pub fn install<N, Evm>(
        provider_factory: ProviderFactory<N>,
        changeset_cache: ChangesetCache,
        runtime: TaskExecutor,
        evm_config: Evm,
        config: &TreeConfig,
    ) -> eyre::Result<()>
    where
        N: ProviderNodeTypes<Primitives = ArbPrimitives>,
        Evm: ConfigureEvm<Primitives = ArbPrimitives> + 'static,
    {
        let computers = Self {
            parallel: Self::parallel(provider_factory.clone(), runtime.clone()),
            serial: Self::serial(provider_factory.clone()),
            streaming: Self::streaming(
                provider_factory,
                changeset_cache,
                runtime,
                evm_config,
                config.clone(),
            ),
            state_root_task_timeout: config.state_root_task_timeout(),
        };
        STATE_ROOT_COMPUTERS
            .set(computers)
            .map_err(|_| eyre!("state root computers already initialized"))
    }

    fn parallel<N: ProviderNodeTypes>(
        provider_factory: ProviderFactory<N>,
        runtime: TaskExecutor,
    ) -> StateRootFn {
        Box::new(move |overlay, prefix_sets| {
            let factory = DbTipOverlayFactory {
                factory: provider_factory.clone(),
                overlay,
            };
            ParallelStateRoot::new(factory, prefix_sets, runtime.clone())
                .incremental_root_with_updates()
                .map_err(LauncherError::from)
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

    fn streaming<N, Evm>(
        provider_factory: ProviderFactory<N>,
        changeset_cache: ChangesetCache,
        runtime: TaskExecutor,
        evm_config: Evm,
        config: TreeConfig,
    ) -> StreamingStateRootFn
    where
        N: ProviderNodeTypes<Primitives = ArbPrimitives>,
        Evm: ConfigureEvm<Primitives = ArbPrimitives> + 'static,
    {
        let payload_processor =
            PayloadProcessor::new(runtime, evm_config, &config, PrecompileCacheMap::default());
        Box::new(
            move |overlay, anchor_hash, parent_state_root, halve_workers| {
                let factory = OverlayStateProviderFactory::new(
                    provider_factory.clone(),
                    OverlayBuilder::new(anchor_hash, changeset_cache.clone())
                        .with_lazy_overlay(overlay),
                );
                payload_processor.spawn_state_root(
                    factory,
                    parent_state_root,
                    halve_workers,
                    &config,
                )
            },
        )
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

pub(crate) fn lazy_overlay_reusing_shared_overlay(
    anchor_hash: B256,
    mut blocks: Vec<ExecutedBlock<ArbPrimitives>>,
    overlay: Arc<TrieInputSorted>,
) -> Result<Option<LazyOverlay<ArbPrimitives>>, BlockProducerError> {
    let Some(tip) = blocks.first_mut() else {
        return Ok(None);
    };
    tip.trie_data = DeferredTrieData::ready(ComputedTrieData {
        anchored_trie_input: Some(AnchoredTrieInput {
            anchor_hash,
            trie_input: overlay,
        }),
        ..tip.trie_data()
    });
    let anchor_child_index = blocks
        .iter()
        .position(|block| block.recovered_block().parent_hash() == anchor_hash)
        .ok_or_else(|| {
            BlockProducerError::StateAccess(format!(
                "no in-memory block builds on persisted anchor {anchor_hash}"
            ))
        })?;
    blocks.truncate(anchor_child_index + 1);
    Ok(Some(LazyOverlay::new(blocks)))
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

#[derive(Metrics)]
#[metrics(scope = "arb_block_producer")]
pub(crate) struct StreamingStateRootMetrics {
    /// Wall-clock duration of the streaming state-root task, including overlapped execution.
    streaming_state_root_total_duration_seconds: Histogram,
    /// Time block production waits for the streaming state-root task after execution.
    streaming_state_root_wait_duration_seconds: Histogram,
    /// Blocks where the state root task disagreed with the serial calculation.
    pub(crate) streaming_state_root_mismatches_total: Counter,
    /// Number of blocks routed through the legacy root due to unsupported state transitions.
    pub(crate) streaming_state_root_fallbacks_total: Counter,
    /// Blocks where the state root task did not finish within the tree config's timeout.
    streaming_state_root_timeouts_total: Counter,
}

pub(crate) struct StreamingStateRoot {
    handle: StateRootHandle,
    state_root_task_timeout: Option<Duration>,
    started: Instant,
    saw_selfdestruct: Arc<AtomicBool>,
    committed: Arc<Mutex<EvmState>>,
}

impl StreamingStateRoot {
    pub(crate) fn spawn(
        overlay: Option<LazyOverlay<ArbPrimitives>>,
        anchor_hash: B256,
        parent_state_root: B256,
        transaction_count: usize,
    ) -> Result<Self, LauncherError> {
        let computers = StateRootComputers::get()?;
        let handle = (computers.streaming)(
            overlay,
            anchor_hash,
            parent_state_root,
            transaction_count < SMALL_BLOCK_TRANSACTIONS,
        );
        Ok(Self {
            handle,
            state_root_task_timeout: computers.state_root_task_timeout,
            started: Instant::now(),
            saw_selfdestruct: Arc::new(AtomicBool::new(false)),
            committed: Arc::new(Mutex::new(EvmState::default())),
        })
    }

    pub(crate) fn state_hook(&self, transaction_count: usize) -> Box<dyn OnStateHook> {
        let updates_sender = self.handle.updates_tx().clone();
        let saw_selfdestruct = Arc::clone(&self.saw_selfdestruct);
        let committed = Arc::clone(&self.committed);
        let batch_size = (transaction_count / STATE_UPDATE_BATCHES_PER_BLOCK).max(1);
        let mut batch = EvmState::default();
        let mut batched_transactions = 0;
        Box::new(move |source: StateChangeSource, state: &EvmState| {
            if saw_selfdestruct.load(Ordering::Relaxed) {
                return;
            }
            let mut changes = EvmState::default();
            for (address, account) in state {
                if !account.is_touched() || (account.is_created() && account.is_selfdestructed()) {
                    continue;
                }
                if account.is_selfdestructed() {
                    saw_selfdestruct.store(true, Ordering::Relaxed);
                    return;
                }
                let storage = account
                    .storage
                    .iter()
                    .filter(|(_, value)| value.is_changed())
                    .map(|(slot, value)| (*slot, value.clone()))
                    .collect();
                changes.insert(
                    *address,
                    Account {
                        info: account.info.clone(),
                        original_info: account.original_info.clone(),
                        transaction_id: account.transaction_id,
                        storage,
                        status: account.status,
                    },
                );
            }
            for (address, account) in changes {
                match batch.entry(address) {
                    Entry::Occupied(mut entry) => {
                        let batched = entry.get_mut();
                        batched.info = account.info;
                        batched.status = account.status;
                        batched.storage.extend(account.storage);
                    }
                    Entry::Vacant(entry) => {
                        entry.insert(account);
                    }
                }
            }
            batched_transactions += 1;
            if batched_transactions < batch_size {
                return;
            }
            batched_transactions = 0;
            let changes = mem::take(&mut batch);
            {
                let mut committed = committed.lock();
                for (address, account) in &changes {
                    let previous = committed.entry(*address).or_default();
                    previous.info = account.info.clone();
                    previous.status = account.status;
                    previous.storage.extend(
                        account
                            .storage
                            .iter()
                            .map(|(slot, value)| (*slot, value.clone())),
                    );
                }
            }
            if let Err(err) =
                updates_sender.send(StateRootMessage::StateUpdate(source.into(), changes))
            {
                debug!(target: "block_producer", %err, "State root task stopped receiving state updates");
            }
        })
    }

    pub(crate) fn final_state_update<P: StateProvider + ?Sized>(
        &self,
        hashed_state: &HashedPostState,
        state_provider: &P,
    ) -> Result<Option<HashedPostState>, BlockProducerError> {
        if self.saw_selfdestruct.load(Ordering::Relaxed) {
            return Ok(None);
        }
        streaming_final_state_update(hashed_state, &self.committed.lock(), state_provider)
    }

    pub(crate) fn finish(
        mut self,
        final_state_update: HashedPostState,
        metrics: &StreamingStateRootMetrics,
    ) -> Result<StateRootComputeOutcome, BlockProducerError> {
        self.handle
            .updates_tx()
            .send(StateRootMessage::HashedStateUpdate(final_state_update))
            .map_err(|_| {
                BlockProducerError::Execution(
                    "streaming state root stopped before final state update".into(),
                )
            })?;
        self.handle
            .updates_tx()
            .send(StateRootMessage::FinishedStateUpdates)
            .map_err(|_| {
                BlockProducerError::Execution(
                    "streaming state root stopped before completion".into(),
                )
            })?;
        let wait_started = Instant::now();
        let outcome = match self.state_root_task_timeout {
            None => self.handle.state_root(),
            Some(timeout) => self
                .handle
                .take_state_root_rx()
                .recv_timeout(timeout)
                .unwrap_or_else(|err| {
                    let reason = match err {
                        RecvTimeoutError::Timeout => {
                            metrics.streaming_state_root_timeouts_total.increment(1);
                            format!("timed out after {timeout:?}")
                        }
                        RecvTimeoutError::Disconnected => "sparse trie task dropped".to_string(),
                    };
                    Err(ParallelStateRootError::Other(reason))
                }),
        }
        .map_err(|err| BlockProducerError::Execution(format!("streaming state root: {err}")));
        metrics
            .streaming_state_root_wait_duration_seconds
            .record(wait_started.elapsed().as_secs_f64());
        metrics
            .streaming_state_root_total_duration_seconds
            .record(self.started.elapsed().as_secs_f64());
        outcome
    }
}

fn streaming_final_state_update<P: StateProvider + ?Sized>(
    hashed_state: &HashedPostState,
    committed: &EvmState,
    state_provider: &P,
) -> Result<Option<HashedPostState>, BlockProducerError> {
    if hashed_state.storages.values().any(|storage| storage.wiped)
        || hashed_state
            .accounts
            .values()
            .any(|account| account.is_some_and(|account| account.is_empty()))
    {
        return Ok(None);
    }
    let mut final_state = hashed_state.clone();
    for (address, account) in committed {
        let hashed_address = keccak256(address);
        if let Entry::Vacant(entry) = final_state.accounts.entry(hashed_address) {
            let account = state_provider
                .basic_account(address)
                .map_err(|err| BlockProducerError::Storage(err.to_string()))?;
            if account.is_some_and(|account| account.is_empty()) {
                return Ok(None);
            }
            entry.insert(account);
        }
        if !account.storage.is_empty() {
            let storage = final_state
                .storages
                .entry(hashed_address)
                .or_insert_with(|| HashedStorage::new(false));
            for slot in account.storage.keys() {
                let hashed_slot = keccak256(B256::from(*slot));
                if let Entry::Vacant(entry) = storage.storage.entry(hashed_slot) {
                    let value = state_provider
                        .storage(*address, B256::from(*slot))
                        .map_err(|err| BlockProducerError::Storage(err.to_string()))?
                        .unwrap_or_default();
                    entry.insert(value);
                }
            }
        }
    }
    let streamed = evm_state_to_hashed_post_state(committed.clone());
    final_state
        .accounts
        .retain(|address, account| streamed.accounts.get(address) != Some(account));
    final_state.storages.retain(|address, storage| {
        if let Some(previous) = streamed.storages.get(address) {
            storage
                .storage
                .retain(|slot, value| previous.storage.get(slot) != Some(value));
        }
        !storage.storage.is_empty()
    });
    Ok(Some(final_state))
}

#[cfg(test)]
mod tests {
    use alloy_primitives::{Address, U256};
    use reth_primitives_traits::Account as StoredAccount;
    use reth_revm::test_utils::StateProviderTest;
    use revm::state::AccountInfo;

    use super::*;

    const ADDRESS: Address = Address::repeat_byte(0x11);

    fn stored_account(balance: u64) -> StoredAccount {
        StoredAccount {
            balance: U256::from(balance),
            ..Default::default()
        }
    }

    fn pre_block_state(account: StoredAccount) -> StateProviderTest {
        let mut state = StateProviderTest::default();
        state.insert_account(ADDRESS, account, None, Default::default());
        state
    }

    fn streamed(balance: u64) -> EvmState {
        let account = Account::default()
            .with_info(AccountInfo {
                balance: U256::from(balance),
                ..Default::default()
            })
            .with_touched_mark();
        EvmState::from_iter([(ADDRESS, account)])
    }

    fn final_state(account: Option<StoredAccount>) -> HashedPostState {
        let mut state = HashedPostState::default();
        state.accounts.insert(keccak256(ADDRESS), account);
        state
    }

    #[test]
    fn an_empty_final_account_requires_the_legacy_root() {
        let update = streaming_final_state_update(
            &final_state(Some(StoredAccount::default())),
            &streamed(0),
            &StateProviderTest::default(),
        )
        .expect("final state update");
        assert_eq!(update, None);
    }

    #[test]
    fn a_streamed_account_that_was_empty_before_the_block_requires_the_legacy_root() {
        let update = streaming_final_state_update(
            &HashedPostState::default(),
            &streamed(0),
            &pre_block_state(StoredAccount::default()),
        )
        .expect("final state update");
        assert_eq!(update, None);
    }

    #[test]
    fn a_final_account_already_streamed_is_not_sent_again() {
        let update = streaming_final_state_update(
            &final_state(Some(stored_account(2))),
            &streamed(2),
            &pre_block_state(stored_account(1)),
        )
        .expect("final state update");
        assert_eq!(update, Some(HashedPostState::default()));
    }

    #[test]
    fn a_streamed_account_missing_from_the_final_state_is_restored() {
        let update = streaming_final_state_update(
            &HashedPostState::default(),
            &streamed(2),
            &pre_block_state(stored_account(1)),
        )
        .expect("final state update");
        assert_eq!(update, Some(final_state(Some(stored_account(1)))));
    }
}
