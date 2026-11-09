// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
use core::cell::RefCell;

use alloy_consensus::{
    EMPTY_OMMER_ROOT_HASH, Header, TxReceipt,
    proofs::{calculate_receipt_root, calculate_transaction_root},
};
use alloy_primitives::{Address, B64, B256, Bloom, U256, keccak256, logs_bloom};
use arb_primitives::{ArbReceipt, signed_tx::ArbTransactionSigned};
use arb_storage::{
    ARBOS_STATE_ADDRESS,
    layout::{
        BLOCKHASHES_SUBSPACE, CHAIN_ID_OFFSET, COLLECT_TIPS_OFFSET, L2_PRICING_SUBSPACE,
        ROOT_STORAGE_KEY, SEND_MERKLE_SUBSPACE, VERSION_OFFSET, derive_subspace_key, map_slot,
        root_slot, subspace_slot,
    },
};
use revm::{Database, database::BundleState};

use crate::{
    blockhash::L1_BLOCK_NUMBER_OFFSET,
    internal_tx::recorded_l1_block_number,
    l2_pricing::{BASE_FEE_WEI_OFFSET, PER_BLOCK_GAS_LIMIT_OFFSET},
    merkle_accumulator::{PARTIALS_BASE_OFFSET, SIZE_OFFSET},
    types::L1IncomingMessageHeader,
};

#[derive(Debug, Clone, Default)]
pub struct ArbHeaderInfo {
    pub send_root: B256,
    pub send_count: u64,
    pub l1_block_number: u64,
    pub arbos_format_version: u64,
    pub collect_tips: bool,
}

impl ArbHeaderInfo {
    pub fn compute_mix_hash(&self) -> B256 {
        compute_arbos_mixhash(
            self.send_count,
            self.l1_block_number,
            self.arbos_format_version,
            self.collect_tips,
        )
    }
}

pub fn compute_arbos_mixhash(
    send_count: u64,
    l1_block_number: u64,
    arbos_version: u64,
    collect_tips: bool,
) -> B256 {
    let mut mix = [0u8; 32];
    mix[0..8].copy_from_slice(&send_count.to_be_bytes());
    mix[8..16].copy_from_slice(&l1_block_number.to_be_bytes());
    mix[16..24].copy_from_slice(&arbos_version.to_be_bytes());
    if collect_tips && arbos_version != arb_chainspec::arbos_version::ARBOS_VERSION_COLLECT_TIPS_OLD
    {
        mix[25] = 1;
    }
    B256::from(mix)
}

/// Extract the send root from the first 32 bytes of header extra_data.
fn extract_send_root_from_header_extra(extra: &[u8]) -> B256 {
    if extra.len() >= 32 {
        B256::from_slice(&extra[..32])
    } else {
        B256::ZERO
    }
}

/// Extract ArbOS version from header mix_hash (bytes 16-23).
pub fn extract_arbos_version_from_mix_hash(mix_hash: B256) -> u64 {
    let mut buf = [0u8; 8];
    buf.copy_from_slice(&mix_hash.0[16..24]);
    u64::from_be_bytes(buf)
}

/// Extract send count from header mix_hash (bytes 0-7).
pub fn extract_send_count_from_mix_hash(mix_hash: B256) -> u64 {
    let mut buf = [0u8; 8];
    buf.copy_from_slice(&mix_hash.0[0..8]);
    u64::from_be_bytes(buf)
}

/// Extract L1 block number from header mix_hash (bytes 8-15).
pub fn extract_l1_block_number_from_mix_hash(mix_hash: B256) -> u64 {
    let mut buf = [0u8; 8];
    buf.copy_from_slice(&mix_hash.0[8..16]);
    u64::from_be_bytes(buf)
}

