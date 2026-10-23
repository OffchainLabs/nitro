// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
//! Block producer implementation.
//!
//! Produces blocks from L1 incoming messages by parsing transactions,
//! executing them against the current state, and persisting the results.

use std::{
    sync::{
        Arc, OnceLock,
        atomic::{AtomicBool, AtomicU64, Ordering},
    },
    time::{Duration, Instant},
};

use alloy_consensus::{
    Block, BlockBody, BlockHeader, Header,
    transaction::{SignerRecoverable, TxHashRef},
};
use alloy_eips::{BlockNumHash, eip2718::Decodable2718};
use alloy_evm::{
    EvmFactory,
    block::{BlockExecutionResult, BlockExecutor, BlockExecutorFactory},
    eth::EthBlockExecutionCtx,
};
use alloy_primitives::{Address, B256, U256, keccak256};
use alloy_rpc_types_eth::BlockNumberOrTag;
use arb_evm::{
    ArbBlockExecutor, ArbEvm, ArbReceiptBuilder, TryCommitTransaction,
    block_producer::{
        BlockProducerError, ProducedBlock, augment_bundle_from_cache, delete_empty_accounts,
        execute_and_commit_tx, filter_unchanged_storage,
    },
    build::{encode_extra_fields, is_block_gas_limit_reached},
    config::ArbEvmConfig,
};
use arb_primitives::{ArbPrimitives, ArbReceipt, signed_tx::ArbTransactionSigned};
use arb_rpc::{
    block_producer::BlockProducer,
    stylus_tracer::{cache_trace, with_trace_buffer},
};
use arbos::{
    header::{
        ArbHeaderInfo, BlockDerivation, ExecutionOutcome, ParentBlock, block_send_root,
        derive_arb_header_info, derive_next_block, finalize_header, provisional_header,
        read_l2_base_fee, slot_over_bundle,
    },
    internal_tx::{self, create_internal_tx},
    parse_l2::{ParsedTransaction, parse_incoming_transactions, parsed_tx_to_signed},
    types::{MessageWithMetadata, ParsedInitMessage, parse_init_message},
};
use parking_lot::{Mutex, RwLock};
use rayon::iter::{IntoParallelRefIterator, ParallelIterator};
use reth_chain_state::{
    CanonicalInMemoryState, ComputedTrieData, ExecutedBlock, LazyOverlay, NewCanonicalChain,
};
use reth_engine_tree::tree::{EngineApiMetrics, TreeConfig};
use reth_evm::ConfigureEvm;
use reth_execution_cache::{CacheStats, CachedStateMetrics, CachedStateProvider};
use reth_execution_types::BlockExecutionOutput;
use reth_metrics::{
    Metrics,
    metrics::{self, Counter, Gauge, Histogram},
};
use reth_primitives_traits::{NodePrimitives, RecoveredBlock, SealedBlock, SealedHeader};
use reth_provider::{
    BlockNumReader, BlockReaderIdExt, HeaderProvider, StateProviderFactory,
    providers::BlockchainProvider,
};
use reth_revm::database::StateProviderDatabase;
use reth_storage_api::{StateProvider, StateProviderBox};
use reth_trie_common::{
    HashedPostState, HashedPostStateSorted, KeccakKeyHasher, TrieInputSorted,
    prefix_set::TriePrefixSets,
    updates::{TrieUpdates, TrieUpdatesSorted},
};
use reth_trie_parallel::state_root_task::StateRootComputeOutcome;
use revm::{
    database::{BundleState, StateBuilder},
    inspector::NoOpInspector,
};
use revm_database::{
    AccountStatus, BundleAccount, CacheState, State, states::bundle_state::BundleRetention,
};
use rustc_hash::FxHashSet;
use tracing::{debug, info, warn};

use crate::{
    block_caches::BlockCaches,
    chainspec::ArbChainSpec,
    finality::FinalityTracker,
    flush::{FlushTracker, read_dirty_pages_mb},
    genesis,
    persistence::{FlushResult, start_unwind},
    progress::ProgressCounters,
    state_root::{
        StateRootStrategy, StreamingStateRoot, StreamingStateRootMetrics,
        compute_parallel_state_root, compute_serial_state_root,
        lazy_overlay_reusing_shared_overlay,
    },
};

/// Trait to access the in-memory canonical state from a provider.
///
/// `BlockchainProvider` has `canonical_in_memory_state()` as an inherent method
/// but it's not exposed via any reth trait. This trait bridges that gap so
/// the block producer can receive the handle generically.
pub trait InMemoryStateAccess {
    type Primitives: NodePrimitives;
    fn canonical_in_memory_state(&self) -> CanonicalInMemoryState<Self::Primitives>;
}

/// Implement `InMemoryStateAccess` for reth's `BlockchainProvider`.
impl<N> InMemoryStateAccess for BlockchainProvider<N>
where
    N: reth_provider::providers::ProviderNodeTypes,
{
    type Primitives = N::Primitives;
    fn canonical_in_memory_state(&self) -> CanonicalInMemoryState<Self::Primitives> {
        self.canonical_in_memory_state()
    }
}

const DEFAULT_MAX_INFLIGHT: usize = 512;

fn max_inflight() -> usize {
    static MAX: OnceLock<usize> = OnceLock::new();
    *MAX.get_or_init(|| {
        std::env::var("ARB_RETH_MAX_INFLIGHT")
            .ok()
            .and_then(|s| s.parse::<usize>().ok())
            .filter(|n| *n > 0)
            .unwrap_or(DEFAULT_MAX_INFLIGHT)
    })
}

/// Prometheus metrics for block production.
#[derive(Metrics)]
#[metrics(scope = "arb_block_producer")]
struct ArbBlockProducerMetrics {
    /// Number of the latest block produced.
    head_block: Gauge,
    /// Total number of blocks produced.
    blocks_produced_total: Counter,
    /// Total gas processed across all produced blocks.
    gas_processed_total: Counter,
    /// Total transactions included across all produced blocks.
    transactions_processed_total: Counter,
    /// Duration of each block flush to disk (save_blocks + commit).
    flush_commit_duration_seconds: Histogram,
    /// Seconds the producer stalled on backpressure, per occurrence.
    backpressure_stall_seconds: Histogram,
    /// Time spent parsing a Nitro message into transactions.
    message_parse_duration_seconds: Histogram,
    /// Time spent preparing state and the EVM before block execution.
    preparation_duration_seconds: Histogram,
    /// Time spent recovering transaction senders in parallel.
    sender_recovery_duration_seconds: Histogram,
    /// Time spent merging, augmenting, and cleaning the execution bundle.
    bundle_processing_duration_seconds: Histogram,
    /// Time spent hashing the post-execution state.
    state_hashing_duration_seconds: Histogram,
    /// State-root time outside the root calculation itself, primarily overlay preparation.
    state_root_overlay_duration_seconds: Histogram,
    /// Time spent advancing the execution and prestate caches.
    cache_update_duration_seconds: Histogram,
    /// Time spent deriving the header, calculating body roots, and sealing the block.
    post_processing_duration_seconds: Histogram,
    /// Time spent making an executed block canonical and advancing producer caches.
    commit_duration_seconds: Histogram,
    /// Time the producer task waited for the next job after finishing the previous one.
    idle_duration_seconds: Histogram,
    /// Prefetched blocks committed without re-execution.
    prefetched_blocks_committed_total: Counter,
    /// Prefetched blocks discarded because the next message or head differed.
    prefetched_blocks_discarded_total: Counter,
    /// Account reads served from the execution cache.
    cache_account_hits_total: Counter,
    /// Account reads that went to the state provider.
    cache_account_misses_total: Counter,
    /// Storage reads served from the execution cache.
    cache_storage_hits_total: Counter,
    /// Storage reads that went to the state provider.
    cache_storage_misses_total: Counter,
    /// Code reads served from the execution cache.
    cache_code_hits_total: Counter,
    /// Code reads that went to the state provider.
    cache_code_misses_total: Counter,
}

