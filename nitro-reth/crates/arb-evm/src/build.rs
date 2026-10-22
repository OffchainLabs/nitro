// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
use std::{collections::VecDeque, mem, sync::Arc};

use alloy_consensus::{Transaction, TransactionEnvelope, TxReceipt};
use alloy_eips::eip2718::{Encodable2718, Typed2718};
use alloy_evm::{
    Database, Evm, EvmFactory, RecoveredTx,
    block::{
        BlockExecutionError, BlockExecutionResult, BlockExecutor, BlockExecutorFactory,
        CommitChanges, ExecutableTx, GasOutput, OnStateHook, StateDB,
    },
    eth::{
        EthBlockExecutionCtx, EthBlockExecutor, EthTxResult, receipt_builder::ReceiptBuilder,
        spec::EthExecutorSpec,
    },
    tx::{FromRecoveredTx, FromTxWithEncoded},
};
use alloy_primitives::{Address, B256, Bytes, Log, TxKind, U256, aliases::I512, keccak256};
use arb_chainspec::{
    arbos_version::{
        ARBOS_VERSION_40, ARBOS_VERSION_50, ARBOS_VERSION_60, ARBOS_VERSION_FIX_REDEEM_GAS,
        ARBOS_VERSION_STYLUS,
    },
    spec_id_by_arbos_version,
};
use arb_primitives::{TX_MIN_GAS, signed_tx::ArbTransactionExt, tx_types::ArbTxType};
use arbos::{
    arbos_state::ArbosState,
    balance_ledger::{BalanceLedger, to_i512},
    burn::SystemBurner,
    compute_budget::ComputeBudget,
    header::extract_l1_block_number_from_mix_hash,
    internal_tx::{self, InternalTxContext},
    l1_pricing, retryables,
    tx_processor::{
        EndTxFeeDistribution, EndTxRetryableParams, SubmitRetryableParams, compute_poster_gas,
        compute_submit_retryable_fees,
    },
    util::{self as arb_util, BalanceError, burn_balance, mint_balance, tx_type_has_poster_costs},
};
use reth_evm::TransactionEnvMut;
use revm::{
    context::{TxEnv, result::ExecutionResult},
    context_interface::cfg::gas::calculate_initial_tx_gas_for_tx,
    database::State,
    inspector::Inspector,
};
use revm_database::{TransitionAccount, states::CacheAccount};

use crate::{
    boxed_executor::ArbBoxedExecutor,
    context::ArbBlockExecutionCtx,
    evm::reset_stylus_pages,
    executor::DefaultArbOsHooks,
    hooks::{ArbOsHooks, EndTxContext},
    state_overlay::StateOverlay,
};

/// The executor's block-gas-limit rejection.
#[derive(thiserror::Error, Debug)]
#[error("block gas limit reached")]
pub struct BlockGasLimitReached;

/// True if the error is the executor's block-gas-limit rejection.
pub fn is_block_gas_limit_reached(err: &BlockExecutionError) -> bool {
    err.as_internal()
        .is_some_and(|internal| internal.is_other::<BlockGasLimitReached>())
}

/// Commits a transaction, returning the failure instead of deferring it.
///
/// [`BlockExecutor::commit_transaction`] is infallible, so [`ArbBlockExecutor`]
/// stores a failure and returns it from the next fallible call. Callers that
/// can act on a failed commit use this instead.
pub trait TryCommitTransaction: BlockExecutor {
    /// Commits `output`, returning any failure immediately.
    fn try_commit_transaction(
        &mut self,
        output: Self::Result,
    ) -> Result<GasOutput, BlockExecutionError>;
}

/// Extension trait for transaction environments that support gas price mutation.
///
/// Arbitrum needs to cap the gas price to the base fee when dropping tips,
/// which requires mutating fields not exposed by the standard `TransactionEnv` trait.
pub trait ArbTransactionEnv: TransactionEnvMut {
    /// Set the effective gas price (max_fee_per_gas for EIP-1559, gas_price for legacy).
    fn set_gas_price(&mut self, gas_price: u128);
    /// Set the max priority fee per gas (tip cap).
    fn set_gas_priority_fee(&mut self, fee: Option<u128>);
    /// Set the transaction value.
    fn set_value(&mut self, value: U256);
}

impl ArbTransactionEnv for TxEnv {
    fn set_gas_price(&mut self, gas_price: u128) {
        self.gas_price = gas_price;
    }
    fn set_gas_priority_fee(&mut self, fee: Option<u128>) {
        self.gas_priority_fee = fee;
    }
    fn set_value(&mut self, value: U256) {
        self.value = value;
    }
}

/// Arbitrum block executor factory.
///
/// Wraps an `EthBlockExecutor` with ArbOS-specific hooks for gas charging,
/// fee distribution, and L1 data pricing.
#[derive(Debug, Clone)]
pub struct ArbBlockExecutorFactory<R, Spec, EvmF> {
    receipt_builder: R,
    spec: Spec,
    evm_factory: EvmF,
    allow_debug_precompiles: bool,
}

impl<R, Spec, EvmF> ArbBlockExecutorFactory<R, Spec, EvmF> {
    pub fn new(receipt_builder: R, spec: Spec, evm_factory: EvmF) -> Self {
        Self {
            receipt_builder,
            spec,
            evm_factory,
            allow_debug_precompiles: false,
        }
    }

    pub fn with_allow_debug_precompiles(mut self, allow: bool) -> Self {
        self.allow_debug_precompiles = allow;
        self
    }

    pub fn allow_debug_precompiles(&self) -> bool {
        self.allow_debug_precompiles
    }

    pub fn arb_evm_factory(&self) -> &EvmF {
        &self.evm_factory
    }

    /// Create an executor with the concrete `ArbBlockExecutor` return type.
    ///
    /// Unlike the trait method which returns a boxed executor, this provides
    /// access to Arbitrum-specific methods like `next_scheduled_tx`.
    pub fn create_arb_executor<'a, DB, I>(
        &'a self,
        evm: EvmF::Evm<&'a mut State<DB>, I>,
        ctx: EthBlockExecutionCtx<'a>,
        chain_id: u64,
    ) -> ArbBlockExecutor<'a, EvmF::Evm<&'a mut State<DB>, I>, &'a Spec, &'a R>
    where
        DB: Database + 'a,
        R: ReceiptBuilder,
        Spec: EthExecutorSpec + Clone,
        I: Inspector<EvmF::Context<&'a mut State<DB>>> + 'a,
        EvmF: EvmFactory + crate::evm::ArbEvmFactoryStaged,
    {
        let extra_bytes = ctx.extra_data.as_ref();
        let (delayed_messages_read, l2_block_number) = decode_extra_fields(extra_bytes);
        let arb_ctx = ArbBlockExecutionCtx {
            parent_hash: ctx.parent_hash,
            parent_beacon_block_root: ctx.parent_beacon_block_root,
            extra_data: extra_bytes[..core::cmp::min(extra_bytes.len(), 32)].to_vec(),
            delayed_messages_read,
            l2_block_number,
            chain_id,
            ..Default::default()
        };
        ArbBlockExecutor {
            inner: EthBlockExecutor::new(evm, ctx, &self.spec, &self.receipt_builder),
            arb_hooks: None,
            arb_ctx,
            // Reuse the per-block ctx the factory staged for the EVM so the
            // EVM-side precompile handlers and the executor's per-tx writes go
            // through the same `Arc<ArbPrecompileCtx>`.
            precompile_ctx: self.evm_factory.staged_precompile_ctx().unwrap_or_default(),
            pending_tx: None,
            charged_before_execution: U256::ZERO,
            compute_budget: ComputeBudget::new(0),
            gas_used_for_l1: Vec::new(),
            balance_ledger: BalanceLedger::new(),
            redeem_queue: VecDeque::new(),
            zombie_accounts: rustc_hash::FxHashSet::default(),
            finalise_deleted: rustc_hash::FxHashSet::default(),
            touched_accounts: rustc_hash::FxHashSet::default(),
            state_overlay: StateOverlay::new(),
            commit_error: None,
        }
    }
}

impl<R, Spec, EvmF> BlockExecutorFactory for ArbBlockExecutorFactory<R, Spec, EvmF>
where
    R: ReceiptBuilder<
            Transaction: Transaction + Encodable2718 + ArbTransactionExt,
            Receipt: TxReceipt<Log = Log> + arb_primitives::SetArbReceiptFields,
        > + 'static,
    Spec: EthExecutorSpec + Clone + 'static,
    EvmF: EvmFactory<
            Tx: FromRecoveredTx<R::Transaction>
                    + FromTxWithEncoded<R::Transaction>
                    + ArbTransactionEnv,
        > + crate::evm::ArbEvmFactoryStaged,
    <R::Transaction as TransactionEnvelope>::TxType: Send + 'static,
    Self: 'static,
{
    type EvmFactory = EvmF;
    type ExecutionCtx<'a> = EthBlockExecutionCtx<'a>;
    type Transaction = R::Transaction;
    type Receipt = R::Receipt;
    type TxExecutionResult =
        EthTxResult<EvmF::HaltReason, <R::Transaction as TransactionEnvelope>::TxType>;
    type Executor<'a, DB: StateDB, I: Inspector<EvmF::Context<DB>>> =
        ArbBoxedExecutor<'a, EvmF::Evm<DB, I>, R::Transaction, R::Receipt, Self::TxExecutionResult>;

    fn evm_factory(&self) -> &Self::EvmFactory {
        &self.evm_factory
    }

    fn create_executor<'a, DB, I>(
        &'a self,
        _evm: EvmF::Evm<DB, I>,
        _ctx: Self::ExecutionCtx<'a>,
    ) -> Self::Executor<'a, DB, I>
    where
        DB: StateDB,
        I: Inspector<EvmF::Context<DB>>,
    {
        // `ArbBlockExecutor` needs `State`'s cache, which a generic `StateDB` lacks.
        unreachable!(
            "BlockExecutorFactory::create_executor must not be called directly on \
                 ArbBlockExecutorFactory; all execution goes through the \
                 ConfigureEvm::create_executor override on ArbEvmConfig"
        );
    }
}

// ---------------------------------------------------------------------------
// Per-transaction state carried between execute and commit
// ---------------------------------------------------------------------------

/// Captured per-transaction state for fee distribution in `commit_transaction`.
struct PendingArbTx {
    sender: Address,
    tx_gas_limit: u64,
    arb_tx_type: Option<ArbTxType>,
    poster_gas: u64,
    /// Gas reth's EVM charged for (0 for paths that bypass reth's EVM).
    evm_gas_used: u64,
    /// Gas used to compute the ArbOS 60 refund. Only Arbitrum Sepolia and
    /// Robinhood Chain testnet ran ArbOS 60, so this only matters when syncing them.
    arbos60_refund_gas: u64,
    gas_price_positive: bool,
    stylus_data_fee: U256,
    retry_context: Option<PendingRetryContext>,
    coinbase_tip_per_gas: u128,
    /// True when tx_env.gas_price was capped to base_fee. Determines whether
    /// commit_transaction must burn the tip (revm saw only base_fee) or
    /// transfer it from coinbase to network (revm minted to coinbase).
    capped_gas_price: bool,
    /// Effective per-gas price the sender pays on posterGas (full when
    /// CollectTips is true, else base fee). Used for posterGas rounding
    /// and the sender-side burn on gas reth didn't charge.
    actual_gas_price: U256,
}

/// Context for a retry tx that needs end-tx processing after EVM execution.
struct PendingRetryContext {
    ticket_id: alloy_primitives::B256,
    refund_to: Address,
    max_refund: U256,
    submission_fee_refund: U256,
    /// Call value transferred from escrow; returned to escrow on failure.
    call_value: U256,
}

/// Snapshots retry pre-processing mutations made before revm validation,
/// matching nitro-geth's per-transaction rollback boundary.
struct RetryStateCheckpoint {
    accounts: Vec<(Address, Option<CacheAccount>)>,
    transitions: Option<Vec<(Address, Option<TransitionAccount>)>>,
    touched: Vec<(Address, bool)>,
    zombies: Vec<(Address, bool)>,
}

impl RetryStateCheckpoint {
    fn capture<DB: Database>(
        state: &State<DB>,
        addresses: impl IntoIterator<Item = Address>,
        touched_accounts: &rustc_hash::FxHashSet<Address>,
        zombie_accounts: &rustc_hash::FxHashSet<Address>,
    ) -> Self {
        let mut addresses = addresses.into_iter().collect::<Vec<_>>();
        addresses.sort_unstable();
        addresses.dedup();

        let accounts = addresses
            .iter()
            .map(|address| (*address, state.cache.accounts.get(address).cloned()))
            .collect();
        let transitions = state.transition_state.as_ref().map(|transition_state| {
            addresses
                .iter()
                .map(|address| (*address, transition_state.transitions.get(address).cloned()))
                .collect()
        });
        let touched = addresses
            .iter()
            .map(|address| (*address, touched_accounts.contains(address)))
            .collect();
        let zombies = addresses
            .iter()
            .map(|address| (*address, zombie_accounts.contains(address)))
            .collect();

        Self {
            accounts,
            transitions,
            touched,
            zombies,
        }
    }

    fn restore<DB: Database>(
        self,
        state: &mut State<DB>,
        touched_accounts: &mut rustc_hash::FxHashSet<Address>,
        zombie_accounts: &mut rustc_hash::FxHashSet<Address>,
    ) {
        for (address, account) in self.accounts {
            if let Some(account) = account {
                state.cache.accounts.insert(address, account);
            } else {
                state.cache.accounts.remove(&address);
            }
        }

        match self.transitions {
            Some(transitions) => {
                let transition_state = state.transition_state.get_or_insert_default();
                for (address, transition) in transitions {
                    if let Some(transition) = transition {
                        transition_state.transitions.insert(address, transition);
                    } else {
                        transition_state.transitions.remove(&address);
                    }
                }
            }
            None => state.transition_state = None,
        }

        for (address, was_present) in self.touched {
            if was_present {
                touched_accounts.insert(address);
            } else {
                touched_accounts.remove(&address);
            }
        }
        for (address, was_present) in self.zombies {
            if was_present {
                zombie_accounts.insert(address);
            } else {
                zombie_accounts.remove(&address);
            }
        }
    }
}

/// Arbitrum block executor wrapping `EthBlockExecutor`.
///
/// Adds ArbOS-specific pre/post execution logic:
/// - Loads ArbOS state at block start (version, fee accounts)
/// - Adjusts gas accounting for L1 poster costs
/// - Distributes fees to network/infra/poster accounts after each tx
/// - Tracks block gas consumption for rate limiting
pub struct ArbBlockExecutor<'a, Evm, Spec, R: ReceiptBuilder> {
    /// Inner Ethereum block executor.
    pub inner: EthBlockExecutor<'a, Evm, Spec, R>,
    /// ArbOS hooks for per-transaction processing.
    pub arb_hooks: Option<DefaultArbOsHooks>,
    /// Arbitrum-specific block context.
    pub arb_ctx: ArbBlockExecutionCtx,
    /// Per-block precompile context handle (per-tx scratch writes).
    pub precompile_ctx: Arc<arb_context::ArbPrecompileCtx>,
    /// Per-tx state between execute and commit.
    pending_tx: Option<PendingArbTx>,
    /// Paid by the sender before execution for poster and held gas.
    charged_before_execution: U256,
    /// Per-block compute budget for block gas rate limiting.
    compute_budget: ComputeBudget,
    /// Per-receipt poster gas (L1 gas component), parallel to the receipts vector.
    /// Used to populate `gasUsedForL1` in RPC receipt responses.
    pub gas_used_for_l1: Vec<u64>,
    /// Ledger of expected balance changes (deposits, withdrawals, native token mints/burns,
    /// `selfdestruct(this)`); `finish` verifies the state's delta against it.
    balance_ledger: BalanceLedger,
    /// Block-scoped FIFO of scheduled retry txs pending execution, fed from the per-tx
    /// `scheduled_txs` staging on commit.
    pub redeem_queue: VecDeque<Vec<u8>>,
    /// Zombie accounts: empty accounts preserved from EIP-161 deletion because
    /// they were touched by a zero-value transfer on pre-Stylus ArbOS.
    zombie_accounts: rustc_hash::FxHashSet<Address>,
    /// Accounts removed by per-tx Finalise (EIP-161). Tracked so the producer
    /// can mark them for trie deletion if they existed pre-block.
    finalise_deleted: rustc_hash::FxHashSet<Address>,
    /// Accounts modified in the current tx (bypass ops + EVM state).
    /// Per-tx Finalise only processes these, matching Go's journal.dirties.
    touched_accounts: rustc_hash::FxHashSet<Address>,
    /// Per-transaction overlay of pre-mutation account snapshots. Reset at the
    /// start of each tx and drained into the state's transition set when the
    /// tx commits.
    state_overlay: StateOverlay,
    /// Failure from an infallible [`BlockExecutor::commit_transaction`], returned
    /// by the next fallible call.
    commit_error: Option<BlockExecutionError>,
}

impl<'a, Evm, Spec, R: ReceiptBuilder> ArbBlockExecutor<'a, Evm, Spec, R> {
    /// Set the ArbOS hooks for this block execution.
    pub fn with_hooks(mut self, hooks: DefaultArbOsHooks) -> Self {
        self.arb_hooks = Some(hooks);
        self
    }

    /// Set the Arbitrum execution context.
    pub fn with_arb_ctx(mut self, ctx: ArbBlockExecutionCtx) -> Self {
        self.arb_ctx = ctx;
        self
    }

    /// Returns the set of zombie account addresses.
    ///
    /// Zombie accounts are empty accounts that should be preserved in the
    /// state trie (not deleted by EIP-161) because they were re-created by
    /// a zero-value transfer on pre-Stylus ArbOS.
    pub fn zombie_accounts(&self) -> rustc_hash::FxHashSet<Address> {
        self.zombie_accounts.clone()
    }

    /// Returns accounts deleted by per-tx Finalise (EIP-161).
    /// These may need trie deletion if they existed pre-block.
    pub fn finalise_deleted(&self) -> &rustc_hash::FxHashSet<Address> {
        &self.finalise_deleted
    }

    /// Deduct TX_GAS from the block gas budget for a tx rejected before reaching
    /// `execute_transaction_without_commit` (e.g. sender recovery failure); failures
    /// inside the executor are charged automatically.
    pub fn deduct_failed_tx_gas(&mut self, is_user_tx: bool) {
        self.compute_budget.charge_failed_tx(is_user_tx);
    }