/// L1 block number for the `NUMBER` opcode: monotonic, so a reported value
/// below the parent's (recovered from its mix_hash) is clamped up to it.
pub fn monotonic_l1_block_number(reported: u64, parent_mix_hash: B256) -> u64 {
    reported.max(extract_l1_block_number_from_mix_hash(parent_mix_hash))
}

/// The parent block, as deriving the next one sees it.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct ParentBlock {
    pub hash: B256,
    pub number: u64,
    pub timestamp: u64,
    pub mix_hash: B256,
    pub gas_limit: u64,
    /// The fallback when ArbOS state has no base fee yet.
    pub base_fee_per_gas: Option<u64>,
}

impl ParentBlock {
    pub fn with_hash(hash: B256, header: &Header) -> Self {
        Self {
            hash,
            number: header.number,
            timestamp: header.timestamp,
            mix_hash: header.mix_hash,
            gas_limit: header.gas_limit,
            base_fee_per_gas: header.base_fee_per_gas,
        }
    }
}

/// Everything about the next block that follows from its parent and the incoming message alone.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct BlockDerivation {
    /// The L2 block number.
    pub number: u64,
    /// Never earlier than the parent's.
    pub timestamp: u64,
    /// Seconds since the parent block.
    pub time_passed: u64,
    /// What the EVM sees for `NUMBER`: monotonic, so never below the parent's.
    pub l1_block_number: u64,
    /// The parent's version. The StartBlock tx may upgrade it during execution,
    /// so this is the version the block *starts* at.
    pub arbos_version: u64,
    /// Provisional: built before execution, so it carries the parent's send
    /// count and leaves the collect-tips flag clear.
    pub mix_hash: B256,
    /// Carried over from the parent's mix_hash.
    pub send_count: u64,
}

/// Derives the next block's header fields from its parent and the L1 message that produced it.
pub fn derive_next_block(
    parent: ParentBlock,
    message: &L1IncomingMessageHeader,
) -> BlockDerivation {
    let arbos_version = extract_arbos_version_from_mix_hash(parent.mix_hash);
    let timestamp = message.timestamp.max(parent.timestamp);
    let send_count = extract_send_count_from_mix_hash(parent.mix_hash);

    let l1_block_number = monotonic_l1_block_number(
        recorded_l1_block_number(message.block_number, arbos_version),
        parent.mix_hash,
    );

    BlockDerivation {
        number: parent.number + 1,
        timestamp,
        time_passed: timestamp.saturating_sub(parent.timestamp),
        l1_block_number,
        arbos_version,
        mix_hash: compute_arbos_mixhash(send_count, l1_block_number, arbos_version, false),
        send_count,
    }
}

/// Calculate the number of partials in the Merkle accumulator.
fn calc_num_partials(size: u64) -> u64 {
    if size == 0 {
        return 0;
    }
    64 - size.leading_zeros() as u64
}

pub trait SlotReader {
    type Error;

    /// Reads one storage slot of an account.
    ///
    /// `Ok(None)` is an absent slot, which in storage is the same thing as one holding zero.
    /// `Err` is a backing-store failure, and propagates so a failed read never reads as zero.
    fn read_slot(&self, address: Address, slot: B256) -> Result<Option<U256>, Self::Error>;
}

impl<E, F: Fn(Address, B256) -> Result<Option<U256>, E>> SlotReader for F {
    type Error = E;

    fn read_slot(&self, address: Address, slot: B256) -> Result<Option<U256>, E> {
        self(address, slot)
    }
}

/// A [`SlotReader`] over a revm database. `read_slot` takes `&self` while
/// `Database::storage` takes `&mut self`, hence the cell.
pub fn database_slot_reader<D: Database>(
    database: &mut D,
) -> impl SlotReader<Error = D::Error> + '_ {
    let database = RefCell::new(database);
    move |address: Address, slot: B256| {
        database
            .borrow_mut()
            .storage(address, U256::from_be_bytes(slot.0))
            .map(Some)
    }
}