#[derive(Default)]
struct CacheLookups {
    account_hits: u64,
    account_misses: u64,
    storage_hits: u64,
    storage_misses: u64,
    code_hits: u64,
    code_misses: u64,
}

impl CacheLookups {
    fn from_stats(stats: Option<&CacheStats>) -> Self {
        let Some(stats) = stats else {
            return Self::default();
        };
        Self {
            account_hits: stats.account_hits() as u64,
            account_misses: stats.account_misses() as u64,
            storage_hits: stats.storage_hits() as u64,
            storage_misses: stats.storage_misses() as u64,
            code_hits: stats.code_hits() as u64,
            code_misses: stats.code_misses() as u64,
        }
    }
}

struct PendingBlock {
    sealed_block: SealedBlock<Block<ArbTransactionSigned>>,
    state_bundle: BundleState,
    transaction_receipts: Vec<ArbReceipt>,
    total_gas_used: u64,
    evm_execution_duration: Duration,
    hashed_post_state: HashedPostState,
    trie_updates: TrieUpdates,
    send_root: B256,
    state_root: B256,
    block_build_duration: Duration,
    cache_lookups: CacheLookups,
}

type ProducerExecutor<'a, 'db, 'provider> = ArbBlockExecutor<
    'a,
    ArbEvm<
        &'db mut State<StateProviderDatabase<&'provider (dyn StateProvider + Send)>>,
        NoOpInspector,
    >,
    &'a Arc<ArbChainSpec>,
    &'a ArbReceiptBuilder,
>;

struct BlockContext {
    parent_header: SealedHeader<Header>,
    derived: BlockDerivation,
    provisional_header: Header,
}

impl BlockContext {
    fn new(
        input: &MessageWithMetadata,
        parent_header: SealedHeader<Header>,
        state_provider: &(dyn StateProvider + Send),
    ) -> Result<Self, BlockProducerError> {
        let parent = ParentBlock {
            hash: parent_header.hash(),
            number: parent_header.number(),
            timestamp: parent_header.timestamp(),
            mix_hash: parent_header.mix_hash().unwrap_or_default(),
            gas_limit: parent_header.gas_limit(),
            base_fee_per_gas: parent_header.base_fee_per_gas(),
        };
        let derived = derive_next_block(parent, &input.message.header);
        let read_slot = |address: Address, slot: B256| state_provider.storage(address, slot);
        let base_fee_from_state = read_l2_base_fee(&read_slot)
            .map_err(|err| BlockProducerError::Storage(err.to_string()))?;
        let provisional_header = provisional_header(
            &parent,
            &derived,
            &input.message.header,
            input.delayed_messages_read,
            base_fee_from_state,
        );
        Ok(Self {
            parent_header,
            derived,
            provisional_header,
        })
    }

    #[allow(clippy::too_many_arguments)]
    fn seal_block(
        &self,
        input: &MessageWithMetadata,
        state_provider: &(dyn StateProvider + Send),
        bundle: &BundleState,
        receipts: &[ArbReceipt],
        transactions: Vec<ArbTransactionSigned>,
        state_root: B256,
        gas_used: u64,
    ) -> Result<(SealedBlock<Block<ArbTransactionSigned>>, B256), BlockProducerError> {
        let arb_info =
            derive_header_info_from_state(state_provider, bundle, input.message.header.poster)?;
        let parent_extra = self.parent_header.extra_data();
        let send_root = block_send_root(arb_info.as_ref(), parent_extra);
        let header = finalize_header(
            self.provisional_header.clone(),
            arb_info.as_ref(),
            parent_extra,
            &ExecutionOutcome::new(&transactions, receipts, gas_used, state_root),
        );
        let block = Block::<ArbTransactionSigned> {
            header,
            body: BlockBody {
                transactions,
                ommers: Default::default(),
                withdrawals: None,
            },
        };
        Ok((SealedBlock::seal_slow(block), send_root))
    }
}

struct PrefetchedBlock {
    message_index: u64,
    message: MessageWithMetadata,
    execution_result: Result<PendingBlock, BlockProducerError>,
}

enum ProducerJob {
    Produce(Box<ProduceRequest>),
    Reset {
        target_block_number: u64,
        result_sender: tokio::sync::oneshot::Sender<Result<(), BlockProducerError>>,
    },
    FlushForShutdown {
        result_sender: tokio::sync::oneshot::Sender<Result<(), BlockProducerError>>,
    },
}

struct ProduceRequest {
    message_index: u64,
    message: MessageWithMetadata,
    next_message: Option<MessageWithMetadata>,
    result_sender: tokio::sync::oneshot::Sender<Result<ProducedBlock, BlockProducerError>>,
}

fn producer_stopped() -> BlockProducerError {
    BlockProducerError::Unexpected("block producer task stopped".into())
}

/// Block producer using reth's save_blocks(Full) for persistence.
pub struct ArbBlockProducer<Provider> {
    provider: Provider,
    chain_spec: Arc<ArbChainSpec>,
    evm_config: ArbEvmConfig<ArbChainSpec>,
    in_memory_state: CanonicalInMemoryState<ArbPrimitives>,
    head_block_number: AtomicU64,
    flush: FlushTracker,
    trie_overlay: Mutex<Arc<TrieInputSorted>>,
    shutting_down: AtomicBool,
    cached_init: Mutex<Option<ParsedInitMessage>>,
    finality: FinalityTracker,
    caches: BlockCaches,
    progress_counters: Arc<ProgressCounters>,
    producer_job_sender: std::sync::OnceLock<tokio::sync::mpsc::UnboundedSender<ProducerJob>>,
    state_root_strategy: StateRootStrategy,
    always_compare_trie_updates: bool,
    metrics: ArbBlockProducerMetrics,
    cache_lookups_enabled: bool,
    streaming_metrics: StreamingStateRootMetrics,
    engine_metrics: EngineApiMetrics,
}