    /// Fails while a commit failure is stored; `finish` returns the original.
    fn check_commit_error(&self) -> Result<(), BlockExecutionError> {
        match &self.commit_error {
            None => Ok(()),
            Some(err) => Err(BlockExecutionError::msg(format!(
                "executor poisoned by an earlier commit failure: {err}"
            ))),
        }
    }
}

/// Read state parameters from ArbOS state into the execution context
/// and create/update the hooks. Pulled out of [`ArbBlockExecutor`] so it
/// can borrow only the fields it mutates, leaving the rest of `self`
/// (notably the executor's `inner.db_mut()`) free for concurrent reborrow.
fn load_state_params<D: Database>(
    arb_ctx: &mut ArbBlockExecutionCtx,
    precompile_ctx: &mut Arc<arb_context::ArbPrecompileCtx>,
    arb_hooks: &mut Option<DefaultArbOsHooks>,
    state: &mut revm::database::State<D>,
    arb_state: &ArbosState<D, impl arbos::burn::Burner>,
) {
    let arbos_version = arb_state.arbos_version();
    arb_ctx.arbos_version = arbos_version;

    // Reset per-tx scratch on the existing precompile ctx Arc rather than
    // allocating a new one. EVM-side precompile handler closures captured
    // this Arc at registration time; swapping the Arc here would orphan
    // their reads from the executor's per-tx writes (set_sender,
    // set_stylus_call_value, etc.). Block-level fields are populated when
    // the factory stages the per-block ctx (evm_env path).
    precompile_ctx.reset_tx();
    precompile_ctx.reset_caller_stack();
    precompile_ctx
        .block
        .cache_l1_block_number(arb_ctx.l2_block_number, arb_ctx.l1_block_number);

    if arbos_version >= ARBOS_VERSION_60 {
        let cap = arb_state
            .programs
            .params(state)
            .map(|p| p.block_cache_size as usize)
            .unwrap_or(0);
        precompile_ctx.block.reset_recent_wasms(cap);
    } else {
        precompile_ctx.block.reset_recent_wasms(0);
    }

    if let Ok(backlog) = arb_state.l2_pricing_state.gas_backlog(state) {
        precompile_ctx.block.set_current_gas_backlog(backlog);
    }

    if let Ok(addr) = arb_state.network_fee_account(state) {
        arb_ctx.network_fee_account = addr;
    }
    if let Ok(addr) = arb_state.infra_fee_account(state) {
        arb_ctx.infra_fee_account = addr;
    }
    if let Ok(level) = arb_state.brotli_compression_level(state) {
        arb_ctx.brotli_compression_level = level;
    }
    if let Ok(price) = arb_state.l1_pricing_state.price_per_unit(state) {
        arb_ctx.l1_price_per_unit = price;
    }
    if let Ok(min_fee) = arb_state.l2_pricing_state.min_base_fee_wei(state) {
        arb_ctx.min_base_fee = min_fee;
    }

    let per_block_gas_limit = arb_state
        .l2_pricing_state
        .per_block_gas_limit(state)
        .unwrap_or(0);
    let per_tx_gas_limit = arb_state
        .l2_pricing_state
        .per_tx_gas_limit(state)
        .unwrap_or(0);

    let calldata_pricing_increase_enabled = arbos_version >= ARBOS_VERSION_40
        && arb_state
            .features
            .is_increased_calldata_price_enabled(state)
            .unwrap_or(false);

    let collect_tips_enabled = arb_state.collect_tips(state).unwrap_or(false);

    let hooks = DefaultArbOsHooks::new(
        arb_ctx.coinbase,
        arbos_version,
        arb_ctx.network_fee_account,
        arb_ctx.infra_fee_account,
        arb_ctx.min_base_fee,
        per_block_gas_limit,
        per_tx_gas_limit,
        false,
        arb_ctx.l1_base_fee,
        calldata_pricing_increase_enabled,
        collect_tips_enabled,
    );
    *arb_hooks = Some(hooks);
}

/// Fill the `arbBlockHash` window `[current_l2-256, current_l2-1]`: parent from the
/// header, deeper committed ancestors from `lookup`, stopping at the first gap.
/// Entries already present (chunk-internal predecessors) are kept.
fn populate_l2_block_hash_window(
    block: &arb_context::BlockCtx,
    current_l2: u64,
    parent_hash: B256,
    mut lookup: impl FnMut(u64) -> Option<B256>,
) {
    let Some(parent) = current_l2.checked_sub(1) else {
        return;
    };
    block.cache_l2_block_hash(parent, parent_hash);
    for offset in 2..=256u64 {
        let Some(n) = current_l2.checked_sub(offset) else {
            break;
        };
        if block.cached_l2_block_hash(n).is_some() {
            continue;
        }
        match lookup(n) {
            Some(hash) => block.cache_l2_block_hash(n, hash),
            None => break,
        }
    }
}

impl<'db, DB, E, Spec, R> ArbBlockExecutor<'_, E, Spec, R>
where
    DB: Database + 'db,
    E: Evm<
            DB = &'db mut State<DB>,
            Tx: FromRecoveredTx<R::Transaction>
                    + FromTxWithEncoded<R::Transaction>
                    + ArbTransactionEnv,
        >,
    Spec: EthExecutorSpec,
    R: ReceiptBuilder<
            Transaction: Transaction + Encodable2718 + ArbTransactionExt,
            Receipt: TxReceipt<Log = Log>,
        >,
    R::Transaction: TransactionEnvelope<TxType: Send + 'static>,
{
    /// Pops the next scheduled retry tx (e.g. an auto-redeem) pending execution, in FIFO order.
    pub fn next_scheduled_tx(&mut self) -> Option<Vec<u8>> {
        while let Some(next) = self.redeem_queue.pop_front() {
            if let Some(ticket_id) = decode_retry_tx(&next).map(|retry| retry.ticket_id)
                && !self.retryable_exists(ticket_id)
            {
                // Go skips RetryTx whose ticket was deleted earlier in the block, without charging
                // gas.
                continue;
            }
            return Some(next);
        }
        None
    }

    /// Whether retryable exists and hasn't expired
    fn retryable_exists(&mut self, ticket_id: B256) -> bool {
        let current_time = {
            let block = self.inner.evm().block();
            revm::context::Block::timestamp(block).to::<u64>()
        };
        let db: &mut State<DB> = self.inner.evm_mut().db_mut();
        let Ok(arb_state) = ArbosState::open(db, SystemBurner::new(None, false)) else {
            return false;
        };
        // SAFETY: see `Storage::state_mut()` invariant.
        let state_ref = unsafe { arb_state.backing_storage.state_mut() };
        matches!(
            arb_state
                .retryable_state
                .open_retryable(state_ref, ticket_id, current_time),
            Ok(Some(_))
        )
    }

    /// Re-read the per-tx ArbOS state parameters from committed state into the
    /// cached context and hooks: the fee collectors, minimum base fee, brotli
    /// compression level, and calldata-pricing feature.
    #[cold]
    #[inline(never)]
    fn refresh_state_params(&mut self) {
        let arbos_version = self.arb_ctx.arbos_version;
        let mut calldata_pricing_increase_enabled = false;
        let mut collect_tips_enabled = self
            .arb_hooks
            .as_ref()
            .map(|h| h.collect_tips_enabled)
            .unwrap_or(false);
        let db: &mut State<DB> = self.inner.evm_mut().db_mut();
        if let Ok(arb_state) = ArbosState::open(db, SystemBurner::new(None, false)) {
            // SAFETY: see `Storage::state_mut()` invariant.
            let state_ref = unsafe { arb_state.backing_storage.state_mut() };
            if let Ok(net) = arb_state.network_fee_account(state_ref) {
                self.arb_ctx.network_fee_account = net;
            }
            if let Ok(infra) = arb_state.infra_fee_account(state_ref) {
                self.arb_ctx.infra_fee_account = infra;
            }
            if let Ok(min_fee) = arb_state.l2_pricing_state.min_base_fee_wei(state_ref) {
                self.arb_ctx.min_base_fee = min_fee;
            }
            if let Ok(level) = arb_state.brotli_compression_level(state_ref) {
                self.arb_ctx.brotli_compression_level = level;
            }
            calldata_pricing_increase_enabled = arbos_version >= ARBOS_VERSION_40
                && arb_state
                    .features
                    .is_increased_calldata_price_enabled(state_ref)
                    .unwrap_or(false);
            collect_tips_enabled = arb_state
                .collect_tips(state_ref)
                .unwrap_or(collect_tips_enabled);
        }
        if let Some(hooks) = self.arb_hooks.as_mut() {
            hooks.network_fee_account = self.arb_ctx.network_fee_account;
            hooks.infra_fee_account = self.arb_ctx.infra_fee_account;
            hooks.min_base_fee = self.arb_ctx.min_base_fee;
            hooks.calldata_pricing_increase_enabled = calldata_pricing_increase_enabled;
            hooks.collect_tips_enabled = collect_tips_enabled;
        }
    }

    /// Handle SubmitRetryableTx: no EVM execution, all state changes done directly.
    ///
    /// Returns a synthetic execution result (endTxNow=true).
    fn execute_submit_retryable(
        &mut self,
        ticket_id: alloy_primitives::B256,
        tx_type: <R::Transaction as TransactionEnvelope>::TxType,
        mut info: arb_primitives::SubmitRetryableInfo,
    ) -> Result<
        EthTxResult<E::HaltReason, <R::Transaction as TransactionEnvelope>::TxType>,
        BlockExecutionError,
    > {
        let sender = info.from;

        // Check if this submit retryable is in the on-chain filter.
        // If filtered, redirect fee_refund_addr and beneficiary to the
        // filtered funds recipient. The retryable is still created but
        // auto-redeem scheduling is skipped.
        let is_filtered = {
            let db: &mut State<DB> = self.inner.evm_mut().db_mut();
            let arb_state = ArbosState::open(db, SystemBurner::new(None, false))
                .map_err(BlockExecutionError::other)?;
            if arb_state.filtered_transactions.is_filtered_free(ticket_id) {
                // SAFETY: see `Storage::state_mut()` invariant. `arb_state` borrows
                // the state for `'a`; `state_mut()` re-materialises that borrow
                // for one accessor call.
                let state_ref = unsafe { arb_state.backing_storage.state_mut() };
                let recipient = arb_state
                    .filtered_funds_recipient_or_default(state_ref)
                    .map_err(BlockExecutionError::other)?;
                info.fee_refund_addr = recipient;
                info.beneficiary = recipient;
                true
            } else {
                false
            }
        };

        // Compute fees (read block info before mutably borrowing db).
        let block = self.inner.evm().block();
        let current_time = revm::context::Block::timestamp(block).to::<u64>();
        let effective_base_fee = self.arb_ctx.basefee;

        let overlay = &mut self.state_overlay;
        let db: &mut State<DB> = self.inner.evm_mut().db_mut();

        // Mint deposit value to sender.
        let _ = arb_util::mint_balance(&sender, info.deposit_value, |f, t, a| {
            apply_balance_op(db, overlay, f, t, a)
        });
        self.touched_accounts.insert(sender);

        // Track retryable deposit for balance delta verification.
        self.balance_ledger.expect_mint(info.deposit_value);

        // Get sender balance after minting.
        let _ = db.load_cache_account(sender);
        let balance_after_mint = db
            .cache
            .accounts
            .get(&sender)
            .and_then(|a| a.account.as_ref())
            .map(|a| a.info.balance)
            .unwrap_or(U256::ZERO);

        let params = SubmitRetryableParams {
            ticket_id,
            from: sender,
            fee_refund_addr: info.fee_refund_addr,
            deposit_value: info.deposit_value,
            retry_value: info.retry_value,
            gas_fee_cap: info.gas_fee_cap,
            gas: info.gas,
            max_submission_fee: info.max_submission_fee,
            retry_data_len: info.retry_data.len(),
            l1_base_fee: info.l1_base_fee,
            effective_base_fee,
            current_time,
            balance_after_mint,
            infra_fee_account: self.arb_ctx.infra_fee_account,
            min_base_fee: self.arb_ctx.min_base_fee,
            arbos_version: self.arb_ctx.arbos_version,
        };

        let fees = compute_submit_retryable_fees(&params);

        let user_gas = info.gas;

        // Fee validation errors end the transaction immediately with zero gas.
        // The deposit was already minted (separate ArbitrumDepositTx), and no
        // further transfers should occur.
        if let Some(ref err) = fees.error {
            tracing::warn!(
                target: "arb::executor",
                ticket_id = %ticket_id,
                error = %err,
                "submit retryable fee validation failed"
            );

            self.pending_tx = Some(PendingArbTx {
                sender,
                tx_gas_limit: user_gas,
                arb_tx_type: Some(ArbTxType::ArbitrumSubmitRetryableTx),
                poster_gas: 0,
                evm_gas_used: 0,

                arbos60_refund_gas: 0,
                gas_price_positive: self.arb_ctx.basefee > U256::ZERO,
                stylus_data_fee: U256::ZERO,
                retry_context: None,
                coinbase_tip_per_gas: 0,
                capped_gas_price: false,
                actual_gas_price: self.arb_ctx.basefee,
            });

            return Ok(EthTxResult {
                result: revm::context::result::ResultAndState {
                    result: ExecutionResult::Revert {
                        gas: synthetic_result_gas(0),
                        logs: Vec::new(),
                        output: alloy_primitives::Bytes::new(),
                    },
                    state: Default::default(),
                },
                blob_gas_used: 0,
                tx_type,
            });
        }

        let overlay = &mut self.state_overlay;
        let db: &mut State<DB> = self.inner.evm_mut().db_mut();

        // 3. Transfer submission fee to network fee account.
        if !fees.submission_fee.is_zero() {
            // Sender balance was just topped up by the deposit mint above and the
            // pre-submit checks ensure it covers all submit fees. A shortfall here
            // would indicate a fee-validation bug, so silently tolerate it.
            let _ = arb_util::transfer_balance(
                Some(&sender),
                Some(&self.arb_ctx.network_fee_account),
                fees.submission_fee,
                |f, t, a| apply_balance_op(db, overlay, f, t, a),
            );
            self.touched_accounts.insert(sender);
            self.touched_accounts
                .insert(self.arb_ctx.network_fee_account);
        }

        // 4. Refund excess submission fee.
        let _ = arb_util::transfer_balance(
            Some(&sender),
            Some(&info.fee_refund_addr),
            fees.submission_fee_refund,
            |f, t, a| apply_balance_op(db, overlay, f, t, a),
        );
        self.touched_accounts.insert(sender);
        self.touched_accounts.insert(info.fee_refund_addr);

        // 5. Move call value into escrow. If sender has insufficient funds (e.g. deposit didn't
        //    cover retry_value after fee deductions), refund the submission fee and end the
        //    transaction.
        let escrow_outcome = arb_util::transfer_balance(
            Some(&sender),
            Some(&fees.escrow),
            info.retry_value,
            |f, t, a| apply_balance_op(db, overlay, f, t, a),
        );
        if matches!(
            escrow_outcome,
            Err(BalanceError::InsufficientBalance { .. })
        ) {
            self.touched_accounts.insert(sender);
            self.touched_accounts.insert(fees.escrow);
            // Refund submission fee from network account back to sender.
            let _ = arb_util::transfer_balance(
                Some(&self.arb_ctx.network_fee_account),
                Some(&sender),
                fees.submission_fee,
                |f, t, a| apply_balance_op(db, overlay, f, t, a),
            );
            self.touched_accounts
                .insert(self.arb_ctx.network_fee_account);
            // Refund withheld portion of submission fee to fee refund address.
            let _ = arb_util::transfer_balance(
                Some(&sender),
                Some(&info.fee_refund_addr),
                fees.withheld_submission_fee,
                |f, t, a| apply_balance_op(db, overlay, f, t, a),
            );
            self.touched_accounts.insert(info.fee_refund_addr);

            self.pending_tx = Some(PendingArbTx {
                sender,
                tx_gas_limit: user_gas,
                arb_tx_type: Some(ArbTxType::ArbitrumSubmitRetryableTx),
                poster_gas: 0,
                evm_gas_used: 0,

                arbos60_refund_gas: 0,
                gas_price_positive: self.arb_ctx.basefee > U256::ZERO,
                stylus_data_fee: U256::ZERO,
                retry_context: None,
                coinbase_tip_per_gas: 0,
                capped_gas_price: false,
                actual_gas_price: self.arb_ctx.basefee,
            });

            return Ok(EthTxResult {
                result: revm::context::result::ResultAndState {
                    result: ExecutionResult::Revert {
                        gas: synthetic_result_gas(0),
                        logs: Vec::new(),
                        output: alloy_primitives::Bytes::new(),
                    },
                    state: Default::default(),
                },
                blob_gas_used: 0,
                tx_type,
            });
        }
        self.touched_accounts.insert(sender);
        self.touched_accounts.insert(fees.escrow);

        // The escrow is touched even at zero call value so the per-tx Finalise
        // destructs it; a same-block zero-value redeem then resurrects it as a
        // present-empty account, reproducing the leaf the state trie keeps.
        if info.retry_value.is_zero() {
            materialise_empty(db, overlay, fees.escrow, &mut self.touched_accounts);
        }

        // 6. Create retryable ticket.
        let arb_state = ArbosState::open(db, SystemBurner::new(None, false))
            .map_err(BlockExecutionError::other)?;
        // SAFETY: see `Storage::state_mut()` invariant.
        let state_ref = unsafe { arb_state.backing_storage.state_mut() };
        let _ = arb_state.retryable_state.create_retryable(
            state_ref,
            ticket_id,
            fees.timeout,
            sender,
            info.retry_to,
            info.retry_value,
            info.beneficiary,
            &info.retry_data,
        );

        // Emit TicketCreated event (always, after retryable creation).
        let mut receipt_logs: Vec<Log> = Vec::new();
        receipt_logs.push(Log {
            address: arb_precompiles::ARBRETRYABLETX_ADDRESS,
            data: alloy_primitives::LogData::new_unchecked(
                vec![arb_precompiles::ticket_created_topic(), ticket_id],
                alloy_primitives::Bytes::new(),
            ),
        });

        let overlay = &mut self.state_overlay;
        let db: &mut State<DB> = self.inner.evm_mut().db_mut();

        // 7. Handle gas fees if user can pay.
        if fees.can_pay_for_gas {
            // Pay infra fee (skip when infra_fee_account is zero, matching Go).
            if self.arb_ctx.infra_fee_account != Address::ZERO {
                let _ = arb_util::transfer_balance(
                    Some(&sender),
                    Some(&self.arb_ctx.infra_fee_account),
                    fees.infra_cost,
                    |f, t, a| apply_balance_op(db, overlay, f, t, a),
                );
                self.touched_accounts.insert(sender);
                self.touched_accounts.insert(self.arb_ctx.infra_fee_account);
            }
            // Pay network fee.
            if !fees.network_cost.is_zero() {
                let _ = arb_util::transfer_balance(
                    Some(&sender),
                    Some(&self.arb_ctx.network_fee_account),
                    fees.network_cost,
                    |f, t, a| apply_balance_op(db, overlay, f, t, a),
                );
                self.touched_accounts.insert(sender);
                self.touched_accounts
                    .insert(self.arb_ctx.network_fee_account);
            }
            // Gas price refund.
            let _ = arb_util::transfer_balance(
                Some(&sender),
                Some(&info.fee_refund_addr),
                fees.gas_price_refund,
                |f, t, a| apply_balance_op(db, overlay, f, t, a),
            );
            self.touched_accounts.insert(sender);
            self.touched_accounts.insert(info.fee_refund_addr);

            // Filtered retryables do not get an auto-redeem scheduled.
            if !is_filtered {
                // Schedule auto-redeem: reconstruct the retry tx from stored
                // fields and bump num_tries.
                let arb_state = ArbosState::open(db, SystemBurner::new(None, false))
                    .map_err(BlockExecutionError::other)?;
                // SAFETY: see `Storage::state_mut()` invariant.
                let state_ref = unsafe { arb_state.backing_storage.state_mut() };
                match arb_state
                    .retryable_state
                    .open_retryable(state_ref, ticket_id, 0)
                {
                    Ok(Some(retryable)) => {
                        let _ = retryable.increment_num_tries(state_ref);

                        match retryable.make_tx(
                            state_ref,
                            U256::from(self.arb_ctx.chain_id),
                            0, // nonce = 0 for first auto-redeem
                            effective_base_fee,
                            user_gas,
                            ticket_id,
                            info.fee_refund_addr,
                            fees.available_refund,
                            fees.submission_fee,
                        ) {
                            Ok(retry_tx) => {
                                // Compute retry tx hash for the event.
                                let retry_tx_hash = {
                                    let mut enc = Vec::new();
                                    enc.push(ArbTxType::ArbitrumRetryTx.as_u8());
                                    alloy_rlp::Encodable::encode(&retry_tx, &mut enc);
                                    keccak256(&enc)
                                };

                                // Emit RedeemScheduled event.
                                let mut event_data = Vec::with_capacity(128);
                                event_data.extend_from_slice(
                                    &B256::left_padding_from(&user_gas.to_be_bytes()).0,
                                );
                                event_data.extend_from_slice(
                                    &B256::left_padding_from(info.fee_refund_addr.as_slice()).0,
                                );
                                event_data
                                    .extend_from_slice(&fees.available_refund.to_be_bytes::<32>());
                                event_data
                                    .extend_from_slice(&fees.submission_fee.to_be_bytes::<32>());

                                receipt_logs.push(Log {
                                    address: arb_precompiles::ARBRETRYABLETX_ADDRESS,
                                    data: alloy_primitives::LogData::new_unchecked(
                                        vec![
                                            arb_precompiles::redeem_scheduled_topic(),
                                            ticket_id,
                                            retry_tx_hash,
                                            B256::left_padding_from(&0u64.to_be_bytes()),
                                        ],
                                        event_data.into(),
                                    ),
                                });

                                if let Some(hooks) = self.arb_hooks.as_mut() {
                                    let mut encoded = Vec::new();
                                    encoded.push(ArbTxType::ArbitrumRetryTx.as_u8());
                                    alloy_rlp::Encodable::encode(&retry_tx, &mut encoded);
                                    hooks.tx_proc.scheduled_txs.push(encoded);
                                } else {
                                    tracing::warn!(
                                        target: "arb::executor",
                                        "Cannot schedule auto-redeem: arb_hooks is None"
                                    );
                                }
                            }
                            Err(_) => {
                                tracing::warn!(
                                    target: "arb::executor",
                                    "Auto-redeem make_tx failed"
                                );
                            }
                        }
                    }
                    Ok(None) => {
                        tracing::warn!(
                            target: "arb::executor",
                            %ticket_id,
                            "open_retryable returned None after create"
                        );
                    }
                    Err(_) => {
                        tracing::warn!(
                            target: "arb::executor",
                            "open_retryable failed"
                        );
                    }
                }
            }
        } else if !fees.gas_cost_refund.is_zero() {
            // Can't pay for gas: refund gas cost from deposit.
            let _ = arb_util::transfer_balance(
                Some(&sender),
                Some(&info.fee_refund_addr),
                fees.gas_cost_refund,
                |f, t, a| apply_balance_op(db, overlay, f, t, a),
            );
            self.touched_accounts.insert(sender);
            self.touched_accounts.insert(info.fee_refund_addr);
        }

        // Store pending state for commit_transaction.
        // evm_gas_used must equal gas_used when can_pay_for_gas because the gas
        // fees were already transferred inside execute_submit_retryable. Setting
        // evm_gas_used = gas_used prevents the sender_extra_gas burn in
        // commit_transaction from double-charging the sender.
        let gas_used = if fees.can_pay_for_gas { user_gas } else { 0 };
        self.pending_tx = Some(PendingArbTx {
            sender,
            tx_gas_limit: user_gas,
            arb_tx_type: Some(ArbTxType::ArbitrumSubmitRetryableTx),
            poster_gas: 0,
            evm_gas_used: gas_used,
            arbos60_refund_gas: 0,
            gas_price_positive: self.arb_ctx.basefee > U256::ZERO,
            stylus_data_fee: U256::ZERO,
            retry_context: None,
            coinbase_tip_per_gas: 0,
            capped_gas_price: false,
            actual_gas_price: self.arb_ctx.basefee,
        });

        // Construct synthetic execution result. Filtered retryables always
        // return a failure receipt (filteredErr). Non-filtered txs
        // succeed even when can't pay for gas (retryable was created).
        let ticket_bytes = alloy_primitives::Bytes::copy_from_slice(ticket_id.as_slice());

        if is_filtered {
            Ok(EthTxResult {
                result: revm::context::result::ResultAndState {
                    result: ExecutionResult::Revert {
                        gas: synthetic_result_gas(gas_used),
                        logs: Vec::new(),
                        output: ticket_bytes,
                    },
                    state: Default::default(),
                },
                blob_gas_used: 0,
                tx_type,
            })
        } else {
            Ok(EthTxResult {
                result: revm::context::result::ResultAndState {
                    result: ExecutionResult::Success {
                        reason: revm::context::result::SuccessReason::Return,
                        gas: synthetic_result_gas(gas_used),
                        output: revm::context::result::Output::Call(ticket_bytes),
                        logs: receipt_logs,
                    },
                    state: Default::default(),
                },
                blob_gas_used: 0,
                tx_type,
            })
        }
    }
}