/// Read a u64 from storage at a given slot (big-endian in last 8 bytes).
pub(crate) fn read_storage_u64_be<R: SlotReader>(
    reader: &R,
    address: Address,
    slot: U256,
) -> Result<Option<u64>, R::Error> {
    let Some(val) = reader.read_slot(address, B256::from(slot))? else {
        return Ok(None);
    };
    let bytes: [u8; 32] = val.to_be_bytes::<32>();
    let mut buf = [0u8; 8];
    buf.copy_from_slice(&bytes[24..32]);
    Ok(Some(u64::from_be_bytes(buf)))
}

/// Read a B256 hash from storage at a given slot.
pub(crate) fn read_storage_hash<R: SlotReader>(
    reader: &R,
    address: Address,
    slot: U256,
) -> Result<Option<B256>, R::Error> {
    let Some(val) = reader.read_slot(address, B256::from(slot))? else {
        return Ok(None);
    };
    Ok(Some(B256::from(val.to_be_bytes::<32>())))
}

/// Compute the Merkle root from partials stored in state.
fn merkle_root_from_partials<R: SlotReader>(
    reader: &R,
    address: Address,
    send_merkle_storage_key: &[u8],
    size: u64,
) -> Result<Option<B256>, R::Error> {
    if size == 0 {
        return Ok(Some(B256::ZERO));
    }
    let mut hash_so_far: Option<B256> = None;
    let mut capacity_in_hash: u64 = 0;
    let mut capacity = 1u64;
    let num_partials = calc_num_partials(size);
    for level in 0..num_partials {
        let slot = map_slot(send_merkle_storage_key, PARTIALS_BASE_OFFSET + level);
        let partial = read_storage_hash(reader, address, slot)?.unwrap_or(B256::ZERO);
        if partial != B256::ZERO {
            if let Some(mut h) = hash_so_far {
                while capacity_in_hash < capacity {
                    let combined = [h.0.as_slice(), &[0u8; 32]].concat();
                    h = keccak256(&combined);
                    capacity_in_hash *= 2;
                }
                let combined = [partial.0.as_slice(), h.0.as_slice()].concat();
                hash_so_far = Some(keccak256(&combined));
                capacity_in_hash = 2 * capacity;
            } else {
                hash_so_far = Some(partial);
                capacity_in_hash = capacity;
            }
        }
        capacity = capacity.saturating_mul(2);
    }
    Ok(hash_so_far)
}

/// Reads a slot from `bundle` if the block touched it, and from `fallback`
/// otherwise — the post-execution view [`derive_arb_header_info`] needs.
pub fn slot_over_bundle<'a, R: SlotReader + 'a>(
    bundle: &'a BundleState,
    fallback: R,
) -> impl SlotReader<Error = R::Error> + 'a {
    move |address: Address, slot: B256| {
        if let Some(account) = bundle.state.get(&address)
            && let Some(written) = account.storage.get(&U256::from_be_bytes(slot.0))
        {
            return Ok(Some(written.present_value));
        }
        fallback.read_slot(address, slot)
    }
}

