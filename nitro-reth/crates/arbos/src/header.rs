// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
use crate::{internal_tx::recorded_l1_block_number, types::L1IncomingMessageHeader};
use alloy_consensus::{EMPTY_OMMER_ROOT_HASH, Header};
use alloy_primitives::{Address, B64, B256, Bloom, U256, keccak256};
use revm::context::result::EVMError::Header;

/// ArbOS state storage address.
pub const ARBOS_STATE_ADDRESS: Address = {
    let mut bytes = [0u8; 20];
    bytes[0] = 0xA4;
    bytes[1] = 0xB0;
    bytes[2] = 0x5F;
    bytes[3] = 0xFF;
    bytes[4] = 0xFF;
    bytes[5] = 0xFF;
    bytes[6] = 0xFF;
    bytes[7] = 0xFF;
    bytes[8] = 0xFF;
    bytes[9] = 0xFF;
    bytes[10] = 0xFF;
    bytes[11] = 0xFF;
    bytes[12] = 0xFF;
    bytes[13] = 0xFF;
    bytes[14] = 0xFF;
    bytes[15] = 0xFF;
    bytes[16] = 0xFF;
    bytes[17] = 0xFF;
    bytes[18] = 0xFF;
    bytes[19] = 0xFF;
    Address::new(bytes)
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

pub fn extract_collect_tips_from_mix_hash(mix_hash: B256, arbos_version: u64) -> bool {
    if arbos_version == arb_chainspec::arbos_version::ARBOS_VERSION_COLLECT_TIPS_OLD {
        return true;
    }
    mix_hash.0[25] & 0x1 == 1
}

/// Extract the send root from the first 32 bytes of header extra_data.
pub fn extract_send_root_from_header_extra(extra: &[u8]) -> B256 {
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

/// Convert a u64 to a left-padded B256 (big-endian in last 8 bytes).
fn uint_to_hash_u64_be(k: u64) -> B256 {
    let mut out = [0u8; 32];
    out[24..32].copy_from_slice(&k.to_be_bytes());
    B256::from(out)
}

/// Map a storage key + sub-key to a derived storage slot.
fn storage_key_map(storage_key: &[u8], key: B256) -> B256 {
    let boundary = 31usize;
    let mut data = Vec::with_capacity(storage_key.len() + boundary);
    data.extend_from_slice(storage_key);
    data.extend_from_slice(&key.0[..boundary]);
    let h = keccak256(&data);
    let mut mapped = [0u8; 32];
    mapped[..boundary].copy_from_slice(&h.0[..boundary]);
    mapped[boundary] = key.0[boundary];
    B256::from(mapped)
}

/// Derive a subspace key from parent + id.
fn subspace(parent: &[u8], id: &[u8]) -> [u8; 32] {
    let mut data = Vec::with_capacity(parent.len() + id.len());
    data.extend_from_slice(parent);
    data.extend_from_slice(id);
    keccak256(&data).0
}

/// Calculate the number of partials in the Merkle accumulator.
fn calc_num_partials(size: u64) -> u64 {
    if size == 0 {
        return 0;
    }
    64 - size.leading_zeros() as u64
}

/// Read a u64 from storage at a given slot (big-endian in last 8 bytes).
///
/// `read_slot` returns `Ok(None)` for an absent (zero) slot and `Err` for a
/// backing-store failure; the error propagates so a failed read never silently
/// reads as zero.
pub fn read_storage_u64_be<E, F: Fn(Address, B256) -> Result<Option<U256>, E>>(
    read_slot: &F,
    addr: Address,
    slot: B256,
) -> Result<Option<u64>, E> {
    let Some(val) = read_slot(addr, slot)? else {
        return Ok(None);
    };
    let bytes: [u8; 32] = val.to_be_bytes::<32>();
    let mut buf = [0u8; 8];
    buf.copy_from_slice(&bytes[24..32]);
    Ok(Some(u64::from_be_bytes(buf)))
}

/// Read a B256 hash from storage at a given slot.
pub fn read_storage_hash<E, F: Fn(Address, B256) -> Result<Option<U256>, E>>(
    read_slot: &F,
    addr: Address,
    slot: B256,
) -> Result<Option<B256>, E> {
    let Some(val) = read_slot(addr, slot)? else {
        return Ok(None);
    };
    Ok(Some(B256::from(val.to_be_bytes::<32>())))
}

/// Compute the Merkle root from partials stored in state.
pub fn merkle_root_from_partials<E, F: Fn(Address, B256) -> Result<Option<U256>, E>>(
    read_slot: &F,
    addr: Address,
    send_merkle_storage_key: &[u8],
    size: u64,
) -> Result<Option<B256>, E> {
    if size == 0 {
        return Ok(Some(B256::ZERO));
    }
    let mut hash_so_far: Option<B256> = None;
    let mut capacity_in_hash: u64 = 0;
    let mut capacity = 1u64;
    let num_partials = calc_num_partials(size);
    for level in 0..num_partials {
        let key = uint_to_hash_u64_be(2 + level);
        let slot = storage_key_map(send_merkle_storage_key, key);
        let partial = read_storage_hash(read_slot, addr, slot)?.unwrap_or(B256::ZERO);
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

/// Derive ArbHeaderInfo from storage reads.
///
/// Returns `Ok(None)` when the ArbOS version slot is absent (pre-genesis state
/// that cannot be derived) and `Err` when a backing-store read fails.
pub fn derive_arb_header_info<E, F: Fn(Address, B256) -> Result<Option<U256>, E>>(
    read_slot: &F,
    coinbase: Address,
) -> Result<Option<ArbHeaderInfo>, E> {
    let addr = ARBOS_STATE_ADDRESS;
    let root_storage_key: &[u8] = &[];

    let version_slot = storage_key_map(root_storage_key, uint_to_hash_u64_be(0));
    let Some(arbos_version) = read_storage_u64_be(read_slot, addr, version_slot)? else {
        return Ok(None);
    };

    let send_merkle_sub = subspace(root_storage_key, &[5u8]);
    let blockhashes_sub = subspace(root_storage_key, &[6u8]);

    let send_count_slot = storage_key_map(&send_merkle_sub, uint_to_hash_u64_be(0));
    let send_count = read_storage_u64_be(read_slot, addr, send_count_slot)?.unwrap_or(0);

    let send_root = merkle_root_from_partials(read_slot, addr, &send_merkle_sub, send_count)?
        .unwrap_or(B256::ZERO);

    let l1_block_num_slot = storage_key_map(&blockhashes_sub, uint_to_hash_u64_be(0));
    let l1_block_number = read_storage_u64_be(read_slot, addr, l1_block_num_slot)?.unwrap_or(0);

    // Tip collection is a block-level property: the flag only applies to blocks
    // produced by the batch poster, not to delayed-message blocks.
    let collect_tips_slot = storage_key_map(root_storage_key, uint_to_hash_u64_be(11));
    let collect_tips = read_storage_u64_be(read_slot, addr, collect_tips_slot)?.unwrap_or(0) != 0
        && coinbase == crate::l1_pricing::BATCH_POSTER_ADDRESS;

    Ok(Some(ArbHeaderInfo {
        send_root,
        send_count,
        l1_block_number,
        arbos_format_version: arbos_version,
        collect_tips,
    }))
}

/// Get the storage address and slot for the ArbOS L1 block number.
pub fn arbos_l1_block_number_slot() -> (Address, B256) {
    let addr = ARBOS_STATE_ADDRESS;
    let root_storage_key: &[u8] = &[];
    let blockhashes_sub = subspace(root_storage_key, &[6u8]);
    let l1_block_num_slot = storage_key_map(&blockhashes_sub, uint_to_hash_u64_be(0));
    (addr, l1_block_num_slot)
}

/// Read ArbOS version from storage.
pub fn read_arbos_version<E, F: Fn(Address, B256) -> Result<Option<U256>, E>>(
    read_slot: &F,
) -> Result<Option<u64>, E> {
    let addr = ARBOS_STATE_ADDRESS;
    let root_storage_key: &[u8] = &[];
    let version_slot = storage_key_map(root_storage_key, uint_to_hash_u64_be(0));
    read_storage_u64_be(read_slot, addr, version_slot)
}

/// Read the L2 per-block gas limit from storage.
pub fn read_l2_per_block_gas_limit<E, F: Fn(Address, B256) -> Result<Option<U256>, E>>(
    read_slot: &F,
) -> Result<Option<u64>, E> {
    let addr = ARBOS_STATE_ADDRESS;
    let root_storage_key: &[u8] = &[];
    let l2_pricing_subspace = subspace(root_storage_key, &[1u8]);
    let per_block_gas_limit_slot = storage_key_map(&l2_pricing_subspace, uint_to_hash_u64_be(1));
    read_storage_u64_be(read_slot, addr, per_block_gas_limit_slot)
}

/// Read the L2 base fee from storage.
pub fn read_l2_base_fee<E, F: Fn(Address, B256) -> Result<Option<U256>, E>>(
    read_slot: &F,
) -> Result<Option<u64>, E> {
    let addr = ARBOS_STATE_ADDRESS;
    let root_storage_key: &[u8] = &[];
    let l2_pricing_subspace = subspace(root_storage_key, &[1u8]);
    let price_per_unit_slot = storage_key_map(&l2_pricing_subspace, uint_to_hash_u64_be(2));
    read_storage_u64_be(read_slot, addr, price_per_unit_slot)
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
