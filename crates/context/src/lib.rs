// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
//! Per-block and per-tx context threaded into Arbitrum precompile handlers.

use std::{
    collections::HashMap,
    sync::{
        Arc, OnceLock,
        atomic::{AtomicBool, AtomicUsize},
    },
};

use alloy_primitives::{Address, B256, U256};
use arb_storage::{Detached, SystemStateBackend};
use arbos::{
    arbos_state::{ArbosState, ArbosStateError, arbos_from_input_system},
    burn::SystemBurner,
};
use parking_lot::Mutex;
use revm::primitives::eip170::MAX_CODE_SIZE;

/// LRU of the Stylus programs initialized earlier in the block, so a repeat call
/// pays the cheaper cached init cost.
#[derive(Debug, Default)]
pub struct RecentWasms {
    entries: Vec<B256>,
    capacity: Option<usize>,
}

impl RecentWasms {
    pub fn reset(&mut self) {
        self.entries.clear();
        self.capacity = None;
    }

    /// Insert a hash, sizing the cache to `retain` entries if this is the block's
    /// first insert. Returns `true` if it was already present.
    pub fn insert(&mut self, hash: B256, retain: usize) -> bool {
        let capacity = *self.capacity.get_or_insert(retain.max(1));
        let was_present = if let Some(pos) = self.entries.iter().position(|h| *h == hash) {
            self.entries.remove(pos);
            true
        } else {
            false
        };
        self.entries.push(hash);
        if self.entries.len() > capacity {
            self.entries.remove(0);
        }
        was_present
    }
}

/// Caches shared across blocks via an `Arc` clone into each [`BlockCtx`].
#[derive(Debug, Default)]
pub struct ChainCaches {
    pub l1_block_numbers: Mutex<HashMap<u64, u64>>,
    pub l2_block_hashes: Mutex<HashMap<u64, B256>>,
}

/// Per-block parameters populated once at block start.
pub struct BlockCtx {
    pub arbos_version: u64,
    pub block_timestamp: u64,
    /// L1 block number observed by the EVM `NUMBER` opcode and precompiles
    /// that surface the recorded L1 height.
    pub l1_block_number_for_evm: u64,
    pub l2_block_number: u64,
    pub allow_debug_precompiles: bool,
    pub code_size_limit: usize,
    /// The block header's base fee, kept when `eth_call` lowers the EVM base fee to zero.
    pub header_base_fee: u64,
    /// Set by an owner setter when a transaction changes a per-tx state
    /// parameter (fee collectors, minimum base fee, brotli level, calldata
    /// pricing); the executor refreshes its cached values after the transaction.
    pub state_params_dirty: AtomicBool,
    pub chain_caches: Arc<ChainCaches>,
    pub recent_wasms: Mutex<RecentWasms>,
    /// Per-block descriptor cache for the detached [`ArbosState`].
    arbos_state: OnceLock<Result<ArbosState<'static, Detached, SystemBurner>, ArbosStateError>>,
}

impl Default for BlockCtx {
    fn default() -> Self {
        Self::new_with_caches(
            0,
            0,
            0,
            0,
            false,
            MAX_CODE_SIZE,
            Arc::new(ChainCaches::default()),
        )
    }
}

impl std::fmt::Debug for BlockCtx {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        f.debug_struct("BlockCtx")
            .field("arbos_version", &self.arbos_version)
            .field("block_timestamp", &self.block_timestamp)
            .field("l1_block_number_for_evm", &self.l1_block_number_for_evm)
            .field("l2_block_number", &self.l2_block_number)
            .field("allow_debug_precompiles", &self.allow_debug_precompiles)
            .field("header_base_fee", &self.header_base_fee)
            .field("chain_caches", &self.chain_caches)
            .field("recent_wasms", &self.recent_wasms)
            .field("arbos_state_cached", &self.arbos_state.get().is_some())
            .finish()
    }
}

impl BlockCtx {
    pub fn new(
        arbos_version: u64,
        block_timestamp: u64,
        l1_block_number_for_evm: u64,
        l2_block_number: u64,
        allow_debug_precompiles: bool,
    ) -> Self {
        Self::new_with_caches(
            arbos_version,
            block_timestamp,
            l1_block_number_for_evm,
            l2_block_number,
            allow_debug_precompiles,
            MAX_CODE_SIZE,
            Arc::new(ChainCaches::default()),
        )
    }

    pub fn new_with_caches(
        arbos_version: u64,
        block_timestamp: u64,
        l1_block_number_for_evm: u64,
        l2_block_number: u64,
        allow_debug_precompiles: bool,
        code_size_limit: usize,
        chain_caches: Arc<ChainCaches>,
    ) -> Self {
        Self {
            arbos_version,
            block_timestamp,
            l1_block_number_for_evm,
            l2_block_number,
            allow_debug_precompiles,
            code_size_limit,
            header_base_fee: 0,
            state_params_dirty: AtomicBool::new(false),
            chain_caches,
            recent_wasms: Mutex::new(RecentWasms::default()),
            arbos_state: OnceLock::new(),
        }
    }