impl<'db, DB, E, Spec, R> ArbBlockExecutor<'_, E, Spec, R>
where
    DB: Database + 'db,
    E: Evm<
            DB = &'db mut State<DB>,
            Tx: FromRecoveredTx<R::Transaction>
                    + FromTxWithEncoded<R::Transaction>
                    + ArbTransactionEnv,
        >,
    Spec: EthExecutorSpec,
    R: ReceiptBuilder<
            Transaction: Transaction + Encodable2718 + ArbTransactionExt,
            Receipt: TxReceipt<Log = Log> + arb_primitives::SetArbReceiptFields,
        >,
    R::Transaction: TransactionEnvelope<TxType: Send + 'static>,
{
    /// Executes `tx` without committing it. Called only by
    /// [`BlockExecutor::execute_transaction_without_commit`], which charges the block budget on
    /// failure.
    fn execute_transaction_impl(
        &mut self,
        tx: impl ExecutableTx<Self>,
    ) -> Result<
        EthTxResult<E::HaltReason, <R::Transaction as TransactionEnvelope>::TxType>,
        BlockExecutionError,
    > {
        // Decompose the transaction to extract sender, type, and gas limit.
        let (tx_env, recovered) = tx.into_parts();
        let sender = *recovered.signer();
        let tx_type_raw = recovered.tx().ty();
        let tx_gas_limit = recovered.tx().gas_limit();
        let tx_value = recovered.tx().value();
        let envelope_tx_type = recovered.tx().tx_type();
        // EIP-7623 calldata floor, charged only when the increase is enabled
        // (the flag already encodes the version gate).
        let calldata_floor_gas = if self
            .arb_hooks
            .as_ref()
            .map(|h| h.is_calldata_pricing_increase_enabled())
            .unwrap_or(false)
        {
            tx_floor_data_gas(recovered.tx())
        } else {
            0
        };

        // Classify the transaction type.
        let arb_tx_type = ArbTxType::from_u8(tx_type_raw).ok();
        let is_arb_internal = arb_tx_type == Some(ArbTxType::ArbitrumInternalTx);
        let is_arb_deposit = arb_tx_type == Some(ArbTxType::ArbitrumDepositTx);
        let is_submit_retryable = arb_tx_type == Some(ArbTxType::ArbitrumSubmitRetryableTx);
        let is_retry_tx = arb_tx_type == Some(ArbTxType::ArbitrumRetryTx);
        let is_contract_tx = arb_tx_type == Some(ArbTxType::ArbitrumContractTx);
        let has_poster_costs = tx_type_has_poster_costs(tx_type_raw);

        // Block gas rate limit: reject user txs when block gas budget is exhausted.
        let is_user_tx = is_user_tx_type(arb_tx_type);
        if is_user_tx && self.compute_budget.exhausted_for_user_tx() {
            return Err(BlockExecutionError::other(BlockGasLimitReached));
        }

        // Reset per-tx processor state.
        self.charged_before_execution = U256::ZERO;
        reset_stylus_pages(&self.precompile_ctx);
        self.precompile_ctx.reset_tx();
        self.precompile_ctx.reset_caller_stack();
        self.state_overlay.reset_tx();
        if let Some(hooks) = self.arb_hooks.as_mut() {
            hooks.tx_proc.poster_fee = U256::ZERO;
            hooks.tx_proc.poster_gas = 0;
            hooks.tx_proc.compute_hold_gas = 0;
            hooks.tx_proc.current_retryable = None;
            hooks.tx_proc.current_refund_to = None;
            hooks.tx_proc.scheduled_txs.clear();
        }

        // Effective gas price the sender pays on posterGas — full when
        // CollectTips is on, else base fee. `Transaction::gas_price` returns
        // max_fee for EIP-1559, so compute effective manually to keep
        // `max_fee > basefee, priority = 0` priced at basefee.
        let actual_gas_price: U256 = {
            let base_fee = self.arb_ctx.basefee;
            let base_fee_u128: u128 = base_fee.try_into().unwrap_or(u128::MAX);
            let max_fee: u128 = revm::context_interface::Transaction::gas_price(&tx_env);
            let effective: u128 =
                match revm::context_interface::Transaction::max_priority_fee_per_gas(&tx_env) {
                    Some(max_priority) => {
                        std::cmp::min(max_fee, base_fee_u128.saturating_add(max_priority))
                    }
                    None => max_fee,
                };
            let drop = self
                .arb_hooks
                .as_ref()
                .map(|h| h.drop_tip())
                .unwrap_or(false);
            if drop || effective == 0 {
                base_fee
            } else {
                U256::from(effective)
            }
        };

        // --- Pre-execution: apply special tx type state changes ---

        // Internal txs: verify sender, apply state update, end immediately.
        if is_arb_internal {
            use arbos::tx_processor::ARBOS_ADDRESS;

            if sender != ARBOS_ADDRESS {
                return Err(BlockExecutionError::msg(
                    "internal tx not from ArbOS address",
                ));
            }

            let tx_data = recovered.tx().input().to_vec();
            let tx_type = recovered.tx().tx_type();
            let mut tx_err = None;

            if let Some(selector) = tx_data.first_chunk::<4>() {
                let is_start_block = *selector == internal_tx::INTERNAL_TX_START_BLOCK_METHOD_ID;

                if is_start_block
                    && let Ok(start_data) = internal_tx::decode_start_block_data(&tx_data)
                {
                    self.arb_ctx.l1_base_fee = start_data.l1_base_fee;
                    self.arb_ctx.time_passed = start_data.time_passed;
                }

                let (block_number, current_time) = {
                    let block = self.inner.evm().block();
                    (
                        revm::context::Block::number(block).to::<u64>(),
                        revm::context::Block::timestamp(block).to::<u64>(),
                    )
                };
                let db: &mut State<DB> = self.inner.evm_mut().db_mut();
                let mut arb_state = ArbosState::open(db, SystemBurner::new(None, false))
                    .map_err(BlockExecutionError::other)?;
                // SAFETY: see `Storage::state_mut()` invariant. A second handle
                // (`closure_storage`) is taken so the closures below can
                // re-materialise the state borrow on demand alongside the
                // outer `apply_internal_tx_update` call. The Storage type's
                // single-threaded sequential invariant is upheld because all
                // accessors run on the same thread without interleaving.
                let closure_storage = arb_state.backing_storage.clone();
                let ctx = InternalTxContext {
                    block_number,
                    current_time,
                    prev_hash: self.arb_ctx.parent_hash,
                };

                // EIP-2935: Store parent block hash for ArbOS >= 40.
                if is_start_block && arb_state.arbos_version() >= ARBOS_VERSION_40 {
                    // SAFETY: see `Storage::state_mut()` invariant.
                    process_parent_block_hash(
                        unsafe { closure_storage.state_mut() },
                        self.arb_ctx.l2_block_number,
                        ctx.prev_hash,
                    );
                }

                let touched_ptr = &mut self.touched_accounts as *mut rustc_hash::FxHashSet<Address>;
                let zombie_ptr = &mut self.zombie_accounts as *mut rustc_hash::FxHashSet<Address>;
                let finalise_ptr = &self.finalise_deleted as *const rustc_hash::FxHashSet<Address>;
                let overlay_ptr = &mut self.state_overlay as *mut StateOverlay;
                let arbos_ver = self.arb_ctx.arbos_version;
                let transfer_storage = closure_storage.clone();
                let balance_storage = closure_storage.clone();
                let mut do_transfer = move |from: Address,
                                            to: Address,
                                            amount: U256|
                      -> Result<(), BalanceError> {
                    // SAFETY: see `Storage::state_mut()` invariant.
                    unsafe {
                        let state = transfer_storage.state_mut();
                        if amount.is_zero() && arbos_ver < ARBOS_VERSION_STYLUS {
                            create_zombie_if_deleted(
                                state,
                                &mut *overlay_ptr,
                                from,
                                &*finalise_ptr,
                                &mut *zombie_ptr,
                                &mut *touched_ptr,
                            );
                        }
                        apply_balance_op(state, &mut *overlay_ptr, Some(&from), Some(&to), amount)?;
                        if !amount.is_zero() {
                            (*zombie_ptr).remove(&from);
                        }
                        (*zombie_ptr).remove(&to);
                        (*touched_ptr).insert(from);
                        (*touched_ptr).insert(to);
                    }
                    Ok(())
                };
                let mut do_balance = move |addr: Address| -> U256 {
                    // SAFETY: see `Storage::state_mut()` invariant.
                    unsafe { get_balance(balance_storage.state_mut(), addr) }
                };
                // SAFETY: see `Storage::state_mut()` invariant. The state
                // handed to `apply_internal_tx_update` and the one materialised
                // inside `do_transfer`/`do_balance` alias at the type level but
                // do not overlap at runtime — `apply_internal_tx_update` runs
                // sequentially on a single thread.
                if let Err(e) = internal_tx::apply_internal_tx_update(
                    unsafe { closure_storage.state_mut() },
                    &tx_data,
                    &mut arb_state,
                    &ctx,
                    &mut do_transfer,
                    &mut do_balance,
                ) {
                    tracing::warn!(
                        target: "arb::executor",
                        error = %e,
                        "internal tx processing failed"
                    );
                    tx_err = Some(e);
                }

                if is_start_block {
                    // SAFETY: see `Storage::state_mut()` invariant.
                    let state_ref = unsafe { arb_state.backing_storage.state_mut() };
                    if let Ok(l1_block_number) = arb_state.blockhashes.l1_block_number(state_ref) {
                        self.arb_ctx.l1_block_number = l1_block_number;
                    }

                    load_state_params(
                        &mut self.arb_ctx,
                        &mut self.precompile_ctx,
                        &mut self.arb_hooks,
                        state_ref,
                        &arb_state,
                    );

                    if let Ok(l1_block_number) = arb_state.blockhashes.l1_block_number(state_ref) {
                        let lower = l1_block_number.saturating_sub(256);
                        for n in lower..l1_block_number {
                            if let Ok(Some(hash)) = arb_state.blockhashes.block_hash(state_ref, n) {
                                state_ref.block_hashes.insert(n, hash);
                            }
                        }
                    }
                }
            }

            // Internal txs end immediately — no EVM execution.
            self.pending_tx = Some(PendingArbTx {
                sender,
                tx_gas_limit: 0,
                arb_tx_type: Some(ArbTxType::ArbitrumInternalTx),
                poster_gas: 0,
                evm_gas_used: 0,

                arbos60_refund_gas: 0,
                gas_price_positive: self.arb_ctx.basefee > U256::ZERO,
                stylus_data_fee: U256::ZERO,
                retry_context: None,
                coinbase_tip_per_gas: 0,
                capped_gas_price: false,
                actual_gas_price: self.arb_ctx.basefee,
            });

            // Internal tx errors are fatal — abort block production.
            if let Some(err) = tx_err {
                return Err(BlockExecutionError::other(err));
            }

            return Ok(EthTxResult {
                result: revm::context::result::ResultAndState {
                    result: ExecutionResult::Success {
                        reason: revm::context::result::SuccessReason::Return,
                        gas: synthetic_result_gas(0),
                        output: revm::context::result::Output::Call(alloy_primitives::Bytes::new()),
                        logs: Vec::new(),
                    },
                    state: Default::default(),
                },
                blob_gas_used: 0,
                tx_type,
            });
        }

        // Deposit txs: mint to sender, transfer to recipient, end immediately.
        // No EVM execution — the value transfer is the entire transaction.
        if is_arb_deposit {
            let value = recovered.tx().value();
            let mut to = match recovered.tx().kind() {
                TxKind::Call(addr) => addr,
                TxKind::Create => {
                    return Err(BlockExecutionError::msg("deposit tx has no To address"));
                }
            };
            let tx_type = recovered.tx().tx_type();
            let tx_hash = recovered.tx().trie_hash();

            // Check if this deposit is in the on-chain filter.
            // Deposits return endTxNow=true so RevertedTxHook is never reached;
            // we must check here instead.
            let mut is_filtered = false;
            {
                let db: &mut State<DB> = self.inner.evm_mut().db_mut();
                let arb_state = ArbosState::open(db, SystemBurner::new(None, false))
                    .map_err(BlockExecutionError::other)?;
                if arb_state.filtered_transactions.is_filtered_free(tx_hash) {
                    // SAFETY: see `Storage::state_mut()` invariant.
                    let state_ref = unsafe { arb_state.backing_storage.state_mut() };
                    to = arb_state
                        .filtered_funds_recipient_or_default(state_ref)
                        .map_err(BlockExecutionError::other)?;
                    is_filtered = true;
                }
            }

            let overlay = &mut self.state_overlay;
            let db: &mut State<DB> = self.inner.evm_mut().db_mut();
            let _ = arb_util::mint_balance(&sender, value, |f, t, a| {
                apply_balance_op(db, overlay, f, t, a)
            });
            let _ = arb_util::transfer_balance(Some(&sender), Some(&to), value, |f, t, a| {
                apply_balance_op(db, overlay, f, t, a)
            });
            self.touched_accounts.insert(sender);
            self.touched_accounts.insert(to);

            // Track deposit for balance delta verification.
            self.balance_ledger.expect_mint(value);

            self.pending_tx = Some(PendingArbTx {
                sender,
                tx_gas_limit: 0,
                arb_tx_type: Some(ArbTxType::ArbitrumDepositTx),
                poster_gas: 0,
                evm_gas_used: 0,

                arbos60_refund_gas: 0,
                gas_price_positive: self.arb_ctx.basefee > U256::ZERO,
                stylus_data_fee: U256::ZERO,
                retry_context: None,
                coinbase_tip_per_gas: 0,
                capped_gas_price: false,
                actual_gas_price: self.arb_ctx.basefee,
            });

            // Filtered deposits produce a failed receipt (status=0) via
            // ErrFilteredTx. The state changes (mint + redirected transfer)
            // are still committed.
            let result = if is_filtered {
                ExecutionResult::Revert {
                    gas: synthetic_result_gas(0),
                    logs: Vec::new(),
                    output: alloy_primitives::Bytes::from("filtered transaction"),
                }
            } else {
                ExecutionResult::Success {
                    reason: revm::context::result::SuccessReason::Return,
                    gas: synthetic_result_gas(0),
                    output: revm::context::result::Output::Call(alloy_primitives::Bytes::new()),
                    logs: Vec::new(),
                }
            };

            return Ok(EthTxResult {
                result: revm::context::result::ResultAndState {
                    result,
                    state: Default::default(),
                },
                blob_gas_used: 0,
                tx_type,
            });
        }

        // --- SubmitRetryable: skip EVM, handle fees/escrow/ticket creation ---
        if is_submit_retryable && let Some(info) = recovered.tx().submit_retryable_info() {
            let ticket_id = recovered.tx().trie_hash();
            let tx_type = recovered.tx().tx_type();
            return self.execute_submit_retryable(ticket_id, tx_type, info);
        }

        // --- RetryTx pre-processing: escrow transfer and prepaid gas ---
        let mut retry_state_checkpoint = None;
        let mut retry_context = None;
        if is_retry_tx && let Some(info) = recovered.tx().retry_tx_info() {
            let current_time = {
                let block = self.inner.evm().block();
                revm::context::Block::timestamp(block).to::<u64>()
            };
            let overlay = &mut self.state_overlay;
            let db: &mut State<DB> = self.inner.evm_mut().db_mut();
            let escrow = retryables::retryable_escrow_address(info.ticket_id);
            retry_state_checkpoint = Some(RetryStateCheckpoint::capture(
                db,
                [sender, escrow],
                &self.touched_accounts,
                &self.zombie_accounts,
            ));

            // Open the retryable ticket. Scoped so `arb_state`'s borrow of
            // `db` is released before the balance-op closures below reborrow it.
            let retryable = {
                let arb_state = ArbosState::open(db, SystemBurner::new(None, false))
                    .map_err(BlockExecutionError::other)?;
                // SAFETY: see `Storage::state_mut()` invariant.
                let state_ref = unsafe { arb_state.backing_storage.state_mut() };
                arb_state
                    .retryable_state
                    .open_retryable(state_ref, info.ticket_id, current_time)
                    .map(|opt| opt.map(|_| ()))
            };

            match retryable {
                Ok(Some(_)) => {
                    // Transfer call value from escrow to sender.
                    let value = recovered.tx().value();

                    // Go's TransferBalance calls CreateZombieIfDeleted(from)
                    // when amount == 0 on pre-Stylus ArbOS.
                    if value.is_zero() && self.arb_ctx.arbos_version < ARBOS_VERSION_STYLUS {
                        create_zombie_if_deleted(
                            db,
                            overlay,
                            escrow,
                            &self.finalise_deleted,
                            &mut self.zombie_accounts,
                            &mut self.touched_accounts,
                        );
                    }

                    let escrow_outcome = arb_util::transfer_balance(
                        Some(&escrow),
                        Some(&sender),
                        value,
                        |f, t, a| apply_balance_op(db, overlay, f, t, a),
                    );
                    if matches!(
                        escrow_outcome,
                        Err(BalanceError::InsufficientBalance { .. })
                    ) {
                        // Escrow has insufficient funds — abort the retry tx.
                        let tx_type = recovered.tx().tx_type();
                        self.pending_tx = Some(PendingArbTx {
                            sender,
                            tx_gas_limit: 0,
                            arb_tx_type: Some(ArbTxType::ArbitrumRetryTx),
                            poster_gas: 0,
                            evm_gas_used: 0,

                            arbos60_refund_gas: 0,
                            gas_price_positive: self.arb_ctx.basefee > U256::ZERO,
                            stylus_data_fee: U256::ZERO,
                            retry_context: None,
                            coinbase_tip_per_gas: 0,
                            capped_gas_price: false,
                            actual_gas_price: self.arb_ctx.basefee,
                        });
                        return Ok(EthTxResult {
                            result: revm::context::result::ResultAndState {
                                result: ExecutionResult::Revert {
                                    gas: synthetic_result_gas(0),
                                    logs: Vec::new(),
                                    output: alloy_primitives::Bytes::new(),
                                },
                                state: Default::default(),
                            },
                            blob_gas_used: 0,
                            tx_type,
                        });
                    }

                    // Track escrow transfer addresses.
                    if !value.is_zero() {
                        self.zombie_accounts.remove(&escrow);
                    }
                    self.zombie_accounts.remove(&sender);
                    self.touched_accounts.insert(escrow);
                    self.touched_accounts.insert(sender);

                    // Mint prepaid gas to sender.
                    let prepaid = self
                        .arb_ctx
                        .basefee
                        .saturating_mul(U256::from(tx_gas_limit));
                    let _ = arb_util::mint_balance(&sender, prepaid, |f, t, a| {
                        apply_balance_op(db, overlay, f, t, a)
                    });
                    // Record the pre-exec synthetic credits (escrow value +
                    // prepaid gas) as transitions now. The EVM's own commit
                    // would otherwise capture the transient prepaid mint as
                    // the revert baseline of a freshly-created redeemer,
                    // corrupting the account changeset and the stateRoot.
                    overlay.drain_and_apply(db, &self.zombie_accounts);

                    // Set retry context for end-tx processing.
                    if let Some(hooks) = self.arb_hooks.as_mut() {
                        hooks
                            .tx_proc
                            .prepare_retry_tx(info.ticket_id, info.refund_to);
                    }

                    retry_context = Some(PendingRetryContext {
                        ticket_id: info.ticket_id,
                        refund_to: info.refund_to,
                        max_refund: info.max_refund,
                        submission_fee_refund: info.submission_fee_refund,
                        call_value: recovered.tx().value(),
                    });
                }
                Ok(None) => {
                    // Retryable expired or not found — endTxNow=true.
                    let tx_type = recovered.tx().tx_type();
                    self.pending_tx = Some(PendingArbTx {
                        sender,
                        tx_gas_limit: 0,
                        arb_tx_type: Some(ArbTxType::ArbitrumRetryTx),
                        poster_gas: 0,
                        evm_gas_used: 0,

                        arbos60_refund_gas: 0,
                        gas_price_positive: self.arb_ctx.basefee > U256::ZERO,
                        stylus_data_fee: U256::ZERO,
                        retry_context: None,
                        coinbase_tip_per_gas: 0,
                        capped_gas_price: false,
                        actual_gas_price: self.arb_ctx.basefee,
                    });
                    let err_msg = format!("retryable ticket {} not found", info.ticket_id,);
                    return Ok(EthTxResult {
                        result: revm::context::result::ResultAndState {
                            result: ExecutionResult::Revert {
                                gas: synthetic_result_gas(0),
                                logs: Vec::new(),
                                output: alloy_primitives::Bytes::from(err_msg.into_bytes()),
                            },
                            state: Default::default(),
                        },
                        blob_gas_used: 0,
                        tx_type,
                    });
                }
                Err(_) => {
                    // State error opening retryable — endTxNow=true.
                    let tx_type = recovered.tx().tx_type();
                    self.pending_tx = Some(PendingArbTx {
                        sender,
                        tx_gas_limit: 0,
                        arb_tx_type: Some(ArbTxType::ArbitrumRetryTx),
                        poster_gas: 0,
                        evm_gas_used: 0,

                        arbos60_refund_gas: 0,
                        gas_price_positive: self.arb_ctx.basefee > U256::ZERO,
                        stylus_data_fee: U256::ZERO,
                        retry_context: None,
                        coinbase_tip_per_gas: 0,
                        capped_gas_price: false,
                        actual_gas_price: self.arb_ctx.basefee,
                    });
                    return Ok(EthTxResult {
                        result: revm::context::result::ResultAndState {
                            result: ExecutionResult::Revert {
                                gas: synthetic_result_gas(0),
                                logs: Vec::new(),
                                output: alloy_primitives::Bytes::from(
                                    format!("error opening retryable {}", info.ticket_id,)
                                        .into_bytes(),
                                ),
                            },
                            state: Default::default(),
                        },
                        blob_gas_used: 0,
                        tx_type,
                    });
                }
            }
        }

        // --- Poster cost and gas limiting ---

        let mut poster_gas = 0u64;
        let mut compute_hold_gas = 0u64;
        let calldata_units: u64 = if has_poster_costs {
            let level = self.arb_ctx.brotli_compression_level;
            let coinbase = self.arb_ctx.coinbase;
            let tx_ref = recovered.tx();
            let units = if coinbase == l1_pricing::BATCH_POSTER_ADDRESS {
                let tx_bytes_ref = tx_ref;
                tx_ref.poster_units_for(level, &mut || {
                    l1_pricing::poster_units_from_bytes(&tx_bytes_ref.encoded_2718(), level)
                })
            } else {
                0
            };
            let poster_cost = self
                .arb_ctx
                .l1_price_per_unit
                .saturating_mul(U256::from(units));

            if let Some(hooks) = self.arb_hooks.as_mut() {
                hooks.tx_proc.poster_gas = compute_poster_gas(
                    poster_cost,
                    actual_gas_price,
                    false,
                    self.arb_ctx.min_base_fee,
                );
                hooks.tx_proc.poster_fee =
                    actual_gas_price.saturating_mul(U256::from(hooks.tx_proc.poster_gas));
                poster_gas = hooks.tx_proc.poster_gas;
            }

            units
        } else {
            0
        };

        // Compute hold gas: clamp gas available for EVM execution to the
        // per-block (< v50) or per-tx (>= v50) gas limit. Applies to ALL
        // non-endTxNow txs (including retry txs with poster_gas=0), as the
        // GasChargingHook runs for every tx that enters the EVM.
        if let Some(hooks) = self.arb_hooks.as_mut()
            && !hooks.is_eth_call
        {
            let spec = spec_id_by_arbos_version(self.arb_ctx.arbos_version);
            let intrinsic_gas = calculate_initial_tx_gas_for_tx(&tx_env, spec).initial_total_gas;
            let gas_after_intrinsic = tx_gas_limit.saturating_sub(intrinsic_gas);
            let gas_after_poster = gas_after_intrinsic.saturating_sub(poster_gas);

            let max_compute = if hooks.arbos_version < ARBOS_VERSION_50 {
                hooks.per_block_gas_limit
            } else {
                hooks.per_tx_gas_limit.saturating_sub(intrinsic_gas)
            };

            if gas_after_poster > max_compute {
                compute_hold_gas = gas_after_poster - max_compute;
                hooks.tx_proc.compute_hold_gas = compute_hold_gas;
            }
        }

        if self.compute_budget.rejects_compute_gas(
            self.arb_ctx.arbos_version,
            tx_gas_limit,
            poster_gas,
            is_user_tx,
        ) {
            return Err(BlockExecutionError::other(BlockGasLimitReached));
        }

        // Add calldata units to L1 pricing state before EVM execution, and
        // read the filtered-tx status for the reverted_tx_hook via the same
        // ArbosState handle.
        let tx_hash_for_filter = recovered.tx().trie_hash();
        let is_filtered = {
            let db: &mut State<DB> = self.inner.evm_mut().db_mut();
            let arb_state = ArbosState::open(db, SystemBurner::new(None, false))
                .map_err(BlockExecutionError::other)?;
            if calldata_units > 0 {
                // SAFETY: see `Storage::state_mut()` invariant.
                let state_ref = unsafe { arb_state.backing_storage.state_mut() };
                let _ = arb_state
                    .l1_pricing_state
                    .add_to_units_since_update(state_ref, calldata_units);
            }
            arb_state
                .filtered_transactions
                .is_filtered_free(tx_hash_for_filter)
        };

        let mut tx_env = tx_env;
        let gas_deduction = poster_gas.saturating_add(compute_hold_gas);
        if gas_deduction > 0 {
            let evm_gas_limit_before = revm::context_interface::Transaction::gas_limit(&tx_env);
            tx_env.set_gas_limit(evm_gas_limit_before.saturating_sub(gas_deduction));
        }

        self.precompile_ctx.set_sender(sender);

        // --- RevertedTxHook: check for pre-recorded reverted or filtered txs ---
        // Called after gas charging but before EVM execution.
        {
            use arbos::tx_processor::RevertedTxAction;

            let tx_hash = tx_hash_for_filter;

            if let Some(hooks) = self.arb_hooks.as_ref() {
                let action = hooks.tx_proc.reverted_tx_hook(
                    Some(tx_hash),
                    None, // pre_recorded_gas: tx_proc looks up its hardcoded table
                    is_filtered,
                );

                match action {
                    RevertedTxAction::PreRecordedRevert { gas_to_consume } => {
                        let overlay = &mut self.state_overlay;
                        let db: &mut State<DB> = self.inner.evm_mut().db_mut();
                        increment_nonce(db, overlay, sender);
                        self.touched_accounts.insert(sender);
                        // RevertedTxHook fires after intrinsic deduction; the EVM never
                        // runs on this path, so add intrinsic manually:
                        // gasUsed = intrinsic + adjustedGas + posterGas.
                        let spec = spec_id_by_arbos_version(self.arb_ctx.arbos_version);
                        let intrinsic_gas =
                            calculate_initial_tx_gas_for_tx(&tx_env, spec).initial_total_gas;
                        let gas_used = intrinsic_gas
                            .saturating_add(gas_to_consume)
                            .saturating_add(poster_gas);
                        self.pending_tx = Some(PendingArbTx {
                            sender,
                            tx_gas_limit,
                            arb_tx_type,
                            poster_gas,
                            evm_gas_used: 0,
                            arbos60_refund_gas: gas_used,
                            gas_price_positive: self.arb_ctx.basefee > U256::ZERO,
                            stylus_data_fee: U256::ZERO,
                            retry_context,
                            coinbase_tip_per_gas: 0,
                            capped_gas_price: false,
                            actual_gas_price: self.arb_ctx.basefee,
                        });
                        return Ok(EthTxResult {
                            result: revm::context::result::ResultAndState {
                                result: ExecutionResult::Revert {
                                    gas: synthetic_result_gas(gas_used),
                                    logs: Vec::new(),
                                    output: alloy_primitives::Bytes::new(),
                                },
                                state: Default::default(),
                            },
                            blob_gas_used: 0,
                            tx_type: envelope_tx_type,
                        });
                    }
                    RevertedTxAction::FilteredTx => {
                        let overlay = &mut self.state_overlay;
                        let db: &mut State<DB> = self.inner.evm_mut().db_mut();
                        increment_nonce(db, overlay, sender);
                        self.touched_accounts.insert(sender);
                        // Consume all remaining gas.
                        let gas_used = tx_gas_limit;
                        self.pending_tx = Some(PendingArbTx {
                            sender,
                            tx_gas_limit,
                            arb_tx_type,
                            poster_gas,
                            evm_gas_used: 0,
                            arbos60_refund_gas: tx_gas_limit.saturating_sub(compute_hold_gas),
                            gas_price_positive: self.arb_ctx.basefee > U256::ZERO,
                            stylus_data_fee: U256::ZERO,
                            retry_context,
                            coinbase_tip_per_gas: 0,
                            capped_gas_price: false,
                            actual_gas_price: self.arb_ctx.basefee,
                        });
                        return Ok(EthTxResult {
                            result: revm::context::result::ResultAndState {
                                result: ExecutionResult::Revert {
                                    gas: synthetic_result_gas(gas_used),
                                    logs: Vec::new(),
                                    output: alloy_primitives::Bytes::from(
                                        "filtered transaction".as_bytes(),
                                    ),
                                },
                                state: Default::default(),
                            },
                            blob_gas_used: 0,
                            tx_type: envelope_tx_type,
                        });
                    }
                    RevertedTxAction::None => {}
                }
            }
        }

        // --- Execute via inner EVM executor ---

        // Save the original gas price before tip drop for upfront balance check.
        // The balance check uses GasFeeCap (full gas price), not the
        // effective gas price after tip drop.
        let upfront_gas_price: u128 = revm::context_interface::Transaction::gas_price(&tx_env);

        // Stash the pre-cap effective price for Stylus `tx.gasprice` before
        // the tip-drop cap below rewrites `tx_env.gas_price` to base_fee.
        {
            let base_fee_u128: u128 = self.arb_ctx.basefee.try_into().unwrap_or(u128::MAX);
            let effective: u128 =
                match revm::context_interface::Transaction::max_priority_fee_per_gas(&tx_env) {
                    Some(max_priority) => {
                        upfront_gas_price.min(base_fee_u128.saturating_add(max_priority))
                    }
                    None => upfront_gas_price,
                };
            self.precompile_ctx.set_effective_gas_price(effective);
        }

        // Effective tip per gas (per EIP-1559): min(max_priority_fee, max_fee - base_fee).
        // This is what revm mints to coinbase. Used by commit_transaction to
        // redirect coinbase tip to network when CollectTips() is true.
        let effective_tip_per_gas: u128 = {
            let bf: u128 = self.arb_ctx.basefee.try_into().unwrap_or(u128::MAX);
            let max_fee: u128 = upfront_gas_price; // gas_price() returns max_fee_per_gas for EIP-1559
            let max_minus_bf = max_fee.saturating_sub(bf);
            match revm::context_interface::Transaction::max_priority_fee_per_gas(&tx_env) {
                Some(max_priority) => max_priority.min(max_minus_bf),
                None => max_minus_bf,
            }
        };

        // Drop the priority fee tip: cap gas price to the base fee.
        // For ArbOS versions where CollectTips() = false (most pre-v60 + v60+
        // when tip-collection is disabled), capping makes GASPRICE return the
        // base fee. When CollectTips() = true (v9 or v60+ with the flag set),
        // we leave gas_price intact so GASPRICE returns the full price; revm
        // mints the tip to coinbase (= batch_poster) which is post-EVM
        // redirected to the network fee account by commit_transaction.
        let should_drop_tip = self
            .arb_hooks
            .as_ref()
            .map(|h| h.drop_tip())
            .unwrap_or(false);
        if should_drop_tip {
            let base_fee: u128 = self.arb_ctx.basefee.try_into().unwrap_or(u128::MAX);
            if upfront_gas_price > base_fee {
                tx_env.set_gas_price(base_fee);
                tx_env.set_gas_priority_fee(Some(0));
            }
        }

        self.precompile_ctx
            .set_tx_is_aliased(arbos::util::does_tx_type_alias(tx_type_raw));

        {
            let poster_fee_val = self
                .arb_hooks
                .as_ref()
                .map(|h| h.tx_proc.poster_fee)
                .unwrap_or(U256::ZERO);
            self.precompile_ctx
                .set_poster_fee(poster_fee_val.try_into().unwrap_or(u128::MAX));
            let retryable_id = retry_context
                .as_ref()
                .map(|ctx| ctx.ticket_id)
                .unwrap_or(B256::ZERO);
            self.precompile_ctx.set_retryable_id(retryable_id);
            let redeemer = retry_context
                .as_ref()
                .map(|ctx| ctx.refund_to)
                .unwrap_or(Address::ZERO);
            self.precompile_ctx.set_redeemer(redeemer);
        }

        let mut rollback_pre_exec_state =
            |this: &mut Self, units: u64| -> Result<(), BlockExecutionError> {
                this.precompile_ctx.reset_tx();
                let db: &mut State<DB> = this.inner.evm_mut().db_mut();
                if let Some(checkpoint) = retry_state_checkpoint.take() {
                    checkpoint.restore(db, &mut this.touched_accounts, &mut this.zombie_accounts);
                    this.state_overlay.reset_tx();
                } else if units > 0 {
                    let arb_state = ArbosState::open(db, SystemBurner::new(None, false))
                        .map_err(BlockExecutionError::other)?;
                    // SAFETY: see `Storage::state_mut()` invariant.
                    let state_ref = unsafe { arb_state.backing_storage.state_mut() };
                    let _ = arb_state
                        .l1_pricing_state
                        .subtract_from_units_since_update(state_ref, units);
                }
                Ok(())
            };

        // Manual balance and nonce validation. ContractTx (0x66) and RetryTx
        // (0x68) skip nonce checks.
        let needs_precheck =
            !is_arb_internal && !is_arb_deposit && !is_submit_retryable && !is_retry_tx;
        if needs_precheck {
            let db: &mut State<DB> = self.inner.evm_mut().db_mut();
            let account = db
                .load_cache_account(sender)
                .ok()
                .and_then(|a| a.account_info());
            let sender_balance = account.as_ref().map(|a| a.balance).unwrap_or(U256::ZERO);
            let sender_nonce = account.as_ref().map(|a| a.nonce).unwrap_or(0);

            // Nonce check: ContractTx skips (skipNonceChecks=true).
            if !is_contract_tx {
                let tx_nonce = revm::context_interface::Transaction::nonce(&tx_env);
                if tx_nonce != sender_nonce {
                    rollback_pre_exec_state(self, calldata_units)?;
                    return Err(BlockExecutionError::msg(format!(
                        "nonce mismatch: address {sender} tx nonce {tx_nonce} != state nonce {sender_nonce}"
                    )));
                }
            }

            // Base fee check. cfg.disable_base_fee is set chain-wide so revm
            // skips London's preCheck for every tx. The Go preCheck (state_transition.go
            // preCheck) only skips the basefee comparison when NoBaseFee is on AND
            // both GasFeeCap and GasTipCap are zero — i.e. tx types with no fee
            // intent (ArbitrumDepositTx, ArbitrumInternalTx). Every other user tx,
            // including ArbitrumUnsignedTx (0x65), ArbitrumContractTx (0x66),
            // ArbitrumRetryTx (0x68), and ArbitrumSubmitRetryableTx (0x69), has a
            // non-zero GasFeeCap and gets the check applied. needs_precheck already
            // excludes deposit and internal, as well as retry/submit-retryable.
            let base_fee = self.arb_ctx.basefee;
            if U256::from(upfront_gas_price) < base_fee {
                rollback_pre_exec_state(self, calldata_units)?;
                return Err(BlockExecutionError::msg(format!(
                    "max fee per gas less than block base fee: address {sender}, maxFeePerGas: {upfront_gas_price}, baseFee: {base_fee}"
                )));
            }

            let gas_cost = U256::from(tx_gas_limit) * U256::from(upfront_gas_price);
            let tx_value = revm::context_interface::Transaction::value(&tx_env);
            let total_cost = gas_cost.saturating_add(tx_value);
            if sender_balance < total_cost {
                rollback_pre_exec_state(self, calldata_units)?;
                return Err(BlockExecutionError::msg(format!(
                    "insufficient funds: address {sender} have {sender_balance} want {total_cost}"
                )));
            }

            if calldata_floor_gas > tx_gas_limit {
                rollback_pre_exec_state(self, calldata_units)?;
                return Err(BlockExecutionError::msg(format!(
                    "insufficient gas for floor data gas: address {sender} gas limit {tx_gas_limit} floor {calldata_floor_gas}"
                )));
            }
        }

        // Fix nonce for retry and contract txs: skipNonceChecks() skips
        // the preCheck nonce validation but the nonce is still incremented in
        // TransitionDb for non-CREATE calls. Override the tx_env nonce to
        // match the sender's current state nonce so revm increments from the
        // right value.
        if is_retry_tx || is_contract_tx {
            let db: &mut State<DB> = self.inner.evm_mut().db_mut();
            let sender_nonce = db
                .load_cache_account(sender)
                .map(|a| a.account_info().map(|i| i.nonce).unwrap_or(0))
                .unwrap_or(0);
            tx_env.set_nonce(sender_nonce);
        }

        {
            let to_addr = match recovered.tx().kind() {
                TxKind::Call(a) => Some(a),
                _ => None,
            };
            if to_addr == Some(arb_precompiles::ARBWASM_ADDRESS)
                && self.precompile_ctx.block.arbos_version >= ARBOS_VERSION_STYLUS
            {
                self.precompile_ctx.set_stylus_call_value(tx_value);
                if tx_value > U256::ZERO {
                    tx_env.set_value(U256::ZERO);
                }
            } else {
                self.precompile_ctx.set_stylus_call_value(U256::ZERO);
            }
        }

        let charged_before_execution = actual_gas_price
            .saturating_mul(U256::from(poster_gas.saturating_add(compute_hold_gas)));
        if !charged_before_execution.is_zero() {
            let overlay = &mut self.state_overlay;
            let db: &mut State<DB> = self.inner.evm_mut().db_mut();
            if let Err(err) = burn_balance(&sender, charged_before_execution, |from, to, amount| {
                apply_balance_op(db, overlay, from, to, amount)
            }) {
                rollback_pre_exec_state(self, calldata_units)?;
                return Err(BlockExecutionError::other(err));
            }
            overlay.drain_and_apply(db, &self.zombie_accounts);
            self.touched_accounts.insert(sender);
            self.charged_before_execution = charged_before_execution;
        }

        let mut output = match self
            .inner
            .execute_transaction_without_commit((tx_env, recovered))
        {
            Ok(output) => output,
            Err(err) => {
                let charged_before_execution = mem::take(&mut self.charged_before_execution);
                if !charged_before_execution.is_zero() {
                    let overlay = &mut self.state_overlay;
                    let db: &mut State<DB> = self.inner.evm_mut().db_mut();
                    mint_balance(&sender, charged_before_execution, |from, to, amount| {
                        apply_balance_op(db, overlay, from, to, amount)
                    })
                    .map_err(BlockExecutionError::other)?;
                    overlay.drain_and_apply(db, &self.zombie_accounts);
                }
                rollback_pre_exec_state(self, calldata_units)?;
                return Err(err);
            }
        };

        // Capture gas_used as reported by reth's EVM (before our adjustments).
        // This represents the gas cost reth already deducted from the sender.
        let evm_gas_used = output.result.result.tx_gas_used();
        // The EIP-3529 gas refund lowers what the sender pays, but the ArbOS 60
        // refund is priced on the gas used before it, so keep it around.
        let gas_refunded = match &output.result.result {
            ExecutionResult::Success { gas, .. } => gas.inner_refunded(),
            _ => 0,
        };

        // Adjust gas_used to include poster_gas only.
        // poster_gas was deducted from gas_limit before EVM execution so reth's
        // reported gas_used doesn't include it. Adding it back produces correct
        // receipt gas_used. compute_hold_gas is NOT added: it is returned via
        // calcHeldGasRefund() before computing final gasUsed, and
        // NonRefundableGas() excludes it from the refund denominator.
        if poster_gas > 0 {
            adjust_result_gas_used(&mut output.result.result, poster_gas);
        }

        // Scan execution logs for RedeemScheduled events (manual redeem path).
        // The ArbRetryableTx.Redeem precompile emits this event; we discover it
        // here and schedule the retry tx via the ScheduledTxes() mechanism.
        //
        // The precompile emits a placeholder retry-tx hash (keccak256(ticket_id||nonce)).
        // Replace it with the real EIP-2718 encoded tx hash.
        let mut total_donated_gas = 0u64;
        // Collect (log_index, correct_hash) for patching logs before commit.
        let mut retry_tx_hash_fixes: Vec<(usize, B256)> = Vec::new();
        if let ExecutionResult::Success { ref logs, .. } = output.result.result {
            let redeem_topic = arb_precompiles::redeem_scheduled_topic();
            let precompile_addr = arb_precompiles::ARBRETRYABLETX_ADDRESS;

            for (log_idx, log) in logs.iter().enumerate() {
                if log.address != precompile_addr {
                    continue;
                }
                if log.topics().is_empty() || log.topics()[0] != redeem_topic {
                    continue;
                }
                if log.topics().len() < 4 || log.data.data.len() < 128 {
                    continue;
                }

                let ticket_id = log.topics()[1];
                let seq_num_bytes = log.topics()[3];
                let nonce =
                    u64::from_be_bytes(seq_num_bytes.0[24..32].try_into().unwrap_or([0u8; 8]));
                let data = &log.data.data;
                let donated_gas = U256::from_be_slice(&data[0..32]).to::<u64>();
                total_donated_gas = total_donated_gas.saturating_add(donated_gas);
                let gas_donor = Address::from_slice(&data[44..64]);
                let max_refund = U256::from_be_slice(&data[64..96]);
                let submission_fee_refund = U256::from_be_slice(&data[96..128]);

                // Open the retryable and construct the retry tx. Scoped so
                // `arb_state` is dropped before we re-borrow `self` to push the
                // scheduled tx into `arb_hooks`.
                let (encoded_retry_tx, latest_backlog) = {
                    let current_time = {
                        let block = self.inner.evm().block();
                        revm::context::Block::timestamp(block).to::<u64>()
                    };
                    let chain_id = self.arb_ctx.chain_id;
                    let basefee = self.arb_ctx.basefee;
                    let db: &mut State<DB> = self.inner.evm_mut().db_mut();
                    let arb_state = ArbosState::open(db, SystemBurner::new(None, false))
                        .map_err(BlockExecutionError::other)?;
                    // SAFETY: see `Storage::state_mut()` invariant.
                    let state_ref = unsafe { arb_state.backing_storage.state_mut() };

                    let mut encoded_retry_tx = None;
                    if let Ok(Some(retryable)) =
                        arb_state
                            .retryable_state
                            .open_retryable(state_ref, ticket_id, current_time)
                    {
                        let _ = retryable.increment_num_tries(state_ref);

                        if let Ok(retry_tx) = retryable.make_tx(
                            state_ref,
                            U256::from(chain_id),
                            nonce,
                            basefee,
                            donated_gas,
                            ticket_id,
                            gas_donor,
                            max_refund,
                            submission_fee_refund,
                        ) {
                            let mut encoded = Vec::new();
                            encoded.push(ArbTxType::ArbitrumRetryTx.as_u8());
                            alloy_rlp::Encodable::encode(&retry_tx, &mut encoded);
                            let correct_hash = keccak256(&encoded);
                            retry_tx_hash_fixes.push((log_idx, correct_hash));
                            encoded_retry_tx = Some(encoded);
                        }
                    }

                    arb_state
                        .l2_pricing_state
                        .shrink_backlog(state_ref, donated_gas)
                        .map_err(BlockExecutionError::other)?;
                    let backlog = arb_state.l2_pricing_state.gas_backlog(state_ref).ok();
                    (encoded_retry_tx, backlog)
                };

                if let Some(encoded) = encoded_retry_tx
                    && let Some(hooks) = self.arb_hooks.as_mut()
                {
                    hooks.tx_proc.scheduled_txs.push(encoded);
                }
                if let Some(b) = latest_backlog {
                    self.precompile_ctx.block.set_current_gas_backlog(b);
                }
            }
        }

        // Patch RedeemScheduled event logs with the correct retry tx hash.
        // The precompile emits a placeholder; we replace topic[2] with the
        // actual EIP-2718 encoded tx hash computed from the constructed retry tx.
        if !retry_tx_hash_fixes.is_empty()
            && let ExecutionResult::Success { ref mut logs, .. } = output.result.result
        {
            for (log_idx, correct_hash) in &retry_tx_hash_fixes {
                if let Some(log) = logs.get_mut(*log_idx)
                    && log.data.topics().len() > 2
                {
                    let topics = log.data.topics_mut_unchecked();
                    topics[2] = *correct_hash;
                }
            }
        }

        // Handle Stylus activation/keepalive data fee payment post-commit.
        // We zero out tx_env.value before EVM execution (below) so revm
        // doesn't transfer value to the precompile. The data_fee transfer
        // from sender to network happens via the cache after commit.
        let stylus_data_fee = if self.precompile_ctx.take_stylus_activation_addr().is_some()
            || self.precompile_ctx.take_stylus_keepalive_hash().is_some()
        {
            self.precompile_ctx.take_stylus_activation_data_fee()
        } else {
            U256::ZERO
        };

        // EIP-7623 makes a data-heavy tx pay the calldata floor. The receipt gas is
        // raised to the floor and the sender pays it through sender_extra_gas.
        // The ArbOS 60 refund is priced on the gas used before the EIP-3529 refund,
        // minus any gas a Stylus frame burned failing its upfront cost. When the
        // floor applies it is priced on the floor plus the refund instead.
        let gas_before_floor = output.result.result.tx_gas_used();
        let arbos60_refund_gas = if calldata_floor_gas > gas_before_floor {
            adjust_result_gas_used(
                &mut output.result.result,
                calldata_floor_gas - gas_before_floor,
            );
            calldata_floor_gas.saturating_add(gas_refunded)
        } else {
            gas_before_floor
                .saturating_add(gas_refunded)
                .saturating_sub(self.precompile_ctx.stylus_upfront_oog_gas())
        };

        // Capture effective tip per gas (gas_price - base_fee, clamped >= 0).
        // The effective tip per gas captured before EVM execution. Used by
        // commit_transaction to redirect coinbase's tip mint to network.
        let coinbase_tip_per_gas: u128 = effective_tip_per_gas;
        let capped_gas_price = should_drop_tip;

        self.pending_tx = Some(PendingArbTx {
            sender,
            tx_gas_limit,
            arb_tx_type,
            poster_gas,
            evm_gas_used,
            arbos60_refund_gas,
            gas_price_positive: self.arb_ctx.basefee > U256::ZERO,
            stylus_data_fee,
            retry_context,
            coinbase_tip_per_gas,
            capped_gas_price,
            actual_gas_price,
        });

        Ok(output)
    }
}