impl<Provider> ArbBlockProducer<Provider>
where
    Provider: BlockNumReader,
{
    pub(crate) fn new(
        provider: Provider,
        chain_spec: Arc<ArbChainSpec>,
        evm_config: ArbEvmConfig<ArbChainSpec>,
        in_memory_state: CanonicalInMemoryState<ArbPrimitives>,
        flush_interval: u64,
        cross_block_cache_size: usize,
        head: BlockNumHash,
        tree_config: &TreeConfig,
    ) -> (Self, Arc<ProgressCounters>) {
        let progress_counters = Arc::new(ProgressCounters::new(head.number));
        let producer = Self {
            provider,
            chain_spec,
            evm_config,
            in_memory_state,
            head_block_number: AtomicU64::new(head.number),
            flush: FlushTracker::new(flush_interval, head.hash),
            trie_overlay: Mutex::new(Arc::new(TrieInputSorted::default())),
            shutting_down: AtomicBool::new(false),
            cached_init: Mutex::new(None),
            finality: FinalityTracker::default(),
            caches: BlockCaches::new(cross_block_cache_size),
            progress_counters: Arc::clone(&progress_counters),
            producer_job_sender: std::sync::OnceLock::new(),
            state_root_strategy: StateRootStrategy::from_config(tree_config),
            always_compare_trie_updates: tree_config.always_compare_trie_updates(),
            metrics: ArbBlockProducerMetrics::default(),
            cache_lookups_enabled: !tree_config.disable_cache_metrics(),
            streaming_metrics: StreamingStateRootMetrics::default(),
            engine_metrics: EngineApiMetrics::default(),
        };
        (producer, progress_counters)
    }

    fn in_memory_blocks(&self) -> Vec<ExecutedBlock<ArbPrimitives>> {
        self.in_memory_state
            .head_state()
            .map(|head| head.chain().map(|state| state.block()).collect())
            .unwrap_or_default()
    }

    fn rebuild_trie_overlay(&self) {
        let overlay = LazyOverlay::new(self.in_memory_blocks());
        *self.trie_overlay.lock() = overlay.get(self.flush.anchor_hash());
    }

    fn extend_trie_overlay(
        &self,
        hashed_state: &HashedPostStateSorted,
        trie_updates: &TrieUpdatesSorted,
    ) {
        let mut trie_overlay = self.trie_overlay.lock();
        let overlay = Arc::make_mut(&mut trie_overlay);
        Arc::make_mut(&mut overlay.state).extend_ref_and_sort(hashed_state);
        Arc::make_mut(&mut overlay.nodes).extend_ref_and_sort(trie_updates);
        let metrics = &self.engine_metrics.block_validation;
        metrics
            .anchored_overlay_trie_updates_size
            .record(overlay.nodes.total_len() as f64);
        metrics
            .anchored_overlay_hashed_state_size
            .record(overlay.state.total_len() as f64);
    }

    fn legacy_state_root_input(
        &self,
        hashed_state: &HashedPostState,
    ) -> (Arc<TrieInputSorted>, TriePrefixSets) {
        let overlay_start = Instant::now();
        let block_state = hashed_state.clone().into_sorted();
        let prefix_sets = block_state.construct_prefix_sets().freeze();
        let parent = Arc::clone(&*self.trie_overlay.lock());
        let mut state = (*parent.state).clone();
        state.extend_ref_and_sort(&block_state);
        let overlay = TrieInputSorted::new(
            Arc::clone(&parent.nodes),
            Arc::new(state),
            Default::default(),
        );
        self.metrics
            .state_root_overlay_duration_seconds
            .record(overlay_start.elapsed().as_secs_f64());
        (Arc::new(overlay), prefix_sets)
    }

    pub fn finality_markers(&self) -> (Option<B256>, Option<B256>, Option<B256>) {
        self.finality.markers()
    }
}