/// Derive ArbHeaderInfo from storage reads.
///
/// Returns `Ok(None)` when the ArbOS version slot is absent (pre-genesis state
/// that cannot be derived) and `Err` when a backing-store read fails.
pub fn derive_arb_header_info<R: SlotReader>(
    reader: &R,
    coinbase: Address,
) -> Result<Option<ArbHeaderInfo>, R::Error> {
    let address = ARBOS_STATE_ADDRESS;

    let version_slot = root_slot(VERSION_OFFSET);
    let Some(arbos_version) = read_storage_u64_be(reader, address, version_slot)? else {
        return Ok(None);
    };

    let send_merkle_sub = derive_subspace_key(ROOT_STORAGE_KEY, SEND_MERKLE_SUBSPACE);
    let send_count_slot = map_slot(send_merkle_sub.as_slice(), SIZE_OFFSET);
    let send_count = read_storage_u64_be(reader, address, send_count_slot)?.unwrap_or(0);

    let send_root =
        merkle_root_from_partials(reader, address, send_merkle_sub.as_slice(), send_count)?
            .unwrap_or(B256::ZERO);

    let l1_block_num_slot = subspace_slot(BLOCKHASHES_SUBSPACE, L1_BLOCK_NUMBER_OFFSET);
    let l1_block_number = read_storage_u64_be(reader, address, l1_block_num_slot)?.unwrap_or(0);

    // Tip collection is a block-level property: the flag only applies to blocks
    // produced by the batch poster, not to delayed-message blocks.
    let collect_tips_slot = root_slot(COLLECT_TIPS_OFFSET);
    let collect_tips = read_storage_u64_be(reader, address, collect_tips_slot)?.unwrap_or(0) != 0
        && coinbase == crate::l1_pricing::BATCH_POSTER_ADDRESS;

    Ok(Some(ArbHeaderInfo {
        send_root,
        send_count,
        l1_block_number,
        arbos_format_version: arbos_version,
        collect_tips,
    }))
}

/// Read the L2 per-block gas limit from storage.
pub fn read_l2_per_block_gas_limit<R: SlotReader>(reader: &R) -> Result<Option<u64>, R::Error> {
    let slot = subspace_slot(L2_PRICING_SUBSPACE, PER_BLOCK_GAS_LIMIT_OFFSET);
    read_storage_u64_be(reader, ARBOS_STATE_ADDRESS, slot)
}

/// Read the L2 base fee from storage.
pub fn read_l2_base_fee<R: SlotReader>(reader: &R) -> Result<Option<u64>, R::Error> {
    let slot = subspace_slot(L2_PRICING_SUBSPACE, BASE_FEE_WEI_OFFSET);
    read_storage_u64_be(reader, ARBOS_STATE_ADDRESS, slot)
}

/// The chain id ArbOS has stored, which replay configures its chain spec from.
pub fn read_chain_id<R: SlotReader>(reader: &R) -> Result<Option<u64>, R::Error> {
    let slot = root_slot(CHAIN_ID_OFFSET);
    read_storage_u64_be(reader, ARBOS_STATE_ADDRESS, slot)
}

/// Builds the header the EVM environment is configured from, before the block executes.
///
/// Provisional in three ways: the state, transactions and receipts roots are placeholders the
/// caller fills in after execution; `gas_used` is zero; and `mix_hash` carries the parent's send
/// count, since this block's is not known until its outbox messages are emitted.
pub fn provisional_header(
    parent: &ParentBlock,
    derived: &BlockDerivation,
    message: &L1IncomingMessageHeader,
    delayed_messages_read: u64,
    base_fee_from_state: Option<u64>,
) -> Header {
    Header {
        parent_hash: parent.hash,
        ommers_hash: EMPTY_OMMER_ROOT_HASH,
        beneficiary: message.poster,
        state_root: B256::ZERO,
        transactions_root: B256::ZERO,
        receipts_root: B256::ZERO,
        withdrawals_root: None,
        logs_bloom: Default::default(),
        timestamp: derived.timestamp,
        mix_hash: derived.mix_hash,
        // ArbOS stores the count of delayed messages read so far in the nonce.
        nonce: B64::from(delayed_messages_read.to_be_bytes()),
        base_fee_per_gas: base_fee_from_state.or(parent.base_fee_per_gas),
        number: derived.number,
        gas_limit: parent.gas_limit,
        difficulty: U256::from(1),
        gas_used: 0,
        extra_data: Default::default(),
        parent_beacon_block_root: None,
        blob_gas_used: None,
        excess_blob_gas: None,
        requests_hash: None,
        block_access_list_hash: None,
        slot_number: None,
    }
}

/// What a block's header can only learn by executing.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct ExecutionOutcome {
    pub state_root: B256,
    pub transactions_root: B256,
    pub receipts_root: B256,
    pub logs_bloom: Bloom,
    pub gas_used: u64,
}