impl<'db, DB, E, Spec, R> BlockExecutor for ArbBlockExecutor<'_, E, Spec, R>
where
    DB: Database + 'db,
    E: Evm<
            DB = &'db mut State<DB>,
            Tx: FromRecoveredTx<R::Transaction>
                    + FromTxWithEncoded<R::Transaction>
                    + ArbTransactionEnv,
        >,
    Spec: EthExecutorSpec,
    R: ReceiptBuilder<
            Transaction: Transaction + Encodable2718 + ArbTransactionExt,
            Receipt: TxReceipt<Log = Log> + arb_primitives::SetArbReceiptFields,
        >,
    R::Transaction: TransactionEnvelope<TxType: Send + 'static>,
{
    type Transaction = R::Transaction;
    type Receipt = R::Receipt;
    type Evm = E;
    type Result = EthTxResult<E::HaltReason, <R::Transaction as TransactionEnvelope>::TxType>;

    fn apply_pre_execution_changes(&mut self) -> Result<(), BlockExecutionError> {
        self.balance_ledger
            .expect_delta(state_balance_delta(self.inner.evm().db()).unwrap_or_default());
        self.inner.apply_pre_execution_changes()?;

        // Populate header-derived fields from the EVM block/cfg environment.
        {
            let block = self.inner.evm().block();
            let timestamp = revm::context::Block::timestamp(block).to::<u64>();
            if self.arb_ctx.block_timestamp == 0 {
                self.arb_ctx.block_timestamp = timestamp;
            }
            self.arb_ctx.coinbase = revm::context::Block::beneficiary(block);
            self.arb_ctx.basefee = U256::from(revm::context::Block::basefee(block));
            // The block env carries no chain id, so the generic execution path
            // (e.g. re-execute) leaves it defaulted; the producer sets it via
            // with_arb_ctx. Source it from the EVM cfg when unset so retryable
            // auto-redeem tx hashes are correct.
            if self.arb_ctx.chain_id == 0 {
                self.arb_ctx.chain_id = self.inner.evm().chain_id();
            }
            if let Some(prevrandao) = revm::context::Block::prevrandao(block)
                && self.arb_ctx.l1_block_number == 0
            {
                self.arb_ctx.l1_block_number = extract_l1_block_number_from_mix_hash(prevrandao);
            }
        }

        // Ensure L2 block number is set for precompile access.
        // block_env.number holds L1 block number; L2 comes from the sealed header
        // (set via arb_context_for_block or with_arb_ctx). If still 0, we're in a
        // path where it wasn't explicitly set — this shouldn't happen in production.
        if self.arb_ctx.l2_block_number > 0 {
            self.precompile_ctx
                .block
                .cache_l1_block_number(self.arb_ctx.l2_block_number, self.arb_ctx.l1_block_number);
        }

        // Load ArbOS state parameters from the EVM database.
        // Block-start operations (pricing model update, retryable reaping, etc.)
        // are triggered by the startBlock internal tx, NOT here.
        let db: &mut State<DB> = self.inner.evm_mut().db_mut();
        let arb_state = ArbosState::open(db, SystemBurner::new(None, false))
            .map_err(BlockExecutionError::other)?;
        // SAFETY: see `Storage::state_mut()` invariant. The returned reference
        // inherits the storage handle's `'a` lifetime, decoupled from `&arb_state`.
        let state_ref = unsafe { arb_state.backing_storage.state_mut() };

        if let Ok(base_fee) = arb_state.l2_pricing_state.base_fee_wei(state_ref) {
            self.arb_ctx.basefee = base_fee;
        }

        load_state_params(
            &mut self.arb_ctx,
            &mut self.precompile_ctx,
            &mut self.arb_hooks,
            state_ref,
            &arb_state,
        );

        self.compute_budget = ComputeBudget::new(
            arb_state
                .l2_pricing_state
                .per_block_gas_limit(state_ref)
                .unwrap_or(0),
        );

        if let Ok(l1_block_number) = arb_state.blockhashes.l1_block_number(state_ref) {
            let lower = l1_block_number.saturating_sub(256);
            for n in lower..l1_block_number {
                // Reborrow `state_ref` for the read; the borrow ends before
                // the subsequent `block_hashes.insert` writes to the cache.
                if let Ok(Some(hash)) = arb_state.blockhashes.block_hash(state_ref, n) {
                    state_ref.block_hashes.insert(n, hash);
                }
            }
        }

        // L2 block hashes for arbBlockHash(): parent from the header, deeper
        // committed ancestors from the state provider. The producer additionally
        // surfaces unflushed in-memory ancestors via its own header-chain walk.
        {
            let parent_hash = self.arb_ctx.parent_hash;
            let current_l2 = self.arb_ctx.l2_block_number;
            let block = Arc::clone(&self.precompile_ctx.block);
            populate_l2_block_hash_window(&block, current_l2, parent_hash, |n| {
                match state_ref.database.block_hash(n) {
                    Ok(hash) if hash != B256::ZERO => Some(hash),
                    _ => None,
                }
            });
        }

        tracing::trace!(
            target: "arb::executor",
            l1_block = self.arb_ctx.l1_block_number,
            delayed_msgs = self.arb_ctx.delayed_messages_read,
            chain_id = self.arb_ctx.chain_id,
            basefee = %self.arb_ctx.basefee,
            arbos_version = self.arb_ctx.arbos_version,
            has_hooks = self.arb_hooks.is_some(),
            "starting block execution"
        );

        Ok(())
    }

    fn execute_transaction_without_commit(
        &mut self,
        tx: impl ExecutableTx<Self>,
    ) -> Result<Self::Result, BlockExecutionError> {
        self.check_commit_error()?;
        let (tx_env, recovered) = tx.into_parts();
        let is_user_tx = is_user_tx_type(ArbTxType::from_u8(recovered.tx().ty()).ok());
        let result = self.execute_transaction_impl((tx_env, recovered));
        if result.is_err() {
            self.compute_budget.charge_failed_tx(is_user_tx);
        }
        result
    }

    fn execute_transaction_with_commit_condition(
        &mut self,
        tx: impl ExecutableTx<Self>,
        f: impl FnOnce(&Self::Result) -> CommitChanges,
    ) -> Result<Option<GasOutput>, BlockExecutionError> {
        // Commit fallibly so a failed commit fails this call, not a later one.
        let output = self.execute_transaction_without_commit(tx)?;
        if !f(&output).should_commit() {
            return Ok(None);
        }
        self.try_commit_transaction(output).map(Some)
    }

    fn commit_transaction(&mut self, output: Self::Result) -> GasOutput {
        // The trait commit is infallible; poison the executor so the next
        // fallible call surfaces the failure.
        self.try_commit_transaction(output).unwrap_or_else(|err| {
            self.commit_error = Some(err);
            GasOutput::default()
        })
    }

    fn finish(self) -> Result<(Self::Evm, BlockExecutionResult<R::Receipt>), BlockExecutionError> {
        if let Some(err) = self.commit_error {
            return Err(err);
        }
        if let Some(delta) = state_balance_delta(self.inner.evm.db()) {
            self.balance_ledger
                .verify(delta, self.precompile_ctx.block.allow_debug_precompiles)
                .map_err(BlockExecutionError::other)?;
        }
        // Skip inner.finish() to avoid Ethereum block rewards.
        // Arbitrum has no block rewards (no PoW/PoS mining).
        // Directly extract the EVM and receipts instead.
        let mut result = BlockExecutionResult {
            receipts: self.inner.receipts,
            requests: Default::default(),
            gas_used: self.inner.cumulative_tx_gas_used,
            blob_gas_used: self.inner.blob_gas_used,
        };
        // Set Arbitrum-specific fields on each receipt from tracking vectors.
        for (i, receipt) in result.receipts.iter_mut().enumerate() {
            if let Some(&l1_gas) = self.gas_used_for_l1.get(i) {
                arb_primitives::SetArbReceiptFields::set_gas_used_for_l1(receipt, l1_gas);
            }
        }
        Ok((self.inner.evm, result))
    }

    fn set_state_hook(&mut self, hook: Option<Box<dyn OnStateHook>>) {
        self.inner.set_state_hook(hook);
    }

    fn evm_mut(&mut self) -> &mut Self::Evm {
        self.inner.evm_mut()
    }

    fn evm(&self) -> &Self::Evm {
        self.inner.evm()
    }

    fn receipts(&self) -> &[Self::Receipt] {
        self.inner.receipts()
    }
}