impl<Provider> ArbBlockProducer<Provider>
where
    Provider: BlockNumReader
        + BlockReaderIdExt
        + HeaderProvider<Header = Header>
        + StateProviderFactory
        + Send
        + Sync
        + 'static,
{
    /// Get the current head block number (includes in-memory buffered blocks).
    fn head_block_number(&self) -> Result<u64, BlockProducerError> {
        let head = self.head_block_number.load(Ordering::SeqCst);
        if head > 0 {
            Ok(head)
        } else {
            self.provider
                .last_block_number()
                .map_err(|err| BlockProducerError::StateAccess(err.to_string()))
        }
    }

    /// Get the parent sealed header for block production.
    fn parent_header(&self, head_num: u64) -> Result<SealedHeader<Header>, BlockProducerError> {
        self.provider
            .sealed_header_by_number_or_tag(BlockNumberOrTag::Number(head_num))
            .map_err(|err| BlockProducerError::StateAccess(err.to_string()))?
            .ok_or_else(|| {
                BlockProducerError::StateAccess(format!("Parent block {head_num} not found"))
            })
    }

    fn complete_flush(&self, result: FlushResult) {
        self.in_memory_state
            .remove_persisted_blocks(result.last_block);
        self.rebuild_trie_overlay();
        self.caches.invalidate_unflushed_contracts();
        let commit_latency_ms = result.duration.as_millis() as u64;
        self.metrics
            .flush_commit_duration_seconds
            .record(result.duration.as_secs_f64());
        let flush_interval_current = self.flush.interval();
        let dirty_pages_mb = read_dirty_pages_mb().unwrap_or(0);
        let chain_len_unflushed = self
            .in_memory_state
            .head_state()
            .map(|s| s.chain().count())
            .unwrap_or(0) as u64;
        debug!(
            target: "block_producer",
            flushed = result.count,
            last_block = result.last_block.number,
            mdbx_commit_latency_ms = commit_latency_ms,
            dirty_pages_mb,
            flush_interval_current,
            chain_len_unflushed,
            "block flush"
        );
        self.progress_counters.record_flush(
            result.last_block.number,
            result.count as u64,
            commit_latency_ms,
            dirty_pages_mb,
            flush_interval_current,
            chain_len_unflushed,
        );
    }

    fn ensure_running(&self) -> Result<(), BlockProducerError> {
        if self.shutting_down.load(Ordering::SeqCst) {
            return Err(BlockProducerError::Unexpected(
                "node is shutting down".into(),
            ));
        }
        self.flush.ensure_healthy()
    }

    async fn await_pending_flush(&self) -> Result<(), BlockProducerError> {
        let result = self.flush.wait_completed().await?;
        self.complete_flush(result);
        Ok(())
    }

    fn drain_completed_flush(&self) -> Result<bool, BlockProducerError> {
        let Some(result) = self.flush.try_completed()? else {
            return Ok(false);
        };
        self.complete_flush(result);
        Ok(true)
    }

    pub(crate) async fn flush_for_shutdown(&self) -> Result<(), BlockProducerError> {
        let (result_sender, result_receiver) = tokio::sync::oneshot::channel();
        self.send_job(ProducerJob::FlushForShutdown { result_sender })?;
        result_receiver.await.map_err(|_| producer_stopped())?
    }

    async fn flush_buffered_blocks(&self) -> Result<(), BlockProducerError> {
        self.shutting_down.store(true, Ordering::SeqCst);
        self.flush.ensure_healthy()?;
        loop {
            if self.flush.is_pending() {
                self.await_pending_flush().await?;
                continue;
            }

            let has_buffered_blocks = self.in_memory_state.head_state().is_some();
            if !has_buffered_blocks {
                return Ok(());
            }

            self.start_async_flush();
        }
    }

    async fn apply_backpressure(&self) -> Result<(), BlockProducerError> {
        let chain_len = self
            .in_memory_state
            .head_state()
            .map(|s| s.chain().count())
            .unwrap_or(0);
        let limit = max_inflight();
        if chain_len <= limit {
            return Ok(());
        }
        if !self.flush.is_pending() {
            self.start_async_flush();
        }
        let start = Instant::now();
        self.await_pending_flush().await?;
        self.metrics
            .backpressure_stall_seconds
            .record(start.elapsed().as_secs_f64());
        warn!(
            target: "block_producer",
            chain_len,
            limit,
            waited_ms = start.elapsed().as_millis() as u64,
            "Backpressure: drained pending flush"
        );
        Ok(())
    }

    fn check_next_message(&self, message_index: u64) -> Result<(), BlockProducerError> {
        let head_block_number = self.head_block_number()?;
        let expected_block = head_block_number + 1;
        let actual_block = self
            .chain_spec
            .nitro_genesis_block_number()
            .saturating_add(message_index);

        if expected_block != actual_block {
            return Err(BlockProducerError::Unexpected(format!(
                "Expected block {expected_block} but got msg_idx {message_index} (block {actual_block})"
            )));
        }
        Ok(())
    }

    fn parse_message(
        &self,
        message_index: u64,
        message: &MessageWithMetadata,
    ) -> Vec<ParsedTransaction> {
        let message_parse_start = Instant::now();
        let parsed_transactions = parse_incoming_transactions(&message.message)
            .unwrap_or_else(|err| {
                warn!(target: "block_producer", error=%err, "Error parsing L2 message, treating as empty");
                vec![]
            });
        self.metrics
            .message_parse_duration_seconds
            .record(message_parse_start.elapsed().as_secs_f64());

        debug!(
            target: "block_producer",
            msg_idx = message_index,
            kind = message.message.header.kind,
            num_txs = parsed_transactions.len(),
            "Parsed L1 message"
        );
        parsed_transactions
    }

    pub(crate) fn spawn_producer_task(
        self: &Arc<Self>,
        task_executor: &reth_tasks::TaskExecutor,
    ) -> Result<(), BlockProducerError> {
        let (jobs, receiver) = tokio::sync::mpsc::unbounded_channel();
        self.producer_job_sender.set(jobs).map_err(|_| {
            BlockProducerError::Unexpected("block producer task already started".into())
        })?;
        task_executor.spawn_critical_blocking_task(
            "block producer",
            Self::run_producer_jobs(Arc::clone(self), receiver),
        );
        Ok(())
    }

    fn send_job(&self, job: ProducerJob) -> Result<(), BlockProducerError> {
        self.producer_job_sender
            .get()
            .ok_or_else(producer_stopped)?
            .send(job)
            .map_err(|_| producer_stopped())
    }

    async fn run_producer_jobs(
        producer: Arc<Self>,
        mut jobs: tokio::sync::mpsc::UnboundedReceiver<ProducerJob>,
    ) {
        let mut prefetched = None;
        let mut last_job_finished: Option<Instant> = None;
        while let Some(job) = jobs.recv().await {
            if let Some(finished) = last_job_finished {
                producer
                    .metrics
                    .idle_duration_seconds
                    .record(finished.elapsed().as_secs_f64());
            }
            prefetched = producer.run_job(job, prefetched.take()).await;
            last_job_finished = Some(Instant::now());
        }
    }

    async fn run_job(
        &self,
        job: ProducerJob,
        prefetched: Option<PrefetchedBlock>,
    ) -> Option<PrefetchedBlock> {
        match job {
            ProducerJob::Produce(request) => {
                let ProduceRequest {
                    message_index,
                    message,
                    next_message,
                    result_sender,
                } = *request;
                let result = self
                    .produce_with_prefetched(message_index, &message, prefetched)
                    .await;
                let produced = result.is_ok();
                if result_sender.send(result).is_err() {
                    warn!(target: "block_producer", message_index, "Block production request dropped before its result was delivered");
                }
                let next_message = next_message.filter(|_| produced)?;
                self.prefetch(message_index + 1, next_message)
            }
            ProducerJob::Reset {
                target_block_number,
                result_sender,
            } => {
                if result_sender
                    .send(self.reset_head(target_block_number).await)
                    .is_err()
                {
                    warn!(target: "block_producer", target_block_number, "Reset request dropped before its result was delivered");
                }
                None
            }
            ProducerJob::FlushForShutdown { result_sender } => {
                if result_sender
                    .send(self.flush_buffered_blocks().await)
                    .is_err()
                {
                    warn!(target: "block_producer", "Shutdown flush request dropped before its result was delivered");
                }
                None
            }
        }
    }

    fn prefetch(
        &self,
        message_index: u64,
        message: MessageWithMetadata,
    ) -> Option<PrefetchedBlock> {
        let chain_len = self
            .in_memory_state
            .head_state()
            .map(|state| state.chain().count())
            .unwrap_or(0);
        if chain_len >= max_inflight() || self.cached_init.lock().is_some() {
            return None;
        }
        let execution_result = self.check_next_message(message_index).and_then(|()| {
            let parsed_transactions = self.parse_message(message_index, &message);
            self.execute_block(&message, parsed_transactions)
        });
        Some(PrefetchedBlock {
            message_index,
            message,
            execution_result,
        })
    }

    async fn produce_with_prefetched(
        &self,
        message_index: u64,
        message: &MessageWithMetadata,
        prefetched: Option<PrefetchedBlock>,
    ) -> Result<ProducedBlock, BlockProducerError> {
        self.ensure_running()?;
        self.check_next_message(message_index)?;
        if let Some(prefetched) = prefetched {
            if prefetched.message_index == message_index
                && prefetched.message == *message
                && let Ok(pending) = prefetched.execution_result
                && pending.sealed_block.parent_hash
                    == self.parent_header(self.head_block_number()?)?.hash()
            {
                self.metrics.prefetched_blocks_committed_total.increment(1);
                return self.commit_block(pending);
            }
            self.metrics.prefetched_blocks_discarded_total.increment(1);
        }
        let parsed_transactions = self.parse_message(message_index, message);
        self.apply_backpressure().await?;
        let pending = self.execute_block(message, parsed_transactions)?;
        self.commit_block(pending)
    }

    async fn reset_head(&self, target_block_number: u64) -> Result<(), BlockProducerError> {
        self.ensure_running()?;
        let current = self.head_block_number.load(Ordering::SeqCst);
        if target_block_number > current {
            return Err(BlockProducerError::Unexpected(format!(
                "reset target {target_block_number} > current head {current}"
            )));
        }
        if target_block_number == current {
            return Ok(());
        }

        let header = self
            .provider
            .sealed_header_by_number_or_tag(BlockNumberOrTag::Number(target_block_number))
            .map_err(|err| BlockProducerError::StateAccess(err.to_string()))?
            .ok_or_else(|| {
                BlockProducerError::Unexpected(format!(
                    "reset target block {target_block_number} not found"
                ))
            })?;

        if self.flush.is_pending() {
            self.await_pending_flush().await?;
        }

        let mut old_blocks: Vec<ExecutedBlock<ArbPrimitives>> = Vec::new();
        for block_number in (target_block_number + 1)..=current {
            if let Some(state) = self.in_memory_state.state_by_number(block_number) {
                old_blocks.push(state.block());
            }
        }

        if !old_blocks.is_empty() {
            self.in_memory_state.update_chain(NewCanonicalChain::Reorg {
                new: Vec::new(),
                old: old_blocks,
            });
        }

        self.caches.invalidate();

        self.in_memory_state.set_canonical_head(header.clone());

        self.head_block_number
            .store(target_block_number, Ordering::SeqCst);

        if let Some(rx) = start_unwind(target_block_number) {
            match rx.recv() {
                Ok(Ok(())) => {}
                Ok(Err(err)) => {
                    return Err(BlockProducerError::Storage(format!(
                        "unwind above {target_block_number}: {err}"
                    )));
                }
                Err(err) => {
                    return Err(BlockProducerError::Storage(format!(
                        "unwind channel closed: {err}"
                    )));
                }
            }
        }

        if self.in_memory_state.head_state().is_none() {
            self.flush.reset_anchor(header.hash());
        }
        self.rebuild_trie_overlay();

        info!(
            target: "block_producer",
            target = target_block_number,
            hash = %header.hash(),
            old_count = current - target_block_number,
            "reset head"
        );
        Ok(())
    }

    fn execute_block(
        &self,
        input: &MessageWithMetadata,
        parsed_transactions: Vec<ParsedTransaction>,
    ) -> Result<PendingBlock, BlockProducerError> {
        let block_start = Instant::now();
        self.drain_completed_flush()?;
        let preparation_start = Instant::now();

        let head_block_number = self.head_block_number()?;
        let parent_header = self.parent_header(head_block_number)?;
        let streaming_state_root = if self.state_root_strategy == StateRootStrategy::Streaming {
            let anchor_hash = self.flush.anchor_hash();
            let overlay = lazy_overlay_reusing_shared_overlay(
                anchor_hash,
                self.in_memory_blocks(),
                Arc::clone(&*self.trie_overlay.lock()),
            )?;
            let streaming = StreamingStateRoot::spawn(
                overlay,
                anchor_hash,
                parent_header.state_root(),
                parsed_transactions.len(),
            )
            .map_err(|err| BlockProducerError::Execution(format!("streaming state root: {err}")))?;
            Some(streaming)
        } else {
            None
        };
        let cache_stats = self
            .cache_lookups_enabled
            .then(|| Arc::new(CacheStats::default()));
        let state_provider =
            self.parent_state_provider(parent_header.hash(), cache_stats.clone())?;
        let context = BlockContext::new(input, parent_header, state_provider.as_ref())?;
        let evm_env = self
            .evm_config
            .evm_env(&context.provisional_header)
            .map_err(|_| BlockProducerError::Execution("evm_env construction failed".into()))?;
        let mut db = StateBuilder::new()
            .with_database(StateProviderDatabase::new(state_provider.as_ref()))
            .with_cached_prestate(self.unflushed_contracts_prestate(context.parent_header.hash()))
            .with_bundle_update()
            .build();

        let chain_id = self.chain_spec.chain().id();
        if let Some(init_msg) = self.cached_init.lock().take() {
            genesis::apply_cached_init(
                &mut db,
                &init_msg,
                chain_id,
                context.derived.arbos_version,
                context.derived.number,
                self.chain_spec.nitro_genesis_block_number(),
            )
            .map_err(|err| BlockProducerError::Execution(err.to_string()))?;
        }

        let execution_context = EthBlockExecutionCtx {
            tx_count_hint: Some(parsed_transactions.len() + 2), // +2 for internal txs
            parent_hash: context.parent_header.hash(),
            parent_beacon_block_root: None,
            ommers: &[],
            withdrawals: None,
            slot_number: None,
            extra_data: encode_extra_fields(
                context.parent_header.extra_data(),
                input.delayed_messages_read,
            ),
        };
        let evm = self
            .evm_config
            .block_executor_factory()
            .evm_factory()
            .create_evm(&mut db, evm_env);
        let mut executor = self
            .evm_config
            .block_executor_factory()
            .create_arb_executor(evm, execution_context, chain_id);
        executor.arb_ctx.l2_block_number = context.derived.number;
        executor.arb_ctx.l1_block_number = context.derived.l1_block_number;
        if let Some(streaming) = streaming_state_root.as_ref() {
            executor.set_state_hook(Some(streaming.state_hook(parsed_transactions.len())));
        }
        let l2_hash_entries = self.l2_block_hash_entries(&context);

        self.metrics
            .preparation_duration_seconds
            .record(preparation_start.elapsed().as_secs_f64());
        let execution_start = Instant::now();

        let pre_execution_start = Instant::now();
        let pre_execution_result = executor.apply_pre_execution_changes();
        self.engine_metrics
            .record_pre_execution(pre_execution_start.elapsed());
        pre_execution_result
            .map_err(|err| BlockProducerError::Execution(format!("pre-exec: {err}")))?;

        for (block_number, hash) in l2_hash_entries {
            executor
                .precompile_ctx
                .block
                .cache_l2_block_hash(block_number, hash);
        }

        let transactions = self.execute_transactions(
            &mut executor,
            input,
            &context,
            &parsed_transactions,
            chain_id,
        )?;

        let zombie_accounts = executor.zombie_accounts();
        let finalise_deleted = executor.finalise_deleted().clone();

        executor.set_state_hook(None);
        let post_execution_start = Instant::now();
        let finish_result = executor.finish();
        let cache_lookups = CacheLookups::from_stats(cache_stats.as_deref());
        self.engine_metrics
            .record_post_execution(post_execution_start.elapsed());
        let (_, execution_result) =
            finish_result.map_err(|err| BlockProducerError::Execution(format!("finish: {err}")))?;
        let execution_duration = execution_start.elapsed();
        let gas_used = execution_result.gas_used;
        let receipts: Vec<ArbReceipt> = execution_result.receipts;

        let bundle_processing_start = Instant::now();
        let bundle = take_block_bundle(
            &mut db,
            &finalise_deleted,
            &zombie_accounts,
            state_provider.as_ref(),
        )?;
        self.metrics
            .bundle_processing_duration_seconds
            .record(bundle_processing_start.elapsed().as_secs_f64());

        let state_hashing_start = Instant::now();
        let hashed_state = HashedPostState::from_bundle_state::<KeccakKeyHasher>(bundle.state());
        let mut final_state_update = None;
        if let Some(streaming) = streaming_state_root.as_ref() {
            final_state_update =
                streaming.final_state_update(&hashed_state, state_provider.as_ref())?;
        }
        if streaming_state_root.is_some() && final_state_update.is_none() {
            self.streaming_metrics
                .streaming_state_root_fallbacks_total
                .increment(1);
        }
        self.metrics
            .state_hashing_duration_seconds
            .record(state_hashing_start.elapsed().as_secs_f64());

        let (state_root, trie_updates) = self.compute_state_root(
            &hashed_state,
            streaming_state_root.zip(final_state_update),
            context.derived.number,
            gas_used,
        )?;

        let post_processing_start = Instant::now();
        let (sealed, send_root) = context.seal_block(
            input,
            state_provider.as_ref(),
            &bundle,
            &receipts,
            transactions,
            state_root,
            gas_used,
        )?;
        self.metrics
            .post_processing_duration_seconds
            .record(post_processing_start.elapsed().as_secs_f64());

        Ok(PendingBlock {
            sealed_block: sealed,
            state_bundle: bundle,
            transaction_receipts: receipts,
            total_gas_used: gas_used,
            evm_execution_duration: execution_duration,
            hashed_post_state: hashed_state,
            trie_updates,
            send_root,
            state_root,
            block_build_duration: block_start.elapsed(),
            cache_lookups,
        })
    }

    fn parent_state_provider(
        &self,
        parent_hash: B256,
        cache_stats: Option<Arc<CacheStats>>,
    ) -> Result<StateProviderBox, BlockProducerError> {
        let raw_state_provider = self
            .provider
            .state_by_block_hash(parent_hash)
            .map_err(|err| BlockProducerError::StateAccess(err.to_string()))?;
        let execution_cache = self.caches.execution_cache(parent_hash);
        // Prewarm providers record into CacheStats only; reth's own gauges stay untouched.
        Ok(Box::new(
            CachedStateProvider::new_prewarm(
                raw_state_provider,
                execution_cache,
                CachedStateMetrics::default(),
            )
            .with_cache_stats(cache_stats),
        ))
    }

    /// Code of contracts deployed in blocks not yet written to the database. It goes in the cache
    /// so calls into these contracts find their code, without adding it to the block's output.
    fn unflushed_contracts_prestate(&self, parent_hash: B256) -> CacheState {
        let head_state = self.in_memory_state.state_by_hash(parent_hash);
        let contracts = self
            .caches
            .unflushed_contracts(parent_hash, head_state.as_deref());
        CacheState {
            contracts: (*contracts).clone(),
            ..Default::default()
        }
    }

    fn l2_block_hash_entries(&self, context: &BlockContext) -> Vec<(u64, B256)> {
        let mut entries = Vec::new();
        let parent_number = context.derived.number.saturating_sub(1);
        entries.push((parent_number, context.parent_header.hash()));
        let cache_cold = parent_number > 1
            && self
                .evm_config
                .executor_factory
                .arb_evm_factory()
                .chain_caches()
                .l2_block_hashes
                .lock()
                .get(&parent_number.saturating_sub(1))
                .is_none();
        if cache_cold {
            let mut hash = context.parent_header.parent_hash();
            for distance in 2..=256u64 {
                let Some(number) = context.derived.number.checked_sub(distance) else {
                    break;
                };
                entries.push((number, hash));
                match self
                    .provider
                    .sealed_header_by_number_or_tag(BlockNumberOrTag::Number(number))
                {
                    Ok(Some(header)) => hash = header.parent_hash(),
                    _ => break,
                }
            }
        }
        entries
    }

    fn execute_transactions(
        &self,
        executor: &mut ProducerExecutor<'_, '_, '_>,
        input: &MessageWithMetadata,
        context: &BlockContext,
        parsed_transactions: &[ParsedTransaction],
        chain_id: u64,
    ) -> Result<Vec<ArbTransactionSigned>, BlockProducerError> {
        let mut transactions: Vec<ArbTransactionSigned> = Vec::new();

        let l1_base_fee = input.message.header.l1_base_fee.unwrap_or(U256::ZERO);
        let start_block_data = internal_tx::encode_start_block(
            l1_base_fee,
            input.message.header.block_number,
            context.derived.number,
            context.derived.time_passed,
        );

        let start_block_tx = create_internal_tx(chain_id, &start_block_data);
        let transaction_start = Instant::now();
        execute_and_commit_tx(executor, &start_block_tx, "StartBlock")?;
        self.engine_metrics
            .record_transaction_execution(transaction_start.elapsed());
        transactions.push(start_block_tx);

        // Warm sender caches in parallel.
        let sender_recovery_start = Instant::now();
        let pre_recovered: Vec<Option<ArbTransactionSigned>> = {
            parsed_transactions
                .par_iter()
                .map(|parsed| match parsed {
                    ParsedTransaction::InternalStartBlock { .. }
                    | ParsedTransaction::BatchPostingReport(_) => None,
                    other => {
                        let signed = parsed_tx_to_signed(other, chain_id)?;
                        let _ = signed.recover_signer();
                        Some(signed)
                    }
                })
                .collect()
        };
        self.metrics
            .sender_recovery_duration_seconds
            .record(sender_recovery_start.elapsed().as_secs_f64());

        for (index, parsed) in parsed_transactions.iter().enumerate() {
            match parsed {
                ParsedTransaction::InternalStartBlock { .. } => {
                    continue;
                }
                ParsedTransaction::BatchPostingReport(report) => {
                    let report_tx = internal_tx::build_batch_posting_report_tx(
                        chain_id,
                        context.derived.arbos_version,
                        report,
                        &input.message,
                    )
                    .map_err(|err| BlockProducerError::Parse(err.to_string()))?;
                    let transaction_start = Instant::now();
                    execute_and_commit_tx(executor, &report_tx, "BatchPostingReport")?;
                    self.engine_metrics
                        .record_transaction_execution(transaction_start.elapsed());
                    transactions.push(report_tx);
                    continue;
                }
                _ => {}
            }

            let signed_tx = match pre_recovered.get(index).and_then(|signed| signed.clone()) {
                Some(tx) => tx,
                None => {
                    debug!(target: "block_producer", ?parsed, "Skipping unparseable transaction");
                    continue;
                }
            };

            let recovered = match signed_tx.clone().try_into_recovered() {
                Ok(recovered) => recovered,
                Err(err) => {
                    warn!(target: "block_producer", error = %err, "Failed to recover tx sender, skipping");
                    continue;
                }
            };
            let tx_hash = *signed_tx.tx_hash();
            let transaction_start = Instant::now();
            let (exec_outcome, hostio_records) =
                with_trace_buffer(|| executor.execute_transaction_without_commit(recovered));
            match exec_outcome {
                Ok(result) => {
                    let commit_result = executor.try_commit_transaction(result);
                    match commit_result {
                        Ok(_) => {
                            self.engine_metrics
                                .record_transaction_execution(transaction_start.elapsed());
                            transactions.push(signed_tx);
                            if !hostio_records.is_empty() {
                                cache_trace(tx_hash, hostio_records);
                            }
                            drain_scheduled_txs(executor, &mut transactions, &self.engine_metrics);
                        }
                        Err(err) => {
                            warn!(target: "block_producer", error = %err, "Failed to commit transaction");
                        }
                    }
                }
                Err(ref err) if is_block_gas_limit_reached(err) => break,
                Err(err) => {
                    warn!(target: "block_producer", error = %err, "Transaction execution failed, skipping");
                }
            }
        }
        Ok(transactions)
    }

    fn compute_state_root(
        &self,
        hashed_state: &HashedPostState,
        streaming: Option<(StreamingStateRoot, HashedPostState)>,
        block_number: u64,
        gas_used: u64,
    ) -> Result<(B256, TrieUpdates), BlockProducerError> {
        let streaming_outcome = streaming.map(|(streaming, final_state_update)| {
            streaming.finish(final_state_update, &self.streaming_metrics)
        });
        let state_root_start = Instant::now();
        let state_root_task_failed = matches!(streaming_outcome, Some(Err(_)));
        let attempt = match (self.state_root_strategy, streaming_outcome) {
            (StateRootStrategy::Streaming, Some(outcome)) => Some(outcome.map(|outcome| {
                self.checked_streaming_state_root(&outcome, hashed_state, block_number)
            })),
            (StateRootStrategy::Streaming | StateRootStrategy::ParallelAfterExecution, _) => {
                let (overlay, prefix_sets) = self.legacy_state_root_input(hashed_state);
                Some(
                    compute_parallel_state_root(overlay, prefix_sets).map_err(|err| {
                        BlockProducerError::Execution(format!("parallel state root: {err}"))
                    }),
                )
            }
            (StateRootStrategy::SerialAfterExecution, _) => None,
        };
        let (state_root, trie_updates) = match attempt {
            Some(Ok(result)) => result,
            attempt => {
                if let Some(Err(err)) = attempt {
                    warn!(target: "block_producer", %err, "Falling back to the serial state root");
                    self.engine_metrics
                        .block_validation
                        .state_root_parallel_fallback_total
                        .increment(1);
                }
                let (overlay, prefix_sets) = self.legacy_state_root_input(hashed_state);
                let result = compute_serial_state_root(overlay, prefix_sets)
                    .map_err(|err| BlockProducerError::Execution(format!("state root: {err}")))?;
                if state_root_task_failed {
                    self.engine_metrics
                        .block_validation
                        .state_root_task_fallback_success_total
                        .increment(1);
                }
                result
            }
        };
        let state_root_duration = state_root_start.elapsed();
        self.engine_metrics
            .block_validation
            .record_state_root(&trie_updates, state_root_duration.as_secs_f64());
        self.engine_metrics
            .record_state_root_gas_bucket(gas_used, state_root_duration.as_secs_f64());
        Ok((state_root, trie_updates))
    }

    fn checked_streaming_state_root(
        &self,
        outcome: &StateRootComputeOutcome,
        hashed_state: &HashedPostState,
        block_number: u64,
    ) -> (B256, TrieUpdates) {
        let task_result = (outcome.state_root, outcome.trie_updates.as_ref().clone());
        if !self.always_compare_trie_updates {
            return task_result;
        }
        let (overlay, prefix_sets) = self.legacy_state_root_input(hashed_state);
        match compute_serial_state_root(overlay, prefix_sets) {
            Ok((serial_root, _)) if serial_root == outcome.state_root => task_result,
            Ok((serial_root, serial_trie_updates)) => {
                self.streaming_metrics
                    .streaming_state_root_mismatches_total
                    .increment(1);
                warn!(
                    target: "block_producer",
                    block_num = block_number,
                    task_root = ?outcome.state_root,
                    ?serial_root,
                    "State root task disagrees with serial computation"
                );
                (serial_root, serial_trie_updates)
            }
            Err(err) => {
                warn!(target: "block_producer", %err, "Error comparing trie updates");
                task_result
            }
        }
    }

    fn commit_block(&self, pending: PendingBlock) -> Result<ProducedBlock, BlockProducerError> {
        let commit_start = Instant::now();
        let PendingBlock {
            sealed_block: sealed,
            state_bundle: bundle,
            transaction_receipts: receipts,
            total_gas_used: gas_used,
            evm_execution_duration: execution_duration,
            hashed_post_state: hashed_state,
            trie_updates,
            send_root,
            state_root,
            block_build_duration,
            cache_lookups,
        } = pending;
        let block_hash = sealed.hash();
        let l2_block_number = sealed.number();

        let cache_update_start = Instant::now();
        self.caches.advance(block_hash, &bundle);
        let cache_update_duration = cache_update_start.elapsed();
        self.metrics
            .cache_update_duration_seconds
            .record(cache_update_duration.as_secs_f64());

        // Buffer block in memory for batched persistence.
        {
            let recovered = Arc::new(RecoveredBlock::new_sealed(sealed.clone(), vec![]));
            let execution_output = BlockExecutionOutput {
                state: bundle,
                result: BlockExecutionResult {
                    receipts,
                    requests: Default::default(),
                    gas_used,
                    blob_gas_used: 0,
                },
            };
            self.engine_metrics
                .record_block_execution(&execution_output, execution_duration);
            self.engine_metrics
                .record_block_execution_gas_bucket(gas_used, execution_duration);
            let hashed_state = Arc::new(hashed_state.into_sorted());
            let trie_updates = Arc::new(trie_updates.into_sorted());
            self.engine_metrics
                .block_validation
                .hashed_post_state_size
                .record(hashed_state.total_len() as f64);
            self.engine_metrics
                .block_validation
                .trie_updates_sorted_size
                .record(trie_updates.total_len() as f64);
            self.extend_trie_overlay(&hashed_state, &trie_updates);
            let executed = ExecutedBlock::new(
                recovered,
                Arc::new(execution_output),
                ComputedTrieData {
                    hashed_state,
                    trie_updates,
                    anchored_trie_input: None,
                },
            );

            self.in_memory_state
                .update_chain(NewCanonicalChain::Commit {
                    new: vec![executed],
                });

            let sealed_header = SealedHeader::new(sealed.header().clone(), sealed.hash());
            self.in_memory_state.set_canonical_head(sealed_header);
        }

        self.head_block_number
            .store(l2_block_number, Ordering::SeqCst);

        let num_txs = sealed.body().transactions.len();
        // Update block producer metrics.
        {
            self.metrics.head_block.set(l2_block_number as f64);
            self.metrics.blocks_produced_total.increment(1);
            self.metrics.gas_processed_total.increment(gas_used);
            self.metrics
                .transactions_processed_total
                .increment(num_txs as u64);
            self.metrics
                .cache_account_hits_total
                .increment(cache_lookups.account_hits);
            self.metrics
                .cache_account_misses_total
                .increment(cache_lookups.account_misses);
            self.metrics
                .cache_storage_hits_total
                .increment(cache_lookups.storage_hits);
            self.metrics
                .cache_storage_misses_total
                .increment(cache_lookups.storage_misses);
            self.metrics
                .cache_code_hits_total
                .increment(cache_lookups.code_hits);
            self.metrics
                .cache_code_misses_total
                .increment(cache_lookups.code_misses);
        }

        if self.flush.record_block() {
            self.start_async_flush();
        }

        debug!(
            target: "block_producer",
            block_num = l2_block_number,
            ?block_hash,
            ?send_root,
            ?state_root,
            num_txs,
            gas_used,
            "Produced block"
        );
        self.progress_counters
            .record_block(l2_block_number, num_txs as u64, gas_used);

        let commit_duration = commit_start.elapsed();
        self.metrics
            .commit_duration_seconds
            .record(commit_duration.as_secs_f64());
        self.engine_metrics
            .block_validation
            .total_duration
            .record((block_build_duration + commit_duration).as_secs_f64());

        Ok(ProducedBlock {
            block_hash,
            send_root,
        })
    }

    fn start_async_flush(&self) {
        let mut blocks: Vec<ExecutedBlock<ArbPrimitives>> = Vec::new();
        if let Some(head_state) = self.in_memory_state.head_state() {
            for block_state in head_state.chain() {
                blocks.push(block_state.block().clone());
            }
        }
        blocks.reverse();
        self.flush.start(blocks);
    }
}