    pub fn with_header_base_fee(mut self, header_base_fee: u64) -> Self {
        self.header_base_fee = header_base_fee;
        self
    }

    /// Borrow the cached [`ArbosState`], constructing it on first call via
    /// [`arbos_from_input_system`]. Returns a clone of the cached error if
    /// the first call failed; the cache is not cleared on error since the
    /// version slot does not change within a single block.
    pub fn arbos_state<S: SystemStateBackend>(
        &self,
        backend: &mut S,
    ) -> Result<&ArbosState<'static, Detached, SystemBurner>, ArbosStateError> {
        self.arbos_state
            .get_or_init(|| arbos_from_input_system(backend, SystemBurner::new(None, false)))
            .as_ref()
            .map_err(Clone::clone)
    }

    /// Insert an L1 block number into the cache, retaining a rolling window
    /// of recent L2 heights.
    pub fn cache_l1_block_number(&self, l2_block: u64, l1_block: u64) {
        let mut map = self.chain_caches.l1_block_numbers.lock();
        map.insert(l2_block, l1_block);
        if l2_block > 100 {
            map.retain(|&k, _| k >= l2_block - 100);
        }
    }

    pub fn cached_l1_block_number(&self, l2_block: u64) -> Option<u64> {
        self.chain_caches
            .l1_block_numbers
            .lock()
            .get(&l2_block)
            .copied()
    }

    pub fn cache_l2_block_hash(&self, l2_block: u64, hash: B256) {
        let mut map = self.chain_caches.l2_block_hashes.lock();
        map.insert(l2_block, hash);
        // Bound to the arbBlockHash validity window (`requested + 256 >= current`).
        if l2_block > 256 {
            map.retain(|&k, _| k >= l2_block - 256);
        }
    }

    pub fn cached_l2_block_hash(&self, l2_block: u64) -> Option<B256> {
        self.chain_caches
            .l2_block_hashes
            .lock()
            .get(&l2_block)
            .copied()
    }

    pub fn reset_recent_wasms(&self) {
        self.recent_wasms.lock().reset();
    }

    pub fn insert_recent_wasm(&self, hash: B256, retain: usize) -> bool {
        self.recent_wasms.lock().insert(hash, retain)
    }
}

/// Per-tx scratch written by the executor between transactions.
#[derive(Debug, Default, Clone)]
pub struct TxCtx {
    pub sender: Address,
    pub effective_gas_price: u128,
    pub poster_fee: u128,
    pub retryable_id: B256,
    pub redeemer: Address,
    pub tx_is_aliased: bool,
    pub stylus_activation_addr: Option<Address>,
    pub stylus_keepalive_hash: Option<B256>,
    pub stylus_activation_data_fee: U256,
    pub stylus_call_value: U256,
    pub stylus_program_counts: HashMap<Address, u32>,
    pub stylus_pages_open: u16,
    pub stylus_pages_ever: u16,
    pub stylus_upfront_oog_gas: u64,
    pub cancel_escrow_sweep: Option<(Address, Address)>,
    pub selfdestruct_burn: U256,
}

impl TxCtx {
    /// Redeemer address packed into the low 20 bytes of a 32-byte word.
    pub fn redeemer_word(&self) -> U256 {
        U256::from_be_bytes(B256::left_padding_from(self.redeemer.as_slice()).0)
    }
}

/// Handle threaded into precompile handlers. Cheap to clone (all `Arc`).
#[derive(Debug, Default, Clone)]
pub struct ArbPrecompileCtx {
    pub block: Arc<BlockCtx>,
    pub tx: Arc<Mutex<TxCtx>>,
    /// EVM call depth at the most recent precompile dispatch. Mirrors the
    /// journal depth surfaced by revm to the precompile provider.
    pub evm_depth: Arc<AtomicUsize>,
    /// Caller addresses by depth, pushed at each frame boundary so that
    /// precompile handlers can resolve the on-chain caller at arbitrary
    /// depth (alloy-evm's `EvmInternals` does not surface this).
    pub caller_stack: Arc<Mutex<Vec<Address>>>,
    /// Number of Stylus program frames currently on the call stack. Lets a
    /// frame tell whether it has a Stylus ancestor.
    pub stylus_frame_depth: Arc<AtomicUsize>,
}

impl ArbPrecompileCtx {
    pub fn new() -> Self {
        Self::default()
    }