impl<'db, DB, E, Spec, R> TryCommitTransaction for ArbBlockExecutor<'_, E, Spec, R>
where
    DB: Database + 'db,
    E: Evm<
            DB = &'db mut State<DB>,
            Tx: FromRecoveredTx<R::Transaction>
                    + FromTxWithEncoded<R::Transaction>
                    + ArbTransactionEnv,
        >,
    Spec: EthExecutorSpec,
    R: ReceiptBuilder<
            Transaction: Transaction + Encodable2718 + ArbTransactionExt,
            Receipt: TxReceipt<Log = Log> + arb_primitives::SetArbReceiptFields,
        >,
    R::Transaction: TransactionEnvelope<TxType: Send + 'static>,
{
    fn try_commit_transaction(
        &mut self,
        output: Self::Result,
    ) -> Result<GasOutput, BlockExecutionError> {
        // Extract info needed for fee distribution before the output is consumed.
        let pending = self.pending_tx.take();
        let gas_used_total = output.result.result.tx_gas_used();
        let success = matches!(&output.result.result, ExecutionResult::Success { .. });

        // Scan receipt logs for L2→L1 withdrawal events and burn value from ArbSys.
        // Value transferred to the ArbSys address during a withdrawEth call
        // is burned (subtracted from ArbSys balance) after the tx commits.
        let mut withdrawal_value = U256::ZERO;
        if let ExecutionResult::Success { ref logs, .. } = output.result.result {
            let arbsys_addr = arb_precompiles::ARBSYS_ADDRESS;
            let l2_to_l1_tx_topic = keccak256(
                b"L2ToL1Tx(address,address,uint256,uint256,uint256,uint256,uint256,uint256,bytes)",
            );
            let native_token_minted_topic = arb_precompiles::native_token_minted_topic();
            let native_token_burned_topic = arb_precompiles::native_token_burned_topic();
            for log in logs {
                if log.address == arb_precompiles::ARBNATIVETOKENMANAGER_ADDRESS
                    && let Some(topic) = log.data.topics().first()
                    && (*topic == native_token_minted_topic || *topic == native_token_burned_topic)
                {
                    if log.data.data.len() != 32 {
                        return Err(BlockExecutionError::msg(format!(
                            "malformed native token event data length {}",
                            log.data.data.len()
                        )));
                    }
                    let amount = U256::from_be_slice(&log.data.data);
                    if *topic == native_token_minted_topic {
                        self.balance_ledger.expect_mint(amount);
                    } else {
                        self.balance_ledger.expect_burn(amount);
                    }
                }
                if log.address == arbsys_addr
                    && !log.data.topics().is_empty()
                    && log.data.topics()[0] == l2_to_l1_tx_topic
                {
                    // L2ToL1Tx data layout: ABI-encoded [caller, arb_block, eth_block, timestamp,
                    // callvalue, data] callvalue is at offset 4*32 = 128 bytes.
                    if log.data.data.len() >= 160 {
                        let callvalue = U256::from_be_slice(&log.data.data[128..160]);
                        withdrawal_value = withdrawal_value.saturating_add(callvalue);
                        self.balance_ledger.expect_burn(callvalue);
                    }
                }
            }
        }

        for addr in output.result.state.keys() {
            self.touched_accounts.insert(*addr);
        }
        self.balance_ledger
            .expect_burn(self.precompile_ctx.tx.lock().selfdestruct_burn);

        let gas_output = self.inner.commit_transaction(output);
        let gas_used = gas_output.tx_gas_used();

        // An owner setter flags a per-tx state-parameter change; refresh the
        // cached values so it takes effect within the block, including the
        // setting transaction's own subsequent accounting.
        if self
            .precompile_ctx
            .block
            .state_params_dirty
            .swap(false, std::sync::atomic::Ordering::Relaxed)
        {
            self.refresh_state_params();
        }

        // Redirect the coinbase tip to network_fee_account when
        // CollectTips is on. tx_env.gas_limit is shrunk by poster_gas before
        // revm, so revm only minted `tip * compute_gas` to coinbase — that's
        // the amount to transfer. tip × posterGas is burned implicitly.
        if let Some(ref p) = pending
            && !p.capped_gas_price
            && p.coinbase_tip_per_gas > 0
            && gas_used > 0
        {
            let coinbase = self.arb_ctx.coinbase;
            let net_acct = self.arb_ctx.network_fee_account;
            let compute_gas = gas_used.saturating_sub(p.poster_gas);
            let tip_to_network =
                U256::from(p.coinbase_tip_per_gas).saturating_mul(U256::from(compute_gas));
            if coinbase != net_acct && !tip_to_network.is_zero() {
                let overlay = &mut self.state_overlay;
                let db: &mut State<DB> = self.inner.evm_mut().db_mut();
                if get_balance(db, coinbase) >= tip_to_network {
                    let _ = arb_util::transfer_balance(
                        Some(&coinbase),
                        Some(&net_acct),
                        tip_to_network,
                        |f, t, a| apply_balance_op(db, overlay, f, t, a),
                    );
                    self.touched_accounts.insert(coinbase);
                    self.touched_accounts.insert(net_acct);
                }
            }
        }

        // Stylus activation data fee: sender → network (via cache, post-commit).
        // Value was zeroed in tx_env so sender still has the ETH.
        if let Some(ref p) = pending
            && !p.stylus_data_fee.is_zero()
        {
            let overlay = &mut self.state_overlay;
            let db: &mut State<DB> = self.inner.evm_mut().db_mut();
            let _ = arb_util::burn_balance(&p.sender, p.stylus_data_fee, |f, t, a| {
                apply_balance_op(db, overlay, f, t, a)
            });
            let _ = arb_util::mint_balance(
                &self.arb_ctx.network_fee_account,
                p.stylus_data_fee,
                |f, t, a| apply_balance_op(db, overlay, f, t, a),
            );
            self.touched_accounts.insert(p.sender);
            self.touched_accounts
                .insert(self.arb_ctx.network_fee_account);
        }

        // Cancelled-retryable escrow sweep: move the ticket's escrow balance to
        // its beneficiary in the same block, through the cache and overlay so it
        // forms a single state transition.
        if let Some((escrow, beneficiary)) = self.precompile_ctx.take_cancel_escrow_sweep() {
            let arbos_ver = self.arb_ctx.arbos_version;
            let touched_ptr = &mut self.touched_accounts as *mut rustc_hash::FxHashSet<Address>;
            let zombie_ptr = &mut self.zombie_accounts as *mut rustc_hash::FxHashSet<Address>;
            let finalise_ptr = &self.finalise_deleted as *const rustc_hash::FxHashSet<Address>;
            let overlay_ptr = &mut self.state_overlay as *mut StateOverlay;
            let db: &mut State<DB> = self.inner.evm_mut().db_mut();
            let amount = get_balance(db, escrow);

            // SAFETY: see `Storage::state_mut()` invariant. The pointers reborrow
            // disjoint fields of `self` (`touched_accounts`, `zombie_accounts`,
            // `finalise_deleted`, `state_overlay`); `db` borrows `self.inner`. No
            // two of these alias within this block.
            unsafe {
                if amount.is_zero() && arbos_ver < ARBOS_VERSION_STYLUS {
                    create_zombie_if_deleted(
                        db,
                        &mut *overlay_ptr,
                        escrow,
                        &*finalise_ptr,
                        &mut *zombie_ptr,
                        &mut *touched_ptr,
                    );
                }
                let _ = apply_balance_op(
                    db,
                    &mut *overlay_ptr,
                    Some(&escrow),
                    Some(&beneficiary),
                    amount,
                );
                if !amount.is_zero() {
                    (*zombie_ptr).remove(&escrow);
                }
                (*zombie_ptr).remove(&beneficiary);
                (*touched_ptr).insert(escrow);
                (*touched_ptr).insert(beneficiary);
            }
        }

        // Burn ETH from ArbSys address for L2→L1 withdrawals.
        if !withdrawal_value.is_zero() {
            let overlay = &mut self.state_overlay;
            let db: &mut State<DB> = self.inner.evm_mut().db_mut();
            let _ = arb_util::burn_balance(
                &arb_precompiles::ARBSYS_ADDRESS,
                withdrawal_value,
                |f, t, a| apply_balance_op(db, overlay, f, t, a),
            );
            self.touched_accounts
                .insert(arb_precompiles::ARBSYS_ADDRESS);
        }

        // Track poster gas for this receipt, in step with the receipts vector.
        let poster_gas_for_receipt = pending.as_ref().map_or(0, |p| p.poster_gas);
        self.gas_used_for_l1.push(poster_gas_for_receipt);

        // --- Post-execution: fee distribution ---
        if let Some(pending) = pending {
            let is_retry = pending.retry_context.is_some();

            // Safety check: gas refund should never exceed gas limit.
            debug_assert!(
                gas_used_total <= pending.tx_gas_limit,
                "gas_used ({gas_used_total}) exceeds gas_limit ({})",
                pending.tx_gas_limit
            );

            let sender_extra_gas = gas_used_total.saturating_sub(pending.evm_gas_used);
            let extra_cost = pending
                .actual_gas_price
                .saturating_mul(U256::from(sender_extra_gas));
            let charged_before_execution = mem::take(&mut self.charged_before_execution);
            if extra_cost != charged_before_execution {
                let overlay = &mut self.state_overlay;
                let db: &mut State<DB> = self.inner.evm_mut().db_mut();
                let apply_balance_change =
                    |from: Option<&Address>, to: Option<&Address>, amount| {
                        apply_balance_op(db, overlay, from, to, amount)
                    };
                if extra_cost > charged_before_execution {
                    burn_balance(
                        &pending.sender,
                        extra_cost - charged_before_execution,
                        apply_balance_change,
                    )
                } else {
                    mint_balance(
                        &pending.sender,
                        charged_before_execution - extra_cost,
                        apply_balance_change,
                    )
                }
                .map_err(BlockExecutionError::other)?;
                self.touched_accounts.insert(pending.sender);
            }

            if let Some(retry_ctx) = pending.retry_context {
                // RetryTx end-of-tx: handle gas refunds, retryable cleanup.
                let gas_left = pending.tx_gas_limit.saturating_sub(gas_used_total);

                let db: &mut State<DB> = self.inner.evm_mut().db_mut();
                let touched_ptr = &mut self.touched_accounts as *mut rustc_hash::FxHashSet<Address>;
                let zombie_ptr = &mut self.zombie_accounts as *mut rustc_hash::FxHashSet<Address>;
                let finalise_ptr = &self.finalise_deleted as *const rustc_hash::FxHashSet<Address>;
                let overlay_ptr = &mut self.state_overlay as *mut StateOverlay;
                let arbos_ver = self.arb_ctx.arbos_version;

                let arb_state_retry = ArbosState::open(db, SystemBurner::new(None, false))
                    .map_err(BlockExecutionError::other)?;
                // SAFETY: see `Storage::state_mut()` invariant. The cloned
                // storage handles below let the closures re-materialise the
                // state borrow on demand without holding a long-lived `&mut`.
                let burn_storage = arb_state_retry.backing_storage.clone();
                let transfer_storage = arb_state_retry.backing_storage.clone();
                let delete_transfer_storage = arb_state_retry.backing_storage.clone();
                let delete_balance_storage = arb_state_retry.backing_storage.clone();
                let escrow_storage = arb_state_retry.backing_storage.clone();

                let arbos60_refund_cost = (self.arb_ctx.arbos_version == ARBOS_VERSION_60)
                    .then(|| {
                        // SAFETY: see `Storage::state_mut()` invariant.
                        let state_ref = unsafe { arb_state_retry.backing_storage.state_mut() };
                        arb_state_retry
                            .l2_pricing_state
                            .arbos60_refund_cost(state_ref, pending.arbos60_refund_gas)
                            .ok()
                    })
                    .flatten();

                let result = self.arb_hooks.as_ref().map(|hooks| {
                    hooks.tx_proc.end_tx_retryable(
                        &EndTxRetryableParams {
                            gas_left,
                            gas_used: gas_used_total,
                            effective_base_fee: self.arb_ctx.basefee,
                            from: pending.sender,
                            refund_to: retry_ctx.refund_to,
                            max_refund: retry_ctx.max_refund,
                            submission_fee_refund: retry_ctx.submission_fee_refund,
                            ticket_id: retry_ctx.ticket_id,
                            value: U256::ZERO, // Already transferred in pre-exec
                            success,
                            network_fee_account: self.arb_ctx.network_fee_account,
                            infra_fee_account: self.arb_ctx.infra_fee_account,
                            min_base_fee: self.arb_ctx.min_base_fee,
                            arbos_version: self.arb_ctx.arbos_version,
                            arbos60_refund_cost,
                            block_base_fee: self.arb_ctx.basefee,
                        },
                        |addr, amount| {
                            // SAFETY: see `Storage::state_mut()` invariant.
                            unsafe {
                                apply_burn_to_state(
                                    burn_storage.state_mut(),
                                    &mut *overlay_ptr,
                                    addr,
                                    amount,
                                );
                                (*touched_ptr).insert(addr);
                            }
                        },
                        |from, to, amount| {
                            // SAFETY: see `Storage::state_mut()` invariant.
                            unsafe {
                                let state = transfer_storage.state_mut();
                                if amount.is_zero() && arbos_ver < ARBOS_VERSION_STYLUS {
                                    create_zombie_if_deleted(
                                        state,
                                        &mut *overlay_ptr,
                                        from,
                                        &*finalise_ptr,
                                        &mut *zombie_ptr,
                                        &mut *touched_ptr,
                                    );
                                }
                                // end_tx_retryable distributes refunds via refund_with_pool,
                                // which already discards typed errors. Mirror that pattern
                                // here so a hypothetical shortfall does not surface as Err
                                // and short-circuit downstream bookkeeping.
                                let _ = apply_balance_op(
                                    state,
                                    &mut *overlay_ptr,
                                    Some(&from),
                                    Some(&to),
                                    amount,
                                );
                                // Go's SubBalance(from, nonzero) creates a non-zombie
                                // balanceChange entry, breaking zombie protection.
                                if !amount.is_zero() {
                                    (*zombie_ptr).remove(&from);
                                }
                                // Go's AddBalance(to, _) dirts `to`, breaking zombie.
                                (*zombie_ptr).remove(&to);
                                (*touched_ptr).insert(from);
                                (*touched_ptr).insert(to);
                            }
                            Ok(())
                        },
                    )
                });

                if let Some(ref result) = result {
                    if result.should_delete_retryable {
                        // SAFETY: see `Storage::state_mut()` invariant.
                        let state_ref = unsafe { arb_state_retry.backing_storage.state_mut() };
                        let _ = arb_state_retry.retryable_state.delete_retryable(
                            state_ref,
                            retry_ctx.ticket_id,
                            |from, to, amount| {
                                // SAFETY: see `Storage::state_mut()` invariant.
                                unsafe {
                                    let state = delete_transfer_storage.state_mut();
                                    if amount.is_zero() && arbos_ver < ARBOS_VERSION_STYLUS {
                                        create_zombie_if_deleted(
                                            state,
                                            &mut *overlay_ptr,
                                            from,
                                            &*finalise_ptr,
                                            &mut *zombie_ptr,
                                            &mut *touched_ptr,
                                        );
                                    }
                                    // delete_retryable propagates this closure's error
                                    // via `?` and would skip clearing ticket fields on
                                    // shortfall. The escrow holds the retryable's full
                                    // callvalue by construction, so this never errors in
                                    // practice; swallow the typed error to preserve the
                                    // historic "always-clear" behavior.
                                    let _ = apply_balance_op(
                                        state,
                                        &mut *overlay_ptr,
                                        Some(&from),
                                        Some(&to),
                                        amount,
                                    );
                                    if !amount.is_zero() {
                                        (*zombie_ptr).remove(&from);
                                    }
                                    (*zombie_ptr).remove(&to);
                                    (*touched_ptr).insert(from);
                                    (*touched_ptr).insert(to);
                                }
                                Ok(())
                            },
                            |addr| {
                                // SAFETY: see `Storage::state_mut()` invariant.
                                unsafe { get_balance(delete_balance_storage.state_mut(), addr) }
                            },
                        );
                    } else if result.should_return_value_to_escrow {
                        // Failed retry: return call value to escrow.
                        // SAFETY: see `Storage::state_mut()` invariant.
                        unsafe {
                            let state = escrow_storage.state_mut();
                            if retry_ctx.call_value.is_zero() && arbos_ver < ARBOS_VERSION_STYLUS {
                                create_zombie_if_deleted(
                                    state,
                                    &mut *overlay_ptr,
                                    pending.sender,
                                    &*finalise_ptr,
                                    &mut *zombie_ptr,
                                    &mut *touched_ptr,
                                );
                            }
                            let _ = arb_util::transfer_balance(
                                Some(&pending.sender),
                                Some(&result.escrow_address),
                                retry_ctx.call_value,
                                |f, t, a| {
                                    apply_balance_op(
                                        escrow_storage.state_mut(),
                                        &mut *overlay_ptr,
                                        f,
                                        t,
                                        a,
                                    )
                                },
                            );
                            // Go's SubBalance(sender, nonzero) breaks zombie on sender.
                            if !retry_ctx.call_value.is_zero() {
                                (*zombie_ptr).remove(&pending.sender);
                            }
                            // Go's AddBalance(escrow, _) breaks zombie on escrow.
                            (*zombie_ptr).remove(&result.escrow_address);
                            (*touched_ptr).insert(pending.sender);
                            (*touched_ptr).insert(result.escrow_address);
                        }
                    }

                    // SAFETY: see `Storage::state_mut()` invariant.
                    let state_ref = unsafe { arb_state_retry.backing_storage.state_mut() };
                    arb_state_retry
                        .l2_pricing_state
                        .grow_backlog(state_ref, result.compute_gas_for_backlog)
                        .map_err(BlockExecutionError::other)?;
                    if let Ok(b) = arb_state_retry.l2_pricing_state.gas_backlog(state_ref) {
                        self.precompile_ctx.block.set_current_gas_backlog(b);
                    }
                }
            } else if matches!(
                pending.arb_tx_type,
                None | Some(ArbTxType::ArbitrumLegacyTx)
                    | Some(ArbTxType::ArbitrumUnsignedTx)
                    | Some(ArbTxType::ArbitrumContractTx)
            ) {
                // Normal tx fee distribution: standard EOA-signed txs, plus
                // UnsignedTx/ContractTx (L1->L2 messages that pass through normal
                // EVM gas charging). Poster cost is zero for the latter two.
                let gas_left = pending.tx_gas_limit.saturating_sub(gas_used_total);

                let fee_dist = self.arb_hooks.as_ref().map(|hooks| {
                    hooks.compute_end_tx_fees(&EndTxContext {
                        sender: pending.sender,
                        gas_left,
                        gas_used: gas_used_total,
                        gas_price: self.arb_ctx.basefee,
                        base_fee: self.arb_ctx.basefee,
                        tx_type: pending.arb_tx_type.unwrap_or(ArbTxType::ArbitrumLegacyTx),
                        success,
                        refund_to: pending.sender,
                    })
                });

                if let Some(ref dist) = fee_dist {
                    {
                        let overlay = &mut self.state_overlay;
                        let db: &mut State<DB> = self.inner.evm_mut().db_mut();
                        apply_fee_distribution(db, overlay, dist, None);
                    }
                    // Skip the network-fee touch when compute cost is 0
                    // (avoids a no-op EIP-161 touch).
                    if !dist.network_fee_amount.is_zero() {
                        self.touched_accounts.insert(dist.network_fee_account);
                    }
                    self.touched_accounts.insert(dist.infra_fee_account);
                    self.touched_accounts.insert(dist.poster_fee_destination);

                    let arbos_version_active = self.arb_ctx.arbos_version;
                    let basefee_active = self.arb_ctx.basefee;
                    let arbos60_refund_gas = pending.arbos60_refund_gas;
                    let gas_price_positive_active = pending.gas_price_positive;

                    let (refund_done, new_backlog) = {
                        let db: &mut State<DB> = self.inner.evm_mut().db_mut();
                        let arb_state_post = ArbosState::open(db, SystemBurner::new(None, false))
                            .map_err(BlockExecutionError::other)?;
                        // SAFETY: see `Storage::state_mut()` invariant. Cloned
                        // so the inner `transfer_balance` closure can
                        // re-materialise the state borrow alongside the outer
                        // accessor calls.
                        let refund_storage = arb_state_post.backing_storage.clone();
                        let overlay_ptr = &mut self.state_overlay as *mut StateOverlay;

                        let mut refund_done = false;
                        if arbos_version_active == ARBOS_VERSION_60 {
                            let total_cost =
                                basefee_active.saturating_mul(U256::from(gas_used_total));
                            // SAFETY: see `Storage::state_mut()` invariant.
                            let state_ref = unsafe { arb_state_post.backing_storage.state_mut() };
                            let refund_cost = arb_state_post
                                .l2_pricing_state
                                .arbos60_refund_cost(state_ref, arbos60_refund_gas)
                                .unwrap_or(total_cost);
                            if total_cost > refund_cost {
                                let refund_amount = total_cost.saturating_sub(refund_cost);
                                let _ = arb_util::transfer_balance(
                                    Some(&dist.network_fee_account),
                                    Some(&pending.sender),
                                    refund_amount,
                                    |f, t, a| {
                                        // SAFETY: see `Storage::state_mut()` invariant.
                                        unsafe {
                                            apply_balance_op(
                                                refund_storage.state_mut(),
                                                &mut *overlay_ptr,
                                                f,
                                                t,
                                                a,
                                            )
                                        }
                                    },
                                );
                                refund_done = true;
                            }
                        }

                        let mut new_backlog: Option<u64> = None;
                        if gas_price_positive_active {
                            // SAFETY: see `Storage::state_mut()` invariant.
                            let state_ref = unsafe { arb_state_post.backing_storage.state_mut() };
                            arb_state_post
                                .l2_pricing_state
                                .grow_backlog(state_ref, dist.compute_gas_for_backlog)
                                .map_err(BlockExecutionError::other)?;
                            new_backlog =
                                arb_state_post.l2_pricing_state.gas_backlog(state_ref).ok();
                        }
                        if !dist.l1_fees_to_add.is_zero() {
                            // SAFETY: see `Storage::state_mut()` invariant.
                            let state_ref = unsafe { arb_state_post.backing_storage.state_mut() };
                            let _ = arb_state_post
                                .l1_pricing_state
                                .add_to_l1_fees_available(state_ref, dist.l1_fees_to_add);
                        }

                        (refund_done, new_backlog)
                    };

                    if refund_done {
                        self.touched_accounts.insert(dist.network_fee_account);
                        self.touched_accounts.insert(pending.sender);
                    }
                    if let Some(b) = new_backlog {
                        self.precompile_ctx.block.set_current_gas_backlog(b);
                    }
                }
            }

            // `charge` gates internally too; gating here skips the decode (and
            // its warn) pre-FixRedeemGas, matching Go.
            let scheduled_retry_gas: Vec<u64> =
                if self.arb_ctx.arbos_version >= ARBOS_VERSION_FIX_REDEEM_GAS {
                    self.arb_hooks
                        .iter()
                        .flat_map(|hooks| &hooks.tx_proc.scheduled_txs)
                        .filter_map(|scheduled| decode_retry_tx(scheduled))
                        .map(|retry| retry.gas)
                        .collect()
                } else {
                    Vec::new()
                };

            // Track user txs for the ArbOS < 50 first-tx bypass.
            let is_user_tx = is_user_tx_type(pending.arb_tx_type);

            // Block gas rate limiting: deduct compute gas from block budget.
            self.compute_budget.charge(
                self.arb_ctx.arbos_version,
                gas_used_total,
                pending.poster_gas,
                &scheduled_retry_gas,
                is_user_tx,
            );

            let _ = is_retry; // suppress unused warning
        }

        // The committed tx's scheduled retries join the back of the block-scoped queue
        if let Some(hooks) = self.arb_hooks.as_mut() {
            self.redeem_queue
                .extend(hooks.tx_proc.scheduled_txs.drain(..));
        }

        self.precompile_ctx.reset_tx();

        // Per-tx Finalise: delete empty accounts from cache.
        // Only iterates touched accounts (matching Go's journal.dirties).
        // Accounts merely loaded (e.g. balance check) are not considered.
        //
        // Go's Finalise protects zombie accounts: an account is zombie-protected
        // if ALL its journal dirty entries are createZombieChange entries.
        // Our zombie_accounts set approximates this — if a zombie is subsequently
        // dirtied by a non-zero transfer, it's removed from zombie_accounts
        // (matching Go's dirtyCount > zombieEntries check).
        {
            let keccak_empty = alloy_primitives::B256::from(alloy_primitives::keccak256([]));
            let overlay = &mut self.state_overlay;
            let db: &mut State<DB> = self.inner.evm_mut().db_mut();
            let to_remove: Vec<Address> = self
                .touched_accounts
                .drain()
                .filter(|addr| {
                    // Zombie accounts must be preserved even if empty.
                    if self.zombie_accounts.contains(addr) {
                        return false;
                    }
                    if let Some(cached) = db.cache.accounts.get(addr)
                        && let Some(ref acct) = cached.account
                    {
                        let is_empty = acct.info.nonce == 0
                            && acct.info.balance.is_zero()
                            && acct.info.code_hash == keccak_empty;
                        return is_empty;
                    }
                    false
                })
                .collect();

            // Mark deleted accounts non-existent in the cache instead of
            // removing them. Removing the entry would let the next same-block
            // access reload stale data from the database (the Entry::Vacant
            // path in load_cache_account). Keeping account=None with a
            // non-existent status leaves a self-consistent entry, so both
            // later accesses and any revert baseline captured from it see a
            // genuinely absent account.
            for addr in &to_remove {
                overlay.record_pre_touch(db, *addr);
                if let Some(cached) = db.cache.accounts.get_mut(addr) {
                    cached.account = None;
                    cached.status = revm_database::AccountStatus::LoadedNotExisting;
                }
            }
            self.finalise_deleted.extend(to_remove);
        }

        {
            let overlay = &mut self.state_overlay;
            let db: &mut State<DB> = self.inner.evm_mut().db_mut();
            overlay.drain_and_apply(db, &self.zombie_accounts);
        }

        Ok(gas_output)
    }
}