#[async_trait::async_trait]
impl<Provider> BlockProducer for ArbBlockProducer<Provider>
where
    Provider: BlockNumReader
        + BlockReaderIdExt
        + HeaderProvider<Header = Header>
        + StateProviderFactory
        + Send
        + Sync
        + 'static,
{
    fn cache_init_message(&self, l2_msg: &[u8]) -> Result<(), BlockProducerError> {
        let init_msg = parse_init_message(l2_msg)
            .map_err(|err| BlockProducerError::Parse(format!("init message: {err}")))?;

        info!(
            target: "block_producer",
            chain_id = %init_msg.chain_id,
            initial_l1_base_fee = %init_msg.initial_l1_base_fee,
            "Cached Init message params"
        );

        *self.cached_init.lock() = Some(init_msg);
        Ok(())
    }

    async fn produce_block(
        &self,
        message_index: u64,
        message: MessageWithMetadata,
        next_message: Option<MessageWithMetadata>,
    ) -> Result<ProducedBlock, BlockProducerError> {
        let (result_sender, result_receiver) = tokio::sync::oneshot::channel();
        self.send_job(ProducerJob::Produce(Box::new(ProduceRequest {
            message_index,
            message,
            next_message,
            result_sender,
        })))?;
        result_receiver.await.map_err(|_| producer_stopped())?
    }

    async fn reset_to_block(&self, target_block_number: u64) -> Result<(), BlockProducerError> {
        let (result_sender, result_receiver) = tokio::sync::oneshot::channel();
        self.send_job(ProducerJob::Reset {
            target_block_number,
            result_sender,
        })?;
        result_receiver.await.map_err(|_| producer_stopped())?
    }

    fn set_finality(
        &self,
        safe: Option<B256>,
        finalized: Option<B256>,
        validated: Option<B256>,
    ) -> Result<(), BlockProducerError> {
        self.finality.update(safe, finalized, validated);

        // Propagate to reth's canonical in-memory state so
        // eth_getBlockByNumber("safe" | "finalized") returns the
        // correct header.
        if let Some(h) = safe
            && let Ok(Some(sealed)) = self.provider.sealed_header_by_hash(h)
        {
            self.in_memory_state.set_safe(sealed);
        }
        if let Some(h) = finalized
            && let Ok(Some(sealed)) = self.provider.sealed_header_by_hash(h)
        {
            self.in_memory_state.set_finalized(sealed);
        }
        self.finality.publish_validated(validated);
        Ok(())
    }

    fn attach_validated_watcher(&self, watcher: Arc<RwLock<B256>>) {
        self.finality.attach_validated_watcher(watcher);
    }
}