impl ExecutionOutcome {
    pub fn new(
        transactions: &[ArbTransactionSigned],
        receipts: &[ArbReceipt],
        gas_used: u64,
        state_root: B256,
    ) -> Self {
        Self {
            state_root,
            transactions_root: calculate_transaction_root(transactions),
            receipts_root: calculate_receipt_root(
                &receipts
                    .iter()
                    .map(|receipt| receipt.with_bloom_ref())
                    .collect::<Vec<_>>(),
            ),
            logs_bloom: logs_bloom(receipts.iter().flat_map(|receipt| receipt.logs())),
            gas_used,
        }
    }
}

/// The send root a finalized block reports.
///
/// Taken from the executed ArbOS state when it has header info, otherwise carried
/// over from the parent — a block that emits no outbox message leaves the root
/// where it was.
pub fn block_send_root(arb_info: Option<&ArbHeaderInfo>, parent_extra_data: &[u8]) -> B256 {
    arb_info
        .map(|info| info.send_root)
        .unwrap_or_else(|| extract_send_root_from_header_extra(parent_extra_data))
}

/// Completes [`provisional_header`] with what execution produced.
///
/// `arb_info` is the ArbOS header info read back from the executed state, and is
/// `None` when that state holds none; the mix hash then keeps its provisional
/// value and the extra data falls back to the parent's.
pub fn finalize_header(
    provisional: Header,
    arb_info: Option<&ArbHeaderInfo>,
    parent_extra_data: &[u8],
    outcome: &ExecutionOutcome,
) -> Header {
    let mix_hash = arb_info
        .map(|info| info.compute_mix_hash())
        .unwrap_or(provisional.mix_hash);

    // Exactly 32 bytes: the send root, or the parent's extra data padded out.
    let extra_data = {
        let mut data = arb_info
            .map(|info| info.send_root.to_vec())
            .unwrap_or_else(|| parent_extra_data.to_vec());
        data.resize(32, 0);
        data.into()
    };

    Header {
        state_root: outcome.state_root,
        transactions_root: outcome.transactions_root,
        receipts_root: outcome.receipts_root,
        logs_bloom: outcome.logs_bloom,
        gas_used: outcome.gas_used,
        extra_data,
        mix_hash,
        ..provisional
    }
}

/// What the next block is before anything runs: the values its parent and the
/// incoming message settle between them, plus the base fee read off ArbOS state,
/// assembled into the provisional header to execute against. [`finalize_block`]
/// completes that header afterwards.
pub fn derive_block<R: SlotReader>(
    parent: ParentBlock,
    message: &L1IncomingMessageHeader,
    delayed_messages_read: u64,
    reader: &R,
) -> Result<(BlockDerivation, Header), R::Error> {
    let derived = derive_next_block(parent, message);
    let base_fee_from_state = read_l2_base_fee(reader)?;
    let header = provisional_header(
        &parent,
        &derived,
        message,
        delayed_messages_read,
        base_fee_from_state,
    );
    Ok((derived, header))
}

/// Completes the block's header: reads ArbOS's header info off the executed state,
/// and uses it to finish `provisional` and name the send root. Sealing the header
/// that comes back is the caller's.
pub fn finalize_block<R: SlotReader>(
    provisional: Header,
    parent_extra_data: &[u8],
    bundle: &BundleState,
    reader: R,
    coinbase: Address,
    outcome: &ExecutionOutcome,
) -> Result<(Header, B256), R::Error> {
    let arb_info = derive_arb_header_info(&slot_over_bundle(bundle, reader), coinbase)?;
    let send_root = block_send_root(arb_info.as_ref(), parent_extra_data);
    let header = finalize_header(provisional, arb_info.as_ref(), parent_extra_data, outcome);
    Ok((header, send_root))
}