// ---------------------------------------------------------------------------
// Helpers
// ---------------------------------------------------------------------------

/// Builds the gas accounting for a synthetic (non-EVM) execution result.
fn synthetic_result_gas(gas_used: u64) -> revm::context::result::ResultGas {
    revm::context::result::ResultGas::default().with_total_gas_spent(gas_used)
}

/// Adjust gas_used in an `ExecutionResult` by adding extra gas.
///
/// Used to account for poster gas (L1 data cost) which is deducted before
/// EVM execution but must be reflected in the receipt's gas_used.
fn adjust_result_gas_used<H>(result: &mut ExecutionResult<H>, extra_gas: u64) {
    match result {
        ExecutionResult::Success { gas, .. }
        | ExecutionResult::Revert { gas, .. }
        | ExecutionResult::Halt { gas, .. } => {
            gas.set_total_gas_spent(gas.total_gas_spent().saturating_add(extra_gas))
        }
    }
}

/// Apply an unconditional AddBalance to the EVM state.
fn apply_mint_to_state<DB: Database>(
    state: &mut State<DB>,
    overlay: &mut StateOverlay,
    address: Address,
    amount: U256,
) {
    if amount.is_zero() {
        return;
    }
    overlay.record_pre_touch(state, address);
    if let Some(cache_acct) = state.cache.accounts.get_mut(&address) {
        if let Some(ref mut acct) = cache_acct.account {
            acct.info.balance = acct.info.balance.saturating_add(amount);
        } else {
            cache_acct.account = Some(revm_database::states::plain_account::PlainAccount {
                info: revm_state::AccountInfo {
                    balance: amount,
                    ..Default::default()
                },
                storage: Default::default(),
            });
        }
    }
}