// ---------------------------------------------------------------------------
// Helper functions
// ---------------------------------------------------------------------------

/// Derive ArbHeaderInfo from post-execution state.
fn derive_header_info_from_state(
    state_provider: &dyn StateProvider,
    bundle_state: &BundleState,
    coinbase: Address,
) -> Result<Option<ArbHeaderInfo>, BlockProducerError> {
    let read_slot = slot_over_bundle(bundle_state, |addr, slot| {
        state_provider.storage(addr, slot)
    });

    derive_arb_header_info(&read_slot, coinbase)
        .map_err(|err| BlockProducerError::Storage(err.to_string()))
}

fn take_block_bundle(
    db: &mut State<StateProviderDatabase<&(dyn StateProvider + Send)>>,
    finalise_deleted: &FxHashSet<Address>,
    zombie_accounts: &FxHashSet<Address>,
    state_provider: &(dyn StateProvider + Send),
) -> Result<BundleState, BlockProducerError> {
    db.merge_transitions(BundleRetention::Reverts);
    let mut bundle = db.take_bundle();

    augment_bundle_from_cache(&mut bundle, &db.cache, &mut db.database)?;

    let keccak_empty_hash = B256::from(keccak256([]));
    for address in finalise_deleted {
        if zombie_accounts.contains(address) {
            continue;
        }
        if bundle.state.contains_key(address) {
            let existed_before = state_provider
                .basic_account(address)
                .ok()
                .flatten()
                .is_some();
            if existed_before {
                let still_empty = bundle
                    .state
                    .get(address)
                    .and_then(|account| account.info.as_ref())
                    .is_none_or(|info| {
                        info.nonce == 0
                            && info.balance.is_zero()
                            && info.code_hash == keccak_empty_hash
                    });
                if still_empty && let Some(bundle_account) = bundle.state.get_mut(address) {
                    bundle_account.info = None;
                }
            } else {
                let still_empty = bundle
                    .state
                    .get(address)
                    .and_then(|account| account.info.as_ref())
                    .is_none_or(|info| {
                        info.nonce == 0
                            && info.balance.is_zero()
                            && info.code_hash == keccak_empty_hash
                    });
                if still_empty {
                    bundle.state.remove(address);
                }
            }
            continue;
        }
        if let Ok(Some(account)) = state_provider.basic_account(address) {
            let was_originally_empty = account.balance.is_zero()
                && account.nonce == 0
                && account
                    .bytecode_hash
                    .is_none_or(|hash| hash == keccak_empty_hash);
            if was_originally_empty {
                continue;
            }
            bundle.state.insert(
                *address,
                BundleAccount {
                    info: None, // signals trie deletion
                    original_info: None,
                    storage: Default::default(),
                    status: AccountStatus::Changed,
                },
            );
        }
    }

    filter_unchanged_storage(&mut bundle);
    delete_empty_accounts(&mut bundle, zombie_accounts, &mut db.database)?;
    Ok(bundle)
}