    pub fn with_block(block: Arc<BlockCtx>) -> Self {
        Self {
            block,
            tx: Arc::new(Mutex::new(TxCtx::default())),
            evm_depth: Arc::new(AtomicUsize::new(0)),
            caller_stack: Arc::new(Mutex::new(Vec::new())),
            stylus_frame_depth: Arc::new(AtomicUsize::new(0)),
        }
    }

    /// Snapshot the current per-tx scratch.
    pub fn tx_snapshot(&self) -> TxCtx {
        self.tx.lock().clone()
    }

    /// Reset per-tx scratch between transactions.
    pub fn reset_tx(&self) {
        *self.tx.lock() = TxCtx::default();
    }

    pub fn set_sender(&self, sender: Address) {
        self.tx.lock().sender = sender;
    }

    pub fn set_effective_gas_price(&self, price: u128) {
        self.tx.lock().effective_gas_price = price;
    }

    pub fn set_poster_fee(&self, fee: u128) {
        self.tx.lock().poster_fee = fee;
    }

    pub fn set_retryable_id(&self, id: B256) {
        self.tx.lock().retryable_id = id;
    }

    pub fn set_redeemer(&self, redeemer: Address) {
        self.tx.lock().redeemer = redeemer;
    }

    pub fn set_tx_is_aliased(&self, aliased: bool) {
        self.tx.lock().tx_is_aliased = aliased;
    }

    pub fn tx_is_aliased(&self) -> bool {
        self.tx.lock().tx_is_aliased
    }

    pub fn set_evm_depth(&self, depth: usize) {
        self.evm_depth
            .store(depth, std::sync::atomic::Ordering::Relaxed);
    }

    pub fn evm_depth(&self) -> usize {
        self.evm_depth.load(std::sync::atomic::Ordering::Relaxed)
    }

    /// Marks entry to a Stylus frame, returning the new Stylus call depth (1 for
    /// the outermost Stylus frame).
    pub fn enter_stylus_frame(&self) -> usize {
        self.stylus_frame_depth
            .fetch_add(1, std::sync::atomic::Ordering::Relaxed)
            + 1
    }

    /// Marks exit from a Stylus frame.
    pub fn exit_stylus_frame(&self) {
        self.stylus_frame_depth
            .fetch_sub(1, std::sync::atomic::Ordering::Relaxed);
    }

    pub fn push_caller(&self, caller: Address) {
        self.caller_stack.lock().push(caller);
    }

    pub fn pop_caller(&self) {
        self.caller_stack.lock().pop();
    }

    pub fn reset_caller_stack(&self) {
        self.caller_stack.lock().clear();
    }

    /// Return the caller at the given depth (1-indexed). Mirrors the
    /// frame-depth conventions used by ArbSys.
    pub fn caller_at_depth(&self, depth: usize) -> Option<Address> {
        if depth == 0 {
            return None;
        }
        self.caller_stack.lock().get(depth - 1).copied()
    }

    pub fn set_stylus_activation_addr(&self, addr: Option<Address>) {
        self.tx.lock().stylus_activation_addr = addr;
    }

    pub fn take_stylus_activation_addr(&self) -> Option<Address> {
        self.tx.lock().stylus_activation_addr.take()
    }

    pub fn set_cancel_escrow_sweep(&self, escrow: Address, beneficiary: Address) {
        self.tx.lock().cancel_escrow_sweep = Some((escrow, beneficiary));
    }

    pub fn take_cancel_escrow_sweep(&self) -> Option<(Address, Address)> {
        self.tx.lock().cancel_escrow_sweep.take()
    }

    pub fn set_stylus_keepalive_hash(&self, hash: Option<B256>) {
        self.tx.lock().stylus_keepalive_hash = hash;
    }

    pub fn take_stylus_keepalive_hash(&self) -> Option<B256> {
        self.tx.lock().stylus_keepalive_hash.take()
    }

    pub fn set_stylus_activation_data_fee(&self, fee: U256) {
        self.tx.lock().stylus_activation_data_fee = fee;
    }

    pub fn take_stylus_activation_data_fee(&self) -> U256 {
        std::mem::replace(&mut self.tx.lock().stylus_activation_data_fee, U256::ZERO)
    }

    pub fn set_stylus_call_value(&self, value: U256) {
        self.tx.lock().stylus_call_value = value;
    }

    pub fn stylus_call_value(&self) -> U256 {
        self.tx.lock().stylus_call_value
    }

    pub fn add_stylus_upfront_oog_gas(&self, gas: u64) {
        let mut tx = self.tx.lock();
        tx.stylus_upfront_oog_gas = tx.stylus_upfront_oog_gas.saturating_add(gas);
    }

    pub fn stylus_upfront_oog_gas(&self) -> u64 {
        self.tx.lock().stylus_upfront_oog_gas
    }