/// Materialise an account as present-empty if it does not yet exist (an EIP-161
/// zero-value touch). The per-tx Finalise then destructs the empty result and
/// records it in `finalise_deleted`, so a later zero-value transfer can
/// resurrect it via `create_zombie_if_deleted`.
fn materialise_empty<DB: Database>(
    state: &mut State<DB>,
    overlay: &mut StateOverlay,
    addr: Address,
    touched: &mut rustc_hash::FxHashSet<Address>,
) {
    overlay.record_pre_touch(state, addr);
    let _ = state.load_cache_account(addr);
    if let Some(cached) = state.cache.accounts.get_mut(&addr)
        && cached.account.is_none()
    {
        cached.account = Some(revm_database::states::plain_account::PlainAccount {
            info: revm_state::AccountInfo::default(),
            storage: Default::default(),
        });
        cached.status = revm_database::AccountStatus::InMemoryChange;
    }
    touched.insert(addr);
}

/// Apply an unconditional SubBalance to the EVM state.
fn apply_burn_to_state<DB: Database>(
    state: &mut State<DB>,
    overlay: &mut StateOverlay,
    address: Address,
    amount: U256,
) {
    if amount.is_zero() {
        return;
    }
    overlay.record_pre_touch(state, address);
    if let Some(cache_acct) = state.cache.accounts.get_mut(&address)
        && let Some(ref mut acct) = cache_acct.account
    {
        acct.info.balance = acct.info.balance.saturating_sub(amount);
    }
}