/// Runs the retry transactions queued by the previous transaction in the same block. Retries
/// queued by a retry run after the ones already waiting.
fn drain_scheduled_txs(
    executor: &mut ProducerExecutor<'_, '_, '_>,
    transactions: &mut Vec<ArbTransactionSigned>,
    metrics: &EngineApiMetrics,
) {
    while let Some(encoded) = executor.next_scheduled_tx() {
        let Ok(retry_tx) = ArbTransactionSigned::decode_2718(&mut &encoded[..]) else {
            continue;
        };

        let retry_signed = retry_tx.clone();
        let retry_hash = *retry_signed.tx_hash();

        let recovered_retry = match retry_tx.try_into_recovered() {
            Ok(retry) => retry,
            Err(err) => {
                warn!(
                    target: "block_producer",
                    error = %err,
                    "Failed to recover auto-redeem tx sender"
                );
                continue;
            }
        };

        let transaction_start = Instant::now();
        let (retry_outcome, retry_records) =
            with_trace_buffer(|| executor.execute_transaction_without_commit(recovered_retry));
        let retry_result = match retry_outcome {
            Ok(result) => result,
            Err(err) => {
                warn!(
                    target: "block_producer",
                    error = %err,
                    "Auto-redeem tx execution failed"
                );
                continue;
            }
        };

        let commit_result = executor.try_commit_transaction(retry_result);
        if let Err(err) = commit_result {
            warn!(
                target: "block_producer",
                error = %err,
                "Failed to commit auto-redeem tx"
            );
            continue;
        }

        metrics.record_transaction_execution(transaction_start.elapsed());
        transactions.push(retry_signed);
        if !retry_records.is_empty() {
            cache_trace(retry_hash, retry_records);
        }
    }
}

