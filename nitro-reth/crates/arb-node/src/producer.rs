// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
//! Block producer implementation.
//!
//! Produces blocks from L1 incoming messages by parsing transactions,
//! executing them against the current state, and persisting the results.

use std::{
    sync::{
        Arc,
        atomic::{AtomicBool, AtomicU64, Ordering},
    },
    time::Instant,
};

use alloy_consensus::{
    Block, BlockBody, BlockHeader, EMPTY_OMMER_ROOT_HASH, Header, TxReceipt, proofs,
    transaction::{SignerRecoverable, TxHashRef},
};
use alloy_eips::eip2718::Decodable2718;
use alloy_evm::{
    EvmFactory,
    block::{BlockExecutor, BlockExecutorFactory},
};
use alloy_primitives::{Address, B64, B256, Bytes, U256};
use alloy_rpc_types_eth::BlockNumberOrTag;
use arb_evm::{
    ArbBlockExecutor, ArbEvm, ArbReceiptBuilder,
    block_producer::{
        BlockProducerError, ProducedBlock, augment_bundle_from_cache, create_internal_tx,
        delete_empty_accounts, execute_and_commit_tx, filter_unchanged_storage,
    },
    build::is_block_gas_limit_reached,
    config::{ArbEvmConfig, arbos_version_from_mix_hash, monotonic_l1_block_number},
    multi_gas::MultiGasInspector,
};
use arb_primitives::{
    ArbPrimitives,
    signed_tx::{ArbTransactionSigned, ArbTypedTransaction},
};
use arb_rpc::block_producer::BlockProducer;
use arbos::{
    header::{ArbHeaderInfo, compute_arbos_mixhash, derive_arb_header_info},
    internal_tx::{self, recorded_l1_block_number},
    parse_l2::{ParsedTransaction, parse_l2_transactions, parsed_tx_to_signed},
    types::{MessageWithMetadata, parse_init_message},
};
use parking_lot::{Mutex, RwLock};
use reth_chain_state::{CanonicalInMemoryState, ExecutedBlock, NewCanonicalChain};
use reth_engine_tree::tree::EngineApiMetrics;
use reth_evm::ConfigureEvm;
use reth_execution_cache::{CachedStateMetrics, CachedStateProvider, ExecutionCache};
use reth_metrics::{
    Metrics,
    metrics::{self, Counter, Gauge, Histogram},
};
use reth_primitives_traits::{NodePrimitives, SealedHeader, logs_bloom};
use reth_provider::{BlockNumReader, BlockReaderIdExt, HeaderProvider, StateProviderFactory};
use reth_revm::database::StateProviderDatabase;
use reth_storage_api::{StateProvider, StateProviderBox};
use reth_trie_common::{HashedPostState, TrieInputSorted};
use revm::database::{BundleState, StateBuilder};
use revm_database::{CacheState, State, states::bundle_state::BundleRetention};
use tracing::{debug, info, warn};

use crate::{
    chainspec::ArbChainSpec,
    flush::{FlushScheduler, read_dirty_pages_mb},
    genesis,
    progress::ProgressCounters,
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
impl<N> InMemoryStateAccess for reth_provider::providers::BlockchainProvider<N>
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
    static MAX: std::sync::OnceLock<usize> = std::sync::OnceLock::new();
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
    /// Time spent deriving the header, calculating body roots, and publishing canonical state.
    post_processing_duration_seconds: Histogram,
}

/// Block producer using reth's save_blocks(Full) for persistence.
pub struct ArbBlockProducer<Provider> {
    provider: Provider,
    chain_spec: Arc<ArbChainSpec>,
    evm_config: ArbEvmConfig<ArbChainSpec>,
    in_memory_state: CanonicalInMemoryState<ArbPrimitives>,
    head_block_num: AtomicU64,
    blocks_since_flush: AtomicU64,
    scheduler: Mutex<FlushScheduler>,
    accumulated_trie_input: Mutex<Arc<TrieInputSorted>>,
    flushing_trie_input: Mutex<Option<Arc<TrieInputSorted>>>,
    pending_flush: AtomicBool,
    produce_lock: tokio::sync::Mutex<()>,
    cached_init: Mutex<Option<arbos::types::ParsedInitMessage>>,
    /// Finality markers propagated by `nitroexecution_setFinalityData`.
    finality: Mutex<FinalityMarkers>,
    /// External shared slot pushed to on every set_finality update so
    /// the `arb_getValidatedBlock` RPC handler can read it without
    /// holding a strong reference to the producer.
    validated_watcher: Mutex<Option<Arc<RwLock<B256>>>>,
    cross_block_cache_size: usize,
    cached_execution: Mutex<Option<CachedExecution>>,
    cached_prestate: Mutex<Option<CachedPrestate>>,
    progress_counters: Arc<ProgressCounters>,
    metrics: ArbBlockProducerMetrics,
    engine_metrics: EngineApiMetrics,
}

#[derive(Debug, Default, Clone)]
struct FinalityMarkers {
    safe: Option<B256>,
    finalized: Option<B256>,
    validated: Option<B256>,
}

struct CachedExecution {
    parent_hash: B256,
    cache: ExecutionCache,
}