/// Backing state mutation for the typed transfer callback.
///
/// Maps the `(from, to, amount)` triple to a concrete state mutation:
///   - `(Some(from), Some(to))` — transfer with balance check; returns
///     `BalanceError::InsufficientBalance` when `from` cannot cover `amount`.
///   - `(Some(from), None)` — unconditional burn (saturating, matches Go).
///   - `(None, Some(to))` — unconditional mint.
fn apply_balance_op<DB: Database>(
    state: &mut State<DB>,
    overlay: &mut StateOverlay,
    from: Option<&Address>,
    to: Option<&Address>,
    amount: U256,
) -> Result<(), BalanceError> {
    if amount.is_zero() {
        return Ok(());
    }
    match (from, to) {
        (Some(from_addr), Some(to_addr)) => {
            let available = get_balance(state, *from_addr);
            if available < amount {
                return Err(BalanceError::InsufficientBalance {
                    account: *from_addr,
                    available,
                    requested: amount,
                });
            }
            apply_burn_to_state(state, overlay, *from_addr, amount);
            apply_mint_to_state(state, overlay, *to_addr, amount);
        }
        (Some(from_addr), None) => {
            apply_burn_to_state(state, overlay, *from_addr, amount);
        }
        (None, Some(to_addr)) => {
            apply_mint_to_state(state, overlay, *to_addr, amount);
        }
        (None, None) => {}
    }
    Ok(())
}

/// Net balance change across all accounts in the state's pending transitions; `None` without
/// transition tracking.
fn state_balance_delta<DB: Database>(state: &State<DB>) -> Option<I512> {
    let balance = |info: &Option<revm_state::AccountInfo>| {
        to_i512(info.as_ref().map_or(U256::ZERO, |i| i.balance))
    };
    let delta = state
        .transition_state
        .as_ref()?
        .transitions
        .values()
        .fold(I512::ZERO, |acc, t| {
            acc.saturating_add(balance(&t.info))
                .saturating_sub(balance(&t.previous_info))
        });
    Some(delta)
}

/// Increment the nonce of an account.
fn increment_nonce<DB: Database>(
    state: &mut State<DB>,
    overlay: &mut StateOverlay,
    address: Address,
) {
    overlay.record_pre_touch(state, address);
    if let Some(cache_acct) = state.cache.accounts.get_mut(&address)
        && let Some(ref mut acct) = cache_acct.account
    {
        acct.info.nonce += 1;
    }
}

/// Read the balance of an account in the EVM state.
fn get_balance<DB: Database>(state: &mut State<DB>, address: Address) -> U256 {
    match revm::Database::basic(state, address) {
        Ok(Some(info)) => info.balance,
        _ => U256::ZERO,
    }
}

/// Re-create an empty account that was deleted by per-tx Finalise.
/// Matches Go's `CreateZombieIfDeleted`: if `addr` was removed by Finalise
/// (present in `finalise_deleted`) and no longer in cache, create a zombie.
/// Go calls this for `from` in TransferBalance when amount == 0 and
/// ArbOS version < Stylus.
fn create_zombie_if_deleted<DB: Database>(
    state: &mut State<DB>,
    overlay: &mut StateOverlay,
    addr: Address,
    finalise_deleted: &rustc_hash::FxHashSet<Address>,
    zombie_accounts: &mut rustc_hash::FxHashSet<Address>,
    touched_accounts: &mut rustc_hash::FxHashSet<Address>,
) {
    overlay.record_pre_touch(state, addr);
    let account_missing = state
        .cache
        .accounts
        .get(&addr)
        .is_none_or(|c| c.account.is_none());
    if account_missing && finalise_deleted.contains(&addr) {
        if let Some(cached) = state.cache.accounts.get_mut(&addr) {
            cached.account = Some(revm_database::states::plain_account::PlainAccount {
                info: revm_state::AccountInfo::default(),
                storage: Default::default(),
            });
            cached.status = revm_database::AccountStatus::InMemoryChange;
        }
        zombie_accounts.insert(addr);
        touched_accounts.insert(addr);
    }
}

/// Apply a computed fee distribution to the EVM state.
fn apply_fee_distribution<DB: Database>(
    state: &mut State<DB>,
    overlay: &mut StateOverlay,
    dist: &EndTxFeeDistribution,
    l1_pricing: Option<&l1_pricing::L1PricingState<DB>>,
) {
    // Skip the 0-value mint to avoid an EIP-161 touch on the network
    // fee account.
    if !dist.network_fee_amount.is_zero() {
        let _ = arb_util::mint_balance(
            &dist.network_fee_account,
            dist.network_fee_amount,
            |f, t, a| apply_balance_op(state, overlay, f, t, a),
        );
    }
    let _ = arb_util::mint_balance(&dist.infra_fee_account, dist.infra_fee_amount, |f, t, a| {
        apply_balance_op(state, overlay, f, t, a)
    });
    let _ = arb_util::mint_balance(
        &dist.poster_fee_destination,
        dist.poster_fee_amount,
        |f, t, a| apply_balance_op(state, overlay, f, t, a),
    );

    if !dist.l1_fees_to_add.is_zero()
        && let Some(l1_state) = l1_pricing
    {
        let _ = l1_state.add_to_l1_fees_available(state, dist.l1_fees_to_add);
    }

    tracing::trace!(
        target: "arb::executor",
        network_fee = %dist.network_fee_amount,
        infra_fee = %dist.infra_fee_amount,
        poster_fee = %dist.poster_fee_amount,
        poster_dest = %dist.poster_fee_destination,
        l1_fees_added = %dist.l1_fees_to_add,
        backlog_gas = dist.compute_gas_for_backlog,
        "applied fee distribution"
    );
}

/// EIP-7623 calldata floor: `TxGas + tokens * floor cost`, where each non-zero
/// data byte is four tokens and each zero byte one. Applied only when the
/// calldata-price increase feature is enabled.
fn tx_floor_data_gas(tx: &impl Transaction) -> u64 {
    const TX_TOKEN_PER_NONZERO_BYTE: u64 = 4;
    const TX_COST_FLOOR_PER_TOKEN: u64 = 10;
    let data = tx.input();
    let zero = data.iter().filter(|&&b| b == 0).count() as u64;
    let nonzero = (data.len() as u64).saturating_sub(zero);
    let tokens = nonzero
        .saturating_mul(TX_TOKEN_PER_NONZERO_BYTE)
        .saturating_add(zero);
    TX_MIN_GAS.saturating_add(tokens.saturating_mul(TX_COST_FLOOR_PER_TOKEN))
}

/// The `extra_data` an executing block carries: the parent's first 32 bytes, zero-padded
/// or truncated to fit, then `delayed_messages_read`.
pub fn encode_extra_fields(parent_extra_data: &[u8], delayed_messages_read: u64) -> Bytes {
    const PARENT_BYTES: usize = 32;

    let mut extra = [0u8; PARENT_BYTES + 8];
    let copied = parent_extra_data.len().min(PARENT_BYTES);
    extra[..copied].copy_from_slice(&parent_extra_data[..copied]);
    extra[PARENT_BYTES..].copy_from_slice(&delayed_messages_read.to_be_bytes());
    Bytes::copy_from_slice(&extra)
}

/// Decode delayed_messages_read (bytes 32-39) and L2 block number (bytes 40-47)
/// from the extra_data field passed through EthBlockExecutionCtx.
fn decode_extra_fields(extra_bytes: &[u8]) -> (u64, u64) {
    let delayed = if extra_bytes.len() >= 40 {
        let mut buf = [0u8; 8];
        buf.copy_from_slice(&extra_bytes[32..40]);
        u64::from_be_bytes(buf)
    } else {
        0
    };
    let l2_block = if extra_bytes.len() >= 48 {
        let mut buf = [0u8; 8];
        buf.copy_from_slice(&extra_bytes[40..48]);
        u64::from_be_bytes(buf)
    } else {
        0
    };
    (delayed, l2_block)
}

/// EIP-2935: Store the parent block hash in the history storage contract.
///
/// For Arbitrum, uses L2 block numbers and a buffer size of 393168 blocks.
fn process_parent_block_hash<DB: Database>(
    state: &mut State<DB>,
    l2_block_number: u64,
    prev_hash: B256,
) {
    use arb_primitives::arbos_versions::HISTORY_STORAGE_ADDRESS;

    /// Arbitrum EIP-2935 buffer size (matching the Arbitrum history storage contract).
    const HISTORY_SERVE_WINDOW: u64 = 393168;

    if l2_block_number == 0 {
        return;
    }

    let slot = U256::from((l2_block_number - 1) % HISTORY_SERVE_WINDOW);
    let value = U256::from_be_slice(prev_hash.as_slice());

    arb_storage::write_storage_at(state, HISTORY_STORAGE_ADDRESS, slot, value)
        .expect("HISTORY_STORAGE write must succeed: in-memory state writes are infallible");
}

/// Go's `isUserTx`: everything the sequencing hooks hand over except the internal tx.
/// Retries never come from the hooks, only from the block's redeem queue.
fn is_user_tx_type(arb_tx_type: Option<ArbTxType>) -> bool {
    !matches!(
        arb_tx_type,
        Some(ArbTxType::ArbitrumInternalTx) | Some(ArbTxType::ArbitrumRetryTx)
    )
}

/// The encoded format is `[type_byte][RLP(ArbRetryTx)]`.
fn decode_retry_tx(encoded: &[u8]) -> Option<arb_alloy_consensus::tx::ArbRetryTx> {
    if encoded.is_empty() {
        return None;
    }
    if encoded[0] != ArbTxType::ArbitrumRetryTx.as_u8() {
        tracing::warn!(
            target: "arb::executor",
            tx_type = encoded[0],
            "unexpected scheduled tx type"
        );
        return None;
    }
    let rlp_data = &encoded[1..];
    let retry =
        <arb_alloy_consensus::tx::ArbRetryTx as alloy_rlp::Decodable>::decode(&mut &rlp_data[..])
            .ok()?;
    Some(retry)
}

#[cfg(test)]
mod tests {
    use std::{collections::HashMap, sync::Arc};

    use alloy_consensus::transaction::{Recovered, SignerRecoverable};
    use alloy_eips::{Decodable2718, eip7702::constants::EIP7702_DELEGATION_DESIGNATOR};
    use alloy_evm::{
        EvmFactory,
        block::{BlockExecutor, BlockExecutorFactory},
        eth::EthBlockExecutionCtx,
    };
    use alloy_primitives::{Address, B256, Bytes, KECCAK256_EMPTY, U256, address, hex};
    use arb_context::BlockCtx;
    use arb_primitives::ArbTransactionSigned;
    use arb_test_utils::{ArbosHarness, EmptyDb};
    use arbos::{arbos_state::ArbosState, burn::SystemBurner, l1_pricing::BATCH_POSTER_ADDRESS};
    use reth_chainspec::ChainSpec;
    use reth_evm::{ConfigureEvm, EvmEnv};
    use revm::{
        context::{BlockEnv, CfgEnv},
        database::{PlainAccount, State, states::account_status::AccountStatus},
        primitives::hardfork::SpecId,
        state::{AccountInfo, Bytecode},
    };

    use super::{TryCommitTransaction, populate_l2_block_hash_window};
    use crate::config::ArbEvmConfig;

    // Arb1 block 388206428, where nitro-reth diverged from nitro-geth.
    const ARB1_CHAIN_ID: u64 = 42161;
    const BLOCK_388206428_BASE_FEE: u64 = 0x33e3a548;
    const BLOCK_388206428_TIMESTAMP: u64 = 0x68e98e1b;
    const BLOCK_388206428_L1_PRICE_PER_UNIT: u64 = 1_607_315_134;
    const SENDER: Address = address!("c702a2e4848466346c7ca61ef5cc77c0ccba2261");
    const SENDER_BALANCE: u64 = 3_489_568_756_880_831;
    const DELEGATE: Address = address!("63c0c19a282a1b52b07dd5a65b58948a07dae32b");
    const CALL_TARGET: Address = address!("9dda6ef3d919c9bc8885d5560999a3640431e8e6");
    const CANONICAL_GAS_USED: u64 = 71_115;
    const CANONICAL_GAS_USED_FOR_L1: u64 = 17_813;
    const TX_RAW: &str =
        include_str!("../../arb-spec-tests/fixtures/regression/arb1_388206428/tx_raw.hex");
    const DELEGATE_CODE: &str =
        include_str!("../../arb-spec-tests/fixtures/regression/arb1_388206428/delegate_code.hex");
    const CALL_TARGET_CODE: &str = include_str!(
        "../../arb-spec-tests/fixtures/regression/arb1_388206428/call_target_code.hex"
    );

    fn seed_account(
        state: &mut State<EmptyDb>,
        address: Address,
        balance: U256,
        nonce: u64,
        code: Option<&str>,
    ) {
        let bytecode = code.map(|code| {
            Bytecode::new_raw(Bytes::from(hex::decode(code.trim()).expect("hex code")))
        });
        state.load_cache_account(address).expect("load account");
        let cached = state
            .cache
            .accounts
            .get_mut(&address)
            .expect("cached account");
        cached.account = Some(PlainAccount {
            info: AccountInfo {
                balance,
                nonce,
                code_hash: bytecode
                    .as_ref()
                    .map_or(KECCAK256_EMPTY, Bytecode::hash_slow),
                code: bytecode,
                account_id: None,
            },
            storage: Default::default(),
        });
        cached.status = AccountStatus::InMemoryChange;
    }

    #[test]
    fn fills_window_from_parent_and_lookup() {
        let block = BlockCtx::new(60, 0, 0, 1000, false);
        let parent_hash = B256::repeat_byte(0xfe);
        let mut db: HashMap<u64, B256> = (744..=998)
            .map(|n| (n, B256::from(U256::from(n))))
            .collect();
        populate_l2_block_hash_window(&block, 1000, parent_hash, |n| db.remove(&n));

        assert_eq!(block.cached_l2_block_hash(999), Some(parent_hash));
        assert_eq!(
            block.cached_l2_block_hash(998),
            Some(B256::from(U256::from(998u64)))
        );
        assert_eq!(
            block.cached_l2_block_hash(744),
            Some(B256::from(U256::from(744u64)))
        );
        assert_eq!(block.cached_l2_block_hash(743), None);
    }

    #[test]
    fn keeps_chunk_internal_and_stops_at_gap() {
        let block = BlockCtx::new(60, 0, 0, 1000, false);
        populate_l2_block_hash_window(&block, 1000, B256::repeat_byte(0xfe), |n| {
            (n == 997).then(|| B256::repeat_byte(0x97))
        });
        assert_eq!(
            block.cached_l2_block_hash(999),
            Some(B256::repeat_byte(0xfe))
        );
        assert_eq!(block.cached_l2_block_hash(998), None);
        assert_eq!(block.cached_l2_block_hash(997), None);
    }

    #[test]
    fn arb1_block_388206428_delegated_sender_cannot_spend_the_unpaid_gas() {
        let mut harness = ArbosHarness::new()
            .with_arbos_version(40)
            .with_chain_id(ARB1_CHAIN_ID)
            .with_l1_initial_base_fee(U256::from(BLOCK_388206428_L1_PRICE_PER_UNIT))
            .initialize();
        let state = harness.state();
        {
            let arb_state =
                ArbosState::open(state, SystemBurner::new(None, false)).expect("open arbos state");
            let mut backend = arb_state.backing_storage.clone();
            arb_state
                .l2_pricing_state
                .set_base_fee_wei(&mut backend, U256::from(BLOCK_388206428_BASE_FEE))
                .expect("set base fee");
        }
        seed_account(state, SENDER, U256::from(SENDER_BALANCE), 4, None);
        seed_account(
            state,
            DELEGATE,
            U256::from(1_000_000_000_000_000u64),
            1,
            Some(DELEGATE_CODE),
        );
        seed_account(state, CALL_TARGET, U256::ZERO, 2, Some(CALL_TARGET_CODE));

        let config = ArbEvmConfig::new(Arc::new(ChainSpec::default()));
        let mut environment = EvmEnv {
            cfg_env: CfgEnv::default(),
            block_env: BlockEnv::default(),
        };
        environment.cfg_env.chain_id = ARB1_CHAIN_ID;
        environment.cfg_env.disable_base_fee = true;
        environment.cfg_env.spec = SpecId::PRAGUE;
        environment.block_env.number = U256::from(388_206_428u64);
        environment.block_env.timestamp = U256::from(BLOCK_388206428_TIMESTAMP);
        environment.block_env.basefee = BLOCK_388206428_BASE_FEE;
        environment.block_env.gas_limit = 30_000_000;
        environment.block_env.beneficiary = BATCH_POSTER_ADDRESS;
        environment.block_env.prevrandao = Some(B256::ZERO);

        let evm = config
            .block_executor_factory()
            .evm_factory()
            .create_evm(harness.state(), environment);
        let mut executor = config.block_executor_factory().create_arb_executor(
            evm,
            EthBlockExecutionCtx {
                tx_count_hint: Some(1),
                parent_hash: B256::ZERO,
                parent_beacon_block_root: None,
                ommers: &[],
                withdrawals: None,
                slot_number: None,
                extra_data: vec![0u8; 32].into(),
            },
            ARB1_CHAIN_ID,
        );
        executor
            .apply_pre_execution_changes()
            .expect("pre-execution changes");

        let transaction = ArbTransactionSigned::decode_2718(
            &mut hex::decode(TX_RAW.trim())
                .expect("hex transaction")
                .as_slice(),
        )
        .expect("decode transaction");
        let sender = transaction.recover_signer().expect("recover sender");
        assert_eq!(sender, SENDER);
        let output = executor
            .execute_transaction_without_commit(Recovered::new_unchecked(transaction, sender))
            .expect("execute transaction");
        let success = output.result.result.is_success();
        let gas_used = output.result.result.tx_gas_used();
        executor
            .try_commit_transaction(output)
            .expect("commit transaction");
        let gas_used_for_l1 = executor.gas_used_for_l1[0];
        executor.finish().expect("finish block");

        assert!(!success, "the transfer must fail as on the canonical chain");
        assert_eq!(gas_used_for_l1, CANONICAL_GAS_USED_FOR_L1);
        assert_eq!(gas_used, CANONICAL_GAS_USED);
        let sender_account = harness
            .state()
            .cache
            .accounts
            .get(&SENDER)
            .and_then(|cached| cached.account.as_ref())
            .expect("sender account");
        assert_eq!(
            sender_account.info.balance,
            U256::from(SENDER_BALANCE)
                - U256::from(CANONICAL_GAS_USED) * U256::from(BLOCK_388206428_BASE_FEE)
        );
        assert_eq!(sender_account.info.nonce, 6);
        let mut delegation = EIP7702_DELEGATION_DESIGNATOR.to_vec();
        delegation.extend_from_slice(DELEGATE.as_slice());
        assert_eq!(
            sender_account
                .info
                .code
                .as_ref()
                .map(Bytecode::original_bytes),
            Some(Bytes::from(delegation))
        );
    }
}