#[cfg(test)]
mod tests {
    use alloy_primitives::{Bytes, map::B256Map};
    use revm::{Database, bytecode::Bytecode, database::EmptyDB};

    use super::*;

    fn unflushed_contract() -> (B256Map<Bytecode>, Bytecode, B256) {
        let code = Bytecode::new_raw(Bytes::from_static(&[0x60, 0x00, 0x60, 0x00, 0xf3]));
        let hash = code.hash_slow();
        let mut contracts = B256Map::default();
        contracts.insert(hash, code.clone());
        (contracts, code, hash)
    }

    #[test]
    fn cache_seeding_answers_the_lookup_without_entering_the_output_bundle() {
        let (contracts, code, hash) = unflushed_contract();
        let mut db = StateBuilder::new()
            .with_database(EmptyDB::default())
            .with_cached_prestate(CacheState {
                contracts,
                ..Default::default()
            })
            .with_bundle_update()
            .build();

        assert_eq!(db.code_by_hash(hash).expect("code_by_hash"), code);
        db.merge_transitions(BundleRetention::Reverts);
        assert!(db.take_bundle().contracts.is_empty());
    }

    #[test]
    fn bundle_seeding_leaks_the_seed_into_the_output_bundle() {
        let (contracts, code, hash) = unflushed_contract();
        let mut db = StateBuilder::new()
            .with_database(EmptyDB::default())
            .with_bundle_prestate(BundleState {
                contracts,
                ..Default::default()
            })
            .with_bundle_update()
            .build();

        assert_eq!(db.code_by_hash(hash).expect("code_by_hash"), code);
        db.merge_transitions(BundleRetention::Reverts);
        assert_eq!(db.take_bundle().contracts.len(), 1);
    }

    #[test]
    fn a_cache_prestate_overrides_a_bundle_prestate() {
        let (contracts, code, hash) = unflushed_contract();
        let mut db = StateBuilder::new()
            .with_database(EmptyDB::default())
            .with_bundle_prestate(BundleState {
                contracts: contracts.clone(),
                ..Default::default()
            })
            .with_cached_prestate(CacheState {
                contracts,
                ..Default::default()
            })
            .with_bundle_update()
            .build();

        assert_eq!(db.code_by_hash(hash).expect("code_by_hash"), code);
        db.merge_transitions(BundleRetention::Reverts);
        assert!(db.take_bundle().contracts.is_empty());
    }
}