    /// Increment the reentrancy counter for `addr` and return `true` if this
    /// is a reentrant entry (counter was already > 0).
    pub fn push_stylus_program(&self, addr: Address) -> bool {
        let mut tx = self.tx.lock();
        let count = tx.stylus_program_counts.entry(addr).or_insert(0);
        *count += 1;
        *count > 1
    }

    pub fn stylus_program_count(&self, addr: Address) -> u32 {
        self.tx
            .lock()
            .stylus_program_counts
            .get(&addr)
            .copied()
            .unwrap_or(0)
    }

    pub fn pop_stylus_program(&self, addr: Address) {
        let mut tx = self.tx.lock();
        if let Some(count) = tx.stylus_program_counts.get_mut(&addr) {
            *count = count.saturating_sub(1);
            if *count == 0 {
                tx.stylus_program_counts.remove(&addr);
            }
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    fn ctx_sharing(caches: &Arc<ChainCaches>) -> BlockCtx {
        BlockCtx::new_with_caches(60, 0, 0, 0, false, MAX_CODE_SIZE, caches.clone())
    }

    #[test]
    fn chain_caches_share_l2_block_hashes_across_block_ctxs() {
        let caches = Arc::new(ChainCaches::default());
        let block_a = ctx_sharing(&caches);
        let block_b = ctx_sharing(&caches);

        let hash = B256::repeat_byte(0x42);
        block_a.cache_l2_block_hash(100, hash);
        assert_eq!(block_b.cached_l2_block_hash(100), Some(hash));
    }

    #[test]
    fn cache_l2_block_hash_evicts_entries_outside_window() {
        let block = BlockCtx::new_with_caches(
            60,
            0,
            0,
            0,
            false,
            MAX_CODE_SIZE,
            Arc::new(ChainCaches::default()),
        );
        for n in 0..=512u64 {
            block.cache_l2_block_hash(n, B256::from(U256::from(n)));
        }
        assert_eq!(
            block.cached_l2_block_hash(256),
            Some(B256::from(U256::from(256)))
        );
        assert_eq!(
            block.cached_l2_block_hash(512),
            Some(B256::from(U256::from(512)))
        );
        assert_eq!(block.cached_l2_block_hash(255), None);
        assert_eq!(block.cached_l2_block_hash(0), None);
    }

    #[test]
    fn block_ctx_new_creates_isolated_caches() {
        let a = BlockCtx::new(60, 0, 0, 0, false);
        let b = BlockCtx::new(60, 0, 0, 0, false);
        a.cache_l2_block_hash(1, B256::repeat_byte(0x01));
        assert!(b.cached_l2_block_hash(1).is_none());
    }

    #[test]
    fn recent_wasms_reports_a_repeat_insert_as_a_hit() {
        let mut wasms = RecentWasms::default();
        let a = B256::repeat_byte(0xa);

        assert!(!wasms.insert(a, 4));
        assert!(wasms.insert(a, 4));
    }

    #[test]
    fn recent_wasms_evicts_the_least_recently_used() {
        let mut wasms = RecentWasms::default();
        let (a, b, c) = (
            B256::repeat_byte(0xa),
            B256::repeat_byte(0xb),
            B256::repeat_byte(0xc),
        );
        wasms.insert(a, 2);
        wasms.insert(b, 2);

        // The hit on `a` leaves `b` as the oldest, so `c` evicts `b`.
        assert!(wasms.insert(a, 2));
        assert!(!wasms.insert(c, 2));
        assert!(wasms.insert(a, 2));
        assert!(!wasms.insert(b, 2));
    }

    #[test]
    fn recent_wasms_size_is_fixed_by_the_first_insert() {
        let mut wasms = RecentWasms::default();
        let (a, b) = (B256::repeat_byte(0xa), B256::repeat_byte(0xb));
        wasms.insert(a, 1);

        // A later insert cannot grow the cache: `b` evicts `a`.
        assert!(!wasms.insert(b, 8));
        assert!(!wasms.insert(a, 8));
    }

    #[test]
    fn recent_wasms_zero_size_keeps_one_entry() {
        let mut wasms = RecentWasms::default();
        let (a, b) = (B256::repeat_byte(0xa), B256::repeat_byte(0xb));

        assert!(!wasms.insert(a, 0));
        assert!(wasms.insert(a, 0));
        assert!(!wasms.insert(b, 0));
        assert!(!wasms.insert(a, 0));
    }

    #[test]
    fn recent_wasms_reset_forgets_entries_and_size() {
        let mut wasms = RecentWasms::default();
        let (a, b) = (B256::repeat_byte(0xa), B256::repeat_byte(0xb));
        wasms.insert(a, 8);
        wasms.insert(b, 8);
        wasms.reset();

        assert!(!wasms.insert(a, 1));
        // Sized afresh to one entry, so `b` evicts `a`.
        assert!(!wasms.insert(b, 1));
        assert!(!wasms.insert(a, 1));
    }
}