struct CachedPrestate {
    parent_hash: B256,
    contracts: Arc<alloy_primitives::map::B256Map<revm::bytecode::Bytecode>>,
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
        head_block: u64,
    ) -> (Self, Arc<ProgressCounters>) {
        let progress_counters = Arc::new(ProgressCounters::new(head_block));
        let producer = Self {
            provider,
            chain_spec,
            evm_config,
            in_memory_state,
            head_block_num: AtomicU64::new(head_block),
            blocks_since_flush: AtomicU64::new(0),
            scheduler: Mutex::new(FlushScheduler::new(flush_interval)),
            accumulated_trie_input: Mutex::new(Arc::new(TrieInputSorted::default())),
            flushing_trie_input: Mutex::new(None),
            pending_flush: AtomicBool::new(false),
            produce_lock: tokio::sync::Mutex::new(()),
            cached_init: Mutex::new(None),
            finality: Mutex::new(FinalityMarkers::default()),
            validated_watcher: Mutex::new(None),
            progress_counters: Arc::clone(&progress_counters),
            cross_block_cache_size,
            cached_execution: Mutex::new(None),
            cached_prestate: Mutex::new(None),
            metrics: ArbBlockProducerMetrics::default(),
            engine_metrics: EngineApiMetrics::default(),
        };
        (producer, progress_counters)
    }

    fn get_or_create_execution_cache(&self, parent_hash: B256) -> ExecutionCache {
        let mut guard = self.cached_execution.lock();
        if let Some(cached) = guard.as_ref()
            && cached.parent_hash == parent_hash
        {
            return cached.cache.clone();
        }
        let cache = ExecutionCache::new(self.cross_block_cache_size);
        *guard = Some(CachedExecution {
            parent_hash,
            cache: cache.clone(),
        });
        cache
    }

    fn advance_execution_cache(&self, new_block_hash: B256, bundle: &BundleState) {
        let mut guard = self.cached_execution.lock();
        if let Some(cached) = guard.as_mut() {
            if cached.cache.insert_state(bundle).is_err() {
                *guard = None;
            } else {
                cached.parent_hash = new_block_hash;
            }
        }
    }

    fn invalidate_execution_cache(&self) {
        *self.cached_execution.lock() = None;
    }

    fn get_or_build_prestate(
        &self,
        parent_hash: B256,
        head_state: Option<&reth_chain_state::BlockState<ArbPrimitives>>,
    ) -> Arc<alloy_primitives::map::B256Map<revm::bytecode::Bytecode>> {
        let mut cache = self.cached_prestate.lock();
        if let Some(c) = cache.as_ref()
            && c.parent_hash == parent_hash
        {
            return c.contracts.clone();
        }
        let mut contracts: alloy_primitives::map::B256Map<revm::bytecode::Bytecode> =
            Default::default();
        if let Some(head_state) = head_state {
            for block_state in head_state.chain() {
                let exec_output = &block_state.block().execution_output;
                for (hash, code) in &exec_output.state.contracts {
                    contracts.entry(*hash).or_insert_with(|| code.clone());
                }
            }
        }
        let arc = Arc::new(contracts);
        *cache = Some(CachedPrestate {
            parent_hash,
            contracts: arc.clone(),
        });
        arc
    }

    fn extend_cached_prestate(&self, new_block_hash: B256, bundle: &BundleState) {
        let mut cache = self.cached_prestate.lock();
        let mut contracts = cache
            .take()
            .map(|cached| Arc::unwrap_or_clone(cached.contracts))
            .unwrap_or_default();
        for (hash, code) in &bundle.contracts {
            contracts.entry(*hash).or_insert_with(|| code.clone());
        }
        *cache = Some(CachedPrestate {
            parent_hash: new_block_hash,
            contracts: Arc::new(contracts),
        });
    }

    fn invalidate_cached_prestate(&self) {
        *self.cached_prestate.lock() = None;
    }

    /// Currently-tracked finality markers (for RPC / debugging use).
    pub fn finality_markers(&self) -> (Option<B256>, Option<B256>, Option<B256>) {
        let f = self.finality.lock();
        (f.safe, f.finalized, f.validated)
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
        let head = self.head_block_num.load(Ordering::SeqCst);
        if head > 0 {
            Ok(head)
        } else {
            self.provider
                .last_block_number()
                .map_err(|e| BlockProducerError::StateAccess(e.to_string()))
        }
    }

    /// Get the parent sealed header for block production.
    fn parent_header(&self, head_num: u64) -> Result<SealedHeader<Header>, BlockProducerError> {
        self.provider
            .sealed_header_by_number_or_tag(BlockNumberOrTag::Number(head_num))
            .map_err(|e| BlockProducerError::StateAccess(e.to_string()))?
            .ok_or_else(|| {
                BlockProducerError::StateAccess(format!("Parent block {head_num} not found"))
            })
    }

    fn drain_completed_flush(&self) -> bool {
        if !self.pending_flush.load(Ordering::SeqCst) {
            return false;
        }
        let Some(result) = crate::launcher::try_flush_result() else {
            return false;
        };
        self.in_memory_state
            .remove_persisted_blocks(result.last_num_hash);
        *self.flushing_trie_input.lock() = None;
        self.pending_flush.store(false, Ordering::SeqCst);
        self.invalidate_cached_prestate();
        let commit_latency_ms = result.duration.as_millis() as u64;
        self.metrics
            .flush_commit_duration_seconds
            .record(result.duration.as_secs_f64());
        let flush_interval_current = {
            let mut sched = self.scheduler.lock();
            sched.observe(commit_latency_ms);
            sched.current_interval()
        };
        let dirty_pages_mb = read_dirty_pages_mb().unwrap_or(0);
        let chain_len_unflushed = self
            .in_memory_state
            .head_state()
            .map(|s| s.chain().count())
            .unwrap_or(0) as u64;
        debug!(
            target: "block_producer",
            flushed = result.count,
            last_block = result.last_num_hash.number,
            mdbx_commit_latency_ms = commit_latency_ms,
            dirty_pages_mb,
            flush_interval_current,
            chain_len_unflushed,
            "block flush"
        );
        self.progress_counters.record_flush(
            result.last_num_hash.number,
            result.count as u64,
            commit_latency_ms,
            dirty_pages_mb,
            flush_interval_current,
            chain_len_unflushed,
        );
        true
    }

    async fn apply_backpressure(&self) {
        let chain_len = self
            .in_memory_state
            .head_state()
            .map(|s| s.chain().count())
            .unwrap_or(0);
        let limit = max_inflight();
        if chain_len <= limit {
            return;
        }
        if !self.pending_flush.load(Ordering::SeqCst) {
            self.start_async_flush();
        }
        let start = std::time::Instant::now();
        let notifier = crate::launcher::flush_notifier();
        loop {
            if let Some(n) = notifier.as_ref() {
                // Register interest before checking, so notifications fired
                // between the check and the await are not missed.
                let notified = n.notified();
                if self.drain_completed_flush() {
                    break;
                }
                let waited = tokio::time::timeout(std::time::Duration::from_secs(30), notified)
                    .await
                    .is_ok();
                if !waited {
                    warn!(
                        target: "block_producer",
                        chain_len,
                        waited_ms = start.elapsed().as_millis() as u64,
                        "Backpressure: flush notification timed out, polling once"
                    );
                }
            } else {
                if self.drain_completed_flush() {
                    break;
                }
                tokio::time::sleep(std::time::Duration::from_millis(20)).await;
            }
        }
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
    }

    fn produce_block_with_execution(
        &self,
        input: &MessageWithMetadata,
        parsed_txs: Vec<ParsedTransaction>,
    ) -> Result<ProducedBlock, BlockProducerError> {
        let block_start = Instant::now();
        self.drain_completed_flush();
        let preparation_start = Instant::now();

        let head_num = self.head_block_number()?;
        let l2_block_number = head_num + 1;
        let parent_header = self.parent_header(head_num)?;

        let timestamp = input
            .message
            .header
            .timestamp
            .max(parent_header.timestamp());
        let time_passed = timestamp.saturating_sub(parent_header.timestamp());

        let parent_mix_hash = parent_header.mix_hash().unwrap_or_default();
        let parent_arbos_version = arbos_version_from_mix_hash(&parent_mix_hash);

        // The StartBlock tx carries the reported value verbatim; the EVM sees
        // the monotonic one.
        let l1_block_number = input.message.header.block_number;
        let block_l1_block_number = monotonic_l1_block_number(
            recorded_l1_block_number(l1_block_number, parent_arbos_version),
            &parent_mix_hash,
        );
        let arbos_version = parent_arbos_version; // May upgrade during StartBlock

        // Construct a provisional mix_hash for the EVM environment.
        let send_count = {
            let mut buf = [0u8; 8];
            buf.copy_from_slice(&parent_mix_hash.0[0..8]);
            u64::from_be_bytes(buf)
        };
        let provisional_mix_hash =
            compute_arbos_mixhash(send_count, block_l1_block_number, arbos_version, false);

        // Open state at parent block via block hash.
        let raw_state_provider = self
            .provider
            .state_by_block_hash(parent_header.hash())
            .map_err(|e| BlockProducerError::StateAccess(e.to_string()))?;

        let execution_cache = self.get_or_create_execution_cache(parent_header.hash());
        let state_provider: StateProviderBox = Box::new(CachedStateProvider::new_prewarm(
            raw_state_provider,
            execution_cache,
            CachedStateMetrics::default(),
        ));

        // Read the L2 baseFee from the parent's committed state.
        let l2_base_fee = {
            let read_slot = |addr: Address, slot: B256| state_provider.storage(addr, slot);
            arbos::header::read_l2_base_fee(&read_slot)
                .map_err(|e| BlockProducerError::Storage(e.to_string()))?
                .or(parent_header.base_fee_per_gas())
        };

        // Build a provisional header for the EVM config.
        let provisional_header = Header {
            parent_hash: parent_header.hash(),
            ommers_hash: EMPTY_OMMER_ROOT_HASH,
            beneficiary: input.message.header.poster,
            state_root: B256::ZERO, // placeholder
            transactions_root: B256::ZERO,
            receipts_root: B256::ZERO,
            withdrawals_root: None,
            logs_bloom: Default::default(),
            timestamp,
            mix_hash: provisional_mix_hash,
            nonce: B64::from(input.delayed_messages_read.to_be_bytes()),
            base_fee_per_gas: l2_base_fee,
            number: l2_block_number,
            gas_limit: parent_header.gas_limit(),
            difficulty: U256::from(1),
            gas_used: 0,
            extra_data: Default::default(),
            parent_beacon_block_root: None,
            blob_gas_used: None,
            excess_blob_gas: None,
            requests_hash: None,
        };

        let evm_env = self
            .evm_config
            .evm_env(&provisional_header)
            .map_err(|_| BlockProducerError::Execution("evm_env construction failed".into()))?;

        // Bytecodes of contracts deployed in blocks that are executed but not yet
        // flushed; the DB has no code for them, so a call into one would execute
        // against empty code. They go in the cache rather than the bundle:
        // `code_by_hash` checks `cache.contracts` before the database, and the
        // cache is not part of this block's output.
        let prestate = {
            let head_state_opt = self.in_memory_state.state_by_hash(parent_header.hash());
            let contracts =
                self.get_or_build_prestate(parent_header.hash(), head_state_opt.as_deref());
            CacheState {
                contracts: (*contracts).clone(),
                ..Default::default()
            }
        };

        let mut db = StateBuilder::new()
            .with_database(StateProviderDatabase::new(state_provider.as_ref()))
            .with_cached_prestate(prestate)
            .with_bundle_update()
            .build();

        let chain_id = self.chain_spec.chain().id();

        if let Some(init_msg) = self.cached_init.lock().take() {
            genesis::apply_cached_init(
                &mut db,
                &init_msg,
                chain_id,
                parent_arbos_version,
                l2_block_number,
            )
            .map_err(|e| BlockProducerError::Execution(e.to_string()))?;
        }

        let parent_extra = parent_header.extra_data().to_vec();
        let mut exec_extra = parent_extra.clone();
        exec_extra.resize(32, 0);
        exec_extra.extend_from_slice(&input.delayed_messages_read.to_be_bytes());

        let exec_ctx = alloy_evm::eth::EthBlockExecutionCtx {
            tx_count_hint: Some(parsed_txs.len() + 2), // +2 for internal txs
            parent_hash: parent_header.hash(),
            parent_beacon_block_root: None,
            ommers: &[],
            withdrawals: None,
            extra_data: exec_extra.into(),
        };

        // Create the block executor via the factory. A multi-gas inspector is
        // installed so the v60 multi-dimensional pricing backlog is driven by
        // per-opcode resource attribution; it publishes each tx's multi-gas to
        // the shared sink the executor reads.
        let multi_gas_sink = arb_evm::multi_gas::MultiGasSink::default();
        let evm = self
            .evm_config
            .block_executor_factory()
            .evm_factory()
            .create_evm_with_inspector(
                &mut db,
                evm_env.clone(),
                MultiGasInspector::with_sink(multi_gas_sink.clone()),
            );
        let mut executor = self
            .evm_config
            .block_executor_factory()
            .create_arb_executor(evm, exec_ctx, chain_id);
        executor.set_multi_gas_sink(multi_gas_sink);
        executor.arb_ctx.l2_block_number = l2_block_number;
        executor.arb_ctx.l1_block_number = block_l1_block_number;

        // 256-ancestor populate only fires on a cold cache.
        let l2_hash_entries = {
            let mut entries = Vec::new();
            let parent_num = l2_block_number.saturating_sub(1);
            entries.push((parent_num, parent_header.hash()));
            let cache_cold = parent_num > 1
                && self
                    .evm_config
                    .executor_factory
                    .arb_evm_factory()
                    .chain_caches()
                    .l2_block_hashes
                    .lock()
                    .get(&parent_num.saturating_sub(1))
                    .is_none();
            if cache_cold {
                let mut hash = parent_header.parent_hash();
                for i in 2..=256u64 {
                    let Some(n) = l2_block_number.checked_sub(i) else {
                        break;
                    };
                    entries.push((n, hash));
                    match self
                        .provider
                        .sealed_header_by_number_or_tag(BlockNumberOrTag::Number(n))
                    {
                        Ok(Some(h)) => hash = h.parent_hash(),
                        _ => break,
                    }
                }
            }
            entries
        };

        self.metrics
            .preparation_duration_seconds
            .record(preparation_start.elapsed().as_secs_f64());
        let execution_start = Instant::now();

        // Apply pre-execution changes (loads ArbOS state, fee accounts, block hashes).
        let pre_execution_start = Instant::now();
        let pre_execution_result = executor.apply_pre_execution_changes();
        self.engine_metrics
            .record_pre_execution(pre_execution_start.elapsed());
        pre_execution_result
            .map_err(|e| BlockProducerError::Execution(format!("pre-exec: {e}")))?;

        for (l2_num, hash) in l2_hash_entries {
            executor
                .precompile_ctx
                .block
                .cache_l2_block_hash(l2_num, hash);
        }

        let mut all_txs: Vec<ArbTransactionSigned> = Vec::new();

        // 1. Generate and execute the StartBlock internal tx (always first).
        let l1_base_fee = input.message.header.l1_base_fee.unwrap_or(U256::ZERO);
        let start_block_data = internal_tx::encode_start_block(
            l1_base_fee,
            l1_block_number,
            l2_block_number,
            time_passed,
        );

        let start_block_tx = create_internal_tx(chain_id, &start_block_data);
        let transaction_start = Instant::now();
        let start_block_result =
            execute_and_commit_tx(&mut executor, &start_block_tx, "StartBlock");
        start_block_result?;
        self.engine_metrics
            .record_transaction_execution(transaction_start.elapsed());
        all_txs.push(start_block_tx);

        // Warm sender caches in parallel; kinds with an embedded `from` are skipped.
        let sender_recovery_start = Instant::now();
        let pre_recovered: Vec<Option<ArbTransactionSigned>> = {
            use rayon::prelude::*;
            parsed_txs
                .par_iter()
                .map(|parsed| match parsed {
                    ParsedTransaction::InternalStartBlock { .. }
                    | ParsedTransaction::BatchPostingReport { .. } => None,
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

        // 2. Execute parsed user transactions.
        for (idx, parsed) in parsed_txs.iter().enumerate() {
            match parsed {
                ParsedTransaction::InternalStartBlock { .. } => {
                    // StartBlock is handled above, skip.
                    continue;
                }
                ParsedTransaction::BatchPostingReport {
                    batch_timestamp,
                    batch_poster,
                    batch_number,
                    l1_base_fee_estimate,
                    extra_gas,
                    ..
                } => {
                    // Delayed message kind=13 contains a batch posting report.
                    // Encode as V1 or V2 based on parent ArbOS version.
                    let report_data =
                        if parent_arbos_version >= arb_chainspec::arbos_version::ARBOS_VERSION_50 {
                            // V2: pass raw batch data stats + extra_gas.
                            let stats = input.message.batch_data_stats.unwrap_or_default();
                            let (length, non_zeros) = (stats.length, stats.non_zeros);
                            internal_tx::encode_batch_posting_report_v2(
                                *batch_timestamp,
                                *batch_poster,
                                *batch_number,
                                length,
                                non_zeros,
                                *extra_gas,
                                *l1_base_fee_estimate,
                            )
                        } else {
                            // V1: combine legacy gas cost + extra_gas into single field.
                            let legacy_gas = input.message.legacy_batch_gas_cost.unwrap_or(0);
                            let batch_data_gas = legacy_gas.saturating_add(*extra_gas);
                            internal_tx::encode_batch_posting_report(
                                *batch_timestamp,
                                *batch_poster,
                                *batch_number,
                                batch_data_gas,
                                *l1_base_fee_estimate,
                            )
                        };
                    let report_tx = create_internal_tx(chain_id, &report_data);
                    let transaction_start = Instant::now();
                    let report_result =
                        execute_and_commit_tx(&mut executor, &report_tx, "BatchPostingReport");
                    report_result?;
                    self.engine_metrics
                        .record_transaction_execution(transaction_start.elapsed());
                    all_txs.push(report_tx);
                    continue;
                }
                _ => {}
            }

            let signed_tx = match pre_recovered.get(idx).and_then(|s| s.clone()) {
                Some(tx) => tx,
                None => {
                    debug!(target: "block_producer", ?parsed, "Skipping unparseable transaction");
                    continue;
                }
            };

            let recovered = match signed_tx.clone().try_into_recovered() {
                Ok(r) => r,
                Err(e) => {
                    warn!(target: "block_producer", error = %e, "Failed to recover tx sender, skipping");
                    // Go charges TX_GAS when types.Sender fails.
                    executor.deduct_failed_tx_gas(true);
                    continue;
                }
            };
            let tx_hash = *signed_tx.tx_hash();
            let transaction_start = Instant::now();
            let (exec_outcome, hostio_records) = arb_rpc::stylus_tracer::with_trace_buffer(|| {
                executor.execute_transaction_without_commit(recovered)
            });
            match exec_outcome {
                Ok(result) => {
                    let commit_result = executor.commit_transaction(result);
                    match commit_result {
                        Ok(_) => {
                            self.engine_metrics
                                .record_transaction_execution(transaction_start.elapsed());
                            all_txs.push(signed_tx);
                            if !hostio_records.is_empty() {
                                arb_rpc::stylus_tracer::cache_trace(tx_hash, hostio_records);
                            }
                            drain_scheduled_txs(&mut executor, &mut all_txs, &self.engine_metrics);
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

        let zombie_accounts = executor.zombie_accounts().clone();
        let finalise_deleted = executor.finalise_deleted().clone();

        let post_execution_start = Instant::now();
        let finish_result = executor.finish();
        self.engine_metrics
            .record_post_execution(post_execution_start.elapsed());
        let (_, exec_result) =
            finish_result.map_err(|e| BlockProducerError::Execution(format!("finish: {e}")))?;
        let execution_duration = execution_start.elapsed();
        let gas_used = exec_result.gas_used;

        let receipts: Vec<arb_primitives::ArbReceipt> = exec_result.receipts;

        let bundle_processing_start = Instant::now();
        db.merge_transitions(BundleRetention::Reverts);
        let mut bundle = db.take_bundle();

        augment_bundle_from_cache(&mut bundle, &db.cache, &mut db.database)?;

        // Mark per-tx finalise deletions, skipping zombie accounts.
        let keccak_empty_hash = B256::from(alloy_primitives::keccak256([]));
        for addr in &finalise_deleted {
            if zombie_accounts.contains(addr) {
                continue;
            }
            if bundle.state.contains_key(addr) {
                let existed_before = state_provider.basic_account(addr).ok().flatten().is_some();
                if existed_before {
                    // Account was in the trie. Only mark as deleted if it's
                    // still empty — it may have been re-created with non-zero
                    // state (e.g., nonce=1) by a later tx in this block.
                    let still_empty = bundle
                        .state
                        .get(addr)
                        .and_then(|a| a.info.as_ref())
                        .is_none_or(|info| {
                            info.nonce == 0
                                && info.balance.is_zero()
                                && info.code_hash == keccak_empty_hash
                        });
                    if still_empty && let Some(bundle_acct) = bundle.state.get_mut(addr) {
                        bundle_acct.info = None;
                    }
                } else {
                    let still_empty = bundle
                        .state
                        .get(addr)
                        .and_then(|a| a.info.as_ref())
                        .is_none_or(|info| {
                            info.nonce == 0
                                && info.balance.is_zero()
                                && info.code_hash == keccak_empty_hash
                        });
                    if still_empty {
                        bundle.state.remove(addr);
                    }
                }
                continue;
            }
            if let Ok(Some(acct)) = state_provider.basic_account(addr) {
                let was_originally_empty = acct.balance.is_zero()
                    && acct.nonce == 0
                    && acct.bytecode_hash.is_none_or(|h| h == keccak_empty_hash);
                if was_originally_empty {
                    continue;
                }
                bundle.state.insert(
                    *addr,
                    revm_database::BundleAccount {
                        info: None, // signals trie deletion
                        original_info: None,
                        storage: Default::default(),
                        status: revm_database::AccountStatus::Changed,
                    },
                );
            }
        }

        filter_unchanged_storage(&mut bundle);
        delete_empty_accounts(&mut bundle, &zombie_accounts, &mut db.database)?;
        self.metrics
            .bundle_processing_duration_seconds
            .record(bundle_processing_start.elapsed().as_secs_f64());

        let state_hashing_start = Instant::now();
        let hashed_state =
            HashedPostState::from_bundle_state::<reth_trie_common::KeccakKeyHasher>(bundle.state());
        self.metrics
            .state_hashing_duration_seconds
            .record(state_hashing_start.elapsed().as_secs_f64());

        let state_root_total_start = Instant::now();
        let (state_root, trie_updates, state_root_duration) = {
            let acc_arc = self.accumulated_trie_input.lock().clone();
            let flushing_arc = self.flushing_trie_input.lock().clone();

            let block_state_sorted = hashed_state.clone().into_sorted();
            self.engine_metrics
                .block_validation
                .hashed_post_state_size
                .record(block_state_sorted.total_len() as f64);
            let prefix_sets = block_state_sorted.construct_prefix_sets().freeze();

            let mut new_acc_state = (*acc_arc.state).clone();
            new_acc_state.extend_ref_and_sort(&block_state_sorted);
            let new_acc_state_arc = Arc::new(new_acc_state);

            let (overlay_state_arc, overlay_nodes_arc) = if let Some(f) = &flushing_arc {
                let mut s = (*f.state).clone();
                s.extend_ref_and_sort(&new_acc_state_arc);
                let mut n = (*f.nodes).clone();
                n.extend_ref_and_sort(&acc_arc.nodes);
                (Arc::new(s), Arc::new(n))
            } else {
                (Arc::clone(&new_acc_state_arc), Arc::clone(&acc_arc.nodes))
            };

            let overlay = Arc::new(TrieInputSorted::new(
                overlay_nodes_arc,
                overlay_state_arc,
                Default::default(),
            ));
            self.engine_metrics
                .block_validation
                .anchored_overlay_trie_updates_size
                .record(overlay.nodes.total_len() as f64);
            self.engine_metrics
                .block_validation
                .anchored_overlay_hashed_state_size
                .record(overlay.state.total_len() as f64);

            let state_root_start = Instant::now();
            let state_root_result =
                crate::launcher::compute_parallel_state_root(overlay, prefix_sets);
            let state_root_duration = state_root_start.elapsed();
            let (root, updates) = state_root_result
                .map_err(|e| BlockProducerError::Execution(format!("state root: {e}")))?;

            let mut new_acc_nodes = (*acc_arc.nodes).clone();
            new_acc_nodes.extend_ref_and_sort(&updates.clone_into_sorted());
            *self.accumulated_trie_input.lock() = Arc::new(TrieInputSorted::new(
                Arc::new(new_acc_nodes),
                new_acc_state_arc,
                Default::default(),
            ));

            (root, updates, state_root_duration)
        };
        self.metrics.state_root_overlay_duration_seconds.record(
            state_root_total_start
                .elapsed()
                .saturating_sub(state_root_duration)
                .as_secs_f64(),
        );
        self.engine_metrics
            .block_validation
            .record_state_root(&trie_updates, state_root_duration.as_secs_f64());
        self.engine_metrics
            .record_state_root_gas_bucket(gas_used, state_root_duration.as_secs_f64());
        let post_processing_start = Instant::now();
        // Derive header info (send_root, send_count, etc.) from post-execution state.
        let arb_info = derive_header_info_from_state(
            state_provider.as_ref(),
            &bundle,
            input.message.header.poster,
        )?;

        let final_mix_hash = arb_info
            .as_ref()
            .map(|info| info.compute_mix_hash())
            .unwrap_or(provisional_mix_hash);

        let extra_data: Bytes = arb_info
            .as_ref()
            .map(|info| {
                let mut data = info.send_root.to_vec();
                data.resize(32, 0);
                data.into()
            })
            .unwrap_or_else(|| {
                let mut data = parent_extra.clone();
                data.resize(32, 0);
                data.into()
            });

        let send_root = arb_info
            .as_ref()
            .map(|info| info.send_root)
            .unwrap_or_else(|| {
                if parent_extra.len() >= 32 {
                    B256::from_slice(&parent_extra[..32])
                } else {
                    B256::ZERO
                }
            });

        // Compute receipt-derived fields.
        let logs_bloom_val = logs_bloom(receipts.iter().flat_map(|r| r.logs()));

        let transactions_root =
            proofs::calculate_transaction_root::<ArbTransactionSigned>(&all_txs);
        let receipts_root = proofs::calculate_receipt_root(
            &receipts
                .iter()
                .map(|r| r.with_bloom_ref())
                .collect::<Vec<_>>(),
        );

        let header = Header {
            parent_hash: parent_header.hash(),
            ommers_hash: EMPTY_OMMER_ROOT_HASH,
            beneficiary: input.message.header.poster,
            state_root,
            transactions_root,
            receipts_root,
            withdrawals_root: None,
            logs_bloom: logs_bloom_val,
            timestamp,
            mix_hash: final_mix_hash,
            nonce: B64::from(input.delayed_messages_read.to_be_bytes()),
            base_fee_per_gas: l2_base_fee,
            number: l2_block_number,
            gas_limit: parent_header.gas_limit(),
            difficulty: U256::from(1),
            gas_used,
            extra_data,
            parent_beacon_block_root: None,
            blob_gas_used: None,
            excess_blob_gas: None,
            requests_hash: None,
        };

        let block = Block::<ArbTransactionSigned> {
            header,
            body: BlockBody {
                transactions: all_txs,
                ommers: Default::default(),
                withdrawals: None,
            },
        };

        let sealed = reth_primitives_traits::SealedBlock::seal_slow(block);
        let block_hash = sealed.hash();

        let cache_update_start = Instant::now();
        self.advance_execution_cache(block_hash, &bundle);
        self.extend_cached_prestate(block_hash, &bundle);
        let cache_update_duration = cache_update_start.elapsed();
        self.metrics
            .cache_update_duration_seconds
            .record(cache_update_duration.as_secs_f64());

        // Buffer block in memory for batched persistence.
        {
            use alloy_evm::block::BlockExecutionResult;
            use reth_chain_state::ComputedTrieData;
            use reth_execution_types::BlockExecutionOutput;
            use reth_primitives_traits::RecoveredBlock;

            let recovered = Arc::new(RecoveredBlock::new_sealed(sealed.clone(), vec![]));
            let exec_output = BlockExecutionOutput {
                state: bundle,
                result: BlockExecutionResult {
                    receipts,
                    requests: Default::default(),
                    gas_used,
                    blob_gas_used: 0,
                },
            };
            self.engine_metrics
                .record_block_execution(&exec_output, execution_duration);
            self.engine_metrics
                .record_block_execution_gas_bucket(gas_used, execution_duration);
            let computed = ComputedTrieData {
                hashed_state: Arc::new(hashed_state.into_sorted()),
                trie_updates: Arc::new(trie_updates.into_sorted()),
                anchored_trie_input: None,
            };
            self.engine_metrics
                .block_validation
                .trie_updates_sorted_size
                .record(computed.trie_updates.total_len() as f64);
            let executed = ExecutedBlock::new(recovered, Arc::new(exec_output), computed);

            self.in_memory_state
                .update_chain(NewCanonicalChain::Commit {
                    new: vec![executed],
                });

            let sealed_header = SealedHeader::new(sealed.header().clone(), sealed.hash());
            self.in_memory_state.set_canonical_head(sealed_header);
        }
        let post_processing_duration = post_processing_start
            .elapsed()
            .saturating_sub(cache_update_duration);
        self.metrics
            .post_processing_duration_seconds
            .record(post_processing_duration.as_secs_f64());

        self.head_block_num.store(l2_block_number, Ordering::SeqCst);

        let num_txs = sealed.body().transactions.len();
        // Update block producer metrics.
        {
            self.metrics.head_block.set(l2_block_number as f64);
            self.metrics.blocks_produced_total.increment(1);
            self.metrics.gas_processed_total.increment(gas_used);
            self.metrics
                .transactions_processed_total
                .increment(num_txs as u64);
        }

        let since_flush = self.blocks_since_flush.fetch_add(1, Ordering::SeqCst) + 1;
        let should_flush = self.scheduler.lock().should_flush(since_flush);
        if should_flush && !self.pending_flush.load(Ordering::SeqCst) {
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

        let block_duration = block_start.elapsed().as_secs_f64();
        self.engine_metrics
            .block_validation
            .total_duration
            .record(block_duration);

        Ok(ProducedBlock {
            block_hash,
            send_root,
        })
    }

    /// Start an async (non-blocking) flush to the background persistence thread.
    fn start_async_flush(&self) {
        let mut blocks: Vec<ExecutedBlock<ArbPrimitives>> = Vec::new();
        if let Some(head_state) = self.in_memory_state.head_state() {
            for block_state in head_state.chain() {
                blocks.push(block_state.block().clone());
            }
        }
        blocks.reverse();

        let Some(last) = blocks.last() else {
            return;
        };
        let last_num_hash = alloy_eips::BlockNumHash::new(
            last.recovered_block().number(),
            last.recovered_block().hash(),
        );

        // Double-buffer: move current accumulator to flushing slot.
        let current = std::mem::take(&mut *self.accumulated_trie_input.lock());
        *self.flushing_trie_input.lock() = Some(current);

        self.blocks_since_flush.store(0, Ordering::SeqCst);
        self.pending_flush.store(true, Ordering::SeqCst);

        let count = blocks.len();
        crate::launcher::start_flush(crate::launcher::FlushRequest {
            blocks,
            last_num_hash,
        });

        debug!(
            target: "block_producer",
            count,
            last_block = last_num_hash.number,
            "Started async flush"
        );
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
            .map_err(|e| BlockProducerError::Parse(format!("init message: {e}")))?;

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
        msg_idx: u64,
        input: MessageWithMetadata,
    ) -> Result<ProducedBlock, BlockProducerError> {
        let _lock = self.produce_lock.lock().await;

        // Validate that this message is the next expected one.
        let head_num = self.head_block_number()?;
        let expected_block = head_num + 1;
        let actual_block = msg_idx;

        if expected_block != actual_block {
            return Err(BlockProducerError::Unexpected(format!(
                "Expected block {expected_block} but got msg_idx {msg_idx} (block {actual_block})"
            )));
        }

        // Parse L2 transactions from the message.
        let chain_id = self.chain_spec.chain().id();

        let message_parse_start = Instant::now();
        let parsed_txs = parse_l2_transactions(
            input.message.header.kind,
            input.message.header.poster,
            &input.message.l2_msg,
            input.message.header.request_id,
            input.message.header.l1_base_fee,
            chain_id,
        )
            .unwrap_or_else(|err| {
                warn!(target: "block_producer", error=%err, "Error parsing L2 message, treating as empty");
                vec![]
            });
        self.metrics
            .message_parse_duration_seconds
            .record(message_parse_start.elapsed().as_secs_f64());

        debug!(
            target: "block_producer",
            msg_idx,
            kind = input.message.header.kind,
            num_txs = parsed_txs.len(),
            "Parsed L1 message"
        );

        self.apply_backpressure().await;
        self.produce_block_with_execution(&input, parsed_txs)
    }

    async fn reset_to_block(&self, target_block_number: u64) -> Result<(), BlockProducerError> {
        let _lock = self.produce_lock.lock().await;
        let current = self.head_block_num.load(Ordering::SeqCst);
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
            .map_err(|e| BlockProducerError::StateAccess(e.to_string()))?
            .ok_or_else(|| {
                BlockProducerError::Unexpected(format!(
                    "reset target block {target_block_number} not found"
                ))
            })?;

        // Drain any in-flight flush before unwinding so disk state is consistent.
        if self.pending_flush.load(Ordering::SeqCst)
            && let Some(result) = crate::launcher::try_flush_result()
        {
            self.in_memory_state
                .remove_persisted_blocks(result.last_num_hash);
            *self.flushing_trie_input.lock() = None;
            self.pending_flush.store(false, Ordering::SeqCst);
        }

        // Walk blocks above target in the in-memory state and gather
        // them as "old" for a reorg. Without them, the canonical head
        // points at the truncated block but consumers still see the
        // stale blocks in memory.
        let mut old_blocks: Vec<ExecutedBlock<ArbPrimitives>> = Vec::new();
        for bn in (target_block_number + 1)..=current {
            if let Some(state) = self.in_memory_state.state_by_number(bn) {
                old_blocks.push(state.block());
            }
        }

        // Reorg with no new blocks => pure rollback.
        if !old_blocks.is_empty() {
            self.in_memory_state.update_chain(NewCanonicalChain::Reorg {
                new: Vec::new(),
                old: old_blocks,
            });
        }

        self.invalidate_execution_cache();
        self.invalidate_cached_prestate();

        // Anchor the canonical head at the rolled-back block so RPC
        // queries like eth_blockNumber return the correct value.
        self.in_memory_state.set_canonical_head(header.clone());

        // Reset the block producer's counter so the next digestMessage
        // extends from the new head.
        self.head_block_num
            .store(target_block_number, Ordering::SeqCst);

        // Also remove persisted blocks above target from disk. The worker
        // thread runs this serially with flushes to avoid races.
        if let Some(rx) = crate::launcher::start_unwind(target_block_number) {
            match rx.recv() {
                Ok(Ok(())) => {}
                Ok(Err(e)) => {
                    return Err(BlockProducerError::Storage(format!(
                        "unwind above {target_block_number}: {e}"
                    )));
                }
                Err(e) => {
                    return Err(BlockProducerError::Storage(format!(
                        "unwind channel closed: {e}"
                    )));
                }
            }
        }

        // Invalidate any trie-input carrying the now-removed blocks.
        *self.accumulated_trie_input.lock() = Arc::new(TrieInputSorted::default());

        info!(
            target: "block_producer",
            target = target_block_number,
            hash = %header.hash(),
            old_count = current - target_block_number,
            "reset head"
        );
        Ok(())
    }

    fn set_finality(
        &self,
        safe: Option<B256>,
        finalized: Option<B256>,
        validated: Option<B256>,
    ) -> Result<(), BlockProducerError> {
        let mut f = self.finality.lock();
        if safe.is_some() {
            f.safe = safe;
        }
        if finalized.is_some() {
            f.finalized = finalized;
        }
        if validated.is_some() {
            f.validated = validated;
        }
        drop(f);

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
        // `validated` is Arbitrum-specific — reth's canonical state
        // exposes only safe/finalized. Push to the external watcher
        // so `arb_getValidatedBlock` RPC returns the latest value.
        if let Some(h) = validated
            && let Some(w) = self.validated_watcher.lock().as_ref()
        {
            *w.write() = h;
        }
        Ok(())
    }

    fn attach_validated_watcher(&self, watcher: Arc<RwLock<B256>>) {
        *self.validated_watcher.lock() = Some(watcher);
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
    let read_slot = |addr: Address, slot: B256| {
        if let Some(account) = bundle_state.state.get(&addr) {
            let slot_u256 = U256::from_be_bytes(slot.0);
            if let Some(storage_slot) = account.storage.get(&slot_u256) {
                return Ok(Some(storage_slot.present_value));
            }
        }
        state_provider.storage(addr, slot)
    };

    derive_arb_header_info(&read_slot, coinbase)
        .map_err(|e| BlockProducerError::Storage(e.to_string()))
}

/// Execute any scheduled txs (auto-redeems). After a SubmitRetryable or manual Redeem precompile
/// call, the executor queues retry txs that must execute in the same block, immediately after the
/// triggering tx; retries scheduled by a retry join the back of the queue.
fn drain_scheduled_txs<'a>(
    executor: &mut ArbBlockExecutor<
        'a,
        ArbEvm<&mut State<StateProviderDatabase<&(dyn StateProvider + Send)>>, MultiGasInspector>,
        &'a Arc<ArbChainSpec>,
        &'a ArbReceiptBuilder,
    >,
    all_txs: &mut Vec<ArbTransactionSigned>,
    metrics: &EngineApiMetrics,
) {
    while let Some(encoded) = executor.next_scheduled_tx() {
        let Ok(retry_tx) = ArbTransactionSigned::decode_2718(&mut &encoded[..]) else {
            continue;
        };
        // Go skips RetryTx whose ticket was deleted earlier in the block, without charging gas.
        if let ArbTypedTransaction::Retry(inner) = retry_tx.inner()
            && !executor.retryable_exists(inner.ticket_id)
        {
            continue;
        }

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
        let (retry_outcome, retry_records) = arb_rpc::stylus_tracer::with_trace_buffer(|| {
            executor.execute_transaction_without_commit(recovered_retry)
        });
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

        let commit_result = executor.commit_transaction(retry_result);
        if let Err(err) = commit_result {
            warn!(
                target: "block_producer",
                error = %err,
                "Failed to commit auto-redeem tx"
            );
            continue;
        }

        metrics.record_transaction_execution(transaction_start.elapsed());
        all_txs.push(retry_signed);
        if !retry_records.is_empty() {
            arb_rpc::stylus_tracer::cache_trace(retry_hash, retry_records);
        }
    }
}

#[cfg(test)]
mod tests {
    use alloy_eips::eip2718::Encodable2718;
    use alloy_primitives::{Signature, map::B256Map};
    use arb_primitives::tx_types::ArbRetryTx;
    use arbos::{
        arbos_state::initialize::bootstrap, burn::SystemBurner,
        retryables::RETRYABLE_LIFETIME_SECONDS,
    };
    use reth_cli::chainspec::ChainSpecParser;
    use reth_evm::EvmEnv;
    use reth_storage_api::noop::NoopProvider;
    use revm::{Database, bytecode::Bytecode, database::EmptyDB};
    use serde_json::json;

    use super::*;
    use crate::chainspec::ArbChainSpecParser;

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

    #[test]
    fn drain_skips_retry_for_deleted_ticket_without_charging_budget() {
        const ARBOS_VERSION: u64 = 30;
        let chain_config = json!({
            "chainId": 412346,
            "arbitrum": {
                "EnableArbOS": true,
                "InitialArbOSVersion": ARBOS_VERSION,
                "InitialChainOwner": Address::ZERO
            }
        });
        let chain_spec = ArbChainSpecParser::parse(
            &json!({
                "chain-config": chain_config,
                "genesis": {
                    "serializedChainConfig": chain_config.to_string(),
                    "arbOSInit": { "initialL1BaseFee": 1 },
                    "alloc": {}
                }
            })
            .to_string(),
        )
        .expect("chain spec");
        let chain_id = chain_spec.chain().id();
        let evm_config = ArbEvmConfig::new(chain_spec);

        let provider = NoopProvider::default();
        let mut db = StateBuilder::new()
            .with_database(StateProviderDatabase::new(
                &provider as &(dyn StateProvider + Send),
            ))
            .with_bundle_update()
            .build();
        let ticket = B256::repeat_byte(0x01);
        let sender = Address::repeat_byte(0x0a);
        {
            let arb_state = bootstrap(
                &mut db,
                chain_id,
                Address::ZERO,
                Address::ZERO,
                U256::from(1),
                ARBOS_VERSION,
                SystemBurner::new(None, false),
            )
            .expect("bootstrap ArbOS");
            // SAFETY: see `Storage::state_mut()` invariant.
            let state = unsafe { arb_state.backing_storage.state_mut() };
            arb_state
                .retryable_state
                .create_retryable(
                    state,
                    ticket,
                    RETRYABLE_LIFETIME_SECONDS,
                    sender,
                    Some(sender),
                    U256::ZERO,
                    sender,
                    &[],
                )
                .expect("create retryable");
        }

        let mut env: EvmEnv = EvmEnv::default();
        env.cfg_env.chain_id = chain_id;
        let evm = evm_config
            .block_executor_factory()
            .evm_factory()
            .create_evm_with_inspector(&mut db, env, MultiGasInspector::default());
        let exec_ctx = alloy_evm::eth::EthBlockExecutionCtx {
            tx_count_hint: None,
            parent_hash: B256::ZERO,
            parent_beacon_block_root: None,
            ommers: &[],
            withdrawals: None,
            extra_data: vec![0u8; 32].into(),
        };
        let mut executor = evm_config
            .block_executor_factory()
            .create_arb_executor(evm, exec_ctx, chain_id);
        executor.apply_pre_execution_changes().expect("pre-exec");

        let retry = |nonce| {
            ArbTransactionSigned::new_unhashed(
                ArbTypedTransaction::Retry(ArbRetryTx {
                    chain_id: U256::from(chain_id),
                    nonce,
                    from: sender,
                    gas_fee_cap: U256::from(1_000_000_000u64),
                    gas: 100_000,
                    to: Some(sender),
                    value: U256::ZERO,
                    data: Bytes::new(),
                    ticket_id: ticket,
                    refund_to: sender,
                    max_refund: U256::ZERO,
                    submission_fee_refund: U256::ZERO,
                }),
                Signature::new(U256::ZERO, U256::ZERO, false),
            )
            .encoded_2718()
        };
        let metrics = EngineApiMetrics::default();
        let mut all_txs = Vec::new();

        // The first retry runs, deletes the ticket, and is charged.
        let initial_gas_left = executor.compute_budget().gas_left();
        executor.redeem_queue.push_back(retry(0));
        drain_scheduled_txs(&mut executor, &mut all_txs, &metrics);
        assert_eq!(all_txs.len(), 1);
        assert!(
            !executor.retryable_exists(ticket),
            "first retry must delete the ticket"
        );
        let gas_left = executor.compute_budget().gas_left();
        assert!(gas_left < initial_gas_left, "first retry must be charged");

        executor.redeem_queue.push_back(retry(1));
        drain_scheduled_txs(&mut executor, &mut all_txs, &metrics);
        assert_eq!(
            all_txs.len(),
            1,
            "retry for a deleted ticket must not be included"
        );
        assert_eq!(
            executor.compute_budget().gas_left(),
            gas_left,
            "skipped retry must not be charged"
        );
    }
}
