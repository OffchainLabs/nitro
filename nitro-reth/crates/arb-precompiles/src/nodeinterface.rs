// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
use std::sync::Arc;

use alloy_consensus::{SignableTransaction, TxEip1559, TxEnvelope};
use alloy_evm::precompiles::{DynPrecompile, PrecompileInput};
use alloy_primitives::{Address, Bytes, ChainId, Signature, U256, keccak256};
use alloy_sol_types::SolInterface;
use arb_context::ArbPrecompileCtx;
use arb_storage::{ARBOS_STATE_ADDRESS, STORAGE_READ_GAS};
use nitro_arbutil::evm as evm_gas;
use revm::precompile::{PrecompileId, PrecompileOutput, PrecompileResult};

use crate::{ArbPrecompileError, interfaces::INodeInterface};

/// NodeInterface virtual contract address (0xc8).
pub const NODE_INTERFACE_ADDRESS: Address = Address::new([
    0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00,
    0x00, 0x00, 0x00, 0xc8,
]);

const COPY_WORD_GAS: u64 = evm_gas::COPY_WORD_GAS.0;

pub fn create_nodeinterface_precompile(ctx: Arc<ArbPrecompileCtx>) -> DynPrecompile {
    DynPrecompile::new_stateful(PrecompileId::custom("nodeinterface"), move |input| {
        handler(input, &ctx)
    })
}

fn handler(mut input: PrecompileInput<'_>, ctx: &ArbPrecompileCtx) -> PrecompileResult {
    let mut gas_used = 0u64;
    let gas_limit = input.gas;
    crate::init_precompile_gas(&mut gas_used, ctx, input.data.len());

    let call = match INodeInterface::NodeInterfaceCalls::abi_decode(input.data) {
        Ok(c) => c,
        Err(_) => return crate::burn_all_revert(gas_limit),
    };

    use INodeInterface::NodeInterfaceCalls as Calls;
    let result = match call {
        Calls::gasEstimateComponents(_) => handle_gas_estimate_components(&mut input, ctx),
        Calls::gasEstimateL1Component(_) => handle_gas_estimate_l1_component(&mut input, ctx),
        Calls::nitroGenesisBlock(_) => handle_nitro_genesis_block(&mut input, ctx),
        Calls::blockL1Num(c) => handle_block_l1_num(&input, ctx, c.l2BlockNum),
        Calls::getL1Confirmations(_) => handle_zero_u64(&input),
        Calls::findBatchContainingBlock(_) => handle_zero_u64(&input),
        Calls::legacyLookupMessageBatchProof(_) => handle_legacy_lookup_empty(&input),
        Calls::l2BlockRangeForL1(_)
        | Calls::estimateRetryableTicket(_)
        | Calls::constructOutboxProof(_) => Err(ArbPrecompileError::empty_revert(gas_used).into()),
    };
    crate::gas_check(ctx, gas_limit, gas_used, result)
}

/// gasEstimateComponents(address,bool,bytes) → (uint64, uint64, uint256, uint256)
///
/// Returns: (gasEstimate, gasEstimateForL1, baseFee, l1BaseFeeEstimate).
/// `gasEstimate` is left as 0 — the full estimate requires eth_estimateGas
/// which can't be invoked from a precompile.
fn handle_gas_estimate_components(
    input: &mut PrecompileInput<'_>,
    ctx: &ArbPrecompileCtx,
) -> PrecompileResult {
    let gas_limit = input.gas;
    load_arbos(input)?;

    let (l1_price, basefee, min_basefee, chain_id, brotli_level) =
        read_estimate_fields(input, ctx)?;
    let gas_for_l1 = estimate_l1_gas(
        input,
        l1_price,
        basefee,
        min_basefee,
        chain_id,
        brotli_level,
    );

    let mut out = Vec::with_capacity(128);
    out.extend_from_slice(&U256::ZERO.to_be_bytes::<32>());
    out.extend_from_slice(&U256::from(gas_for_l1).to_be_bytes::<32>());
    out.extend_from_slice(&basefee.to_be_bytes::<32>());
    out.extend_from_slice(&l1_price.to_be_bytes::<32>());

    Ok(PrecompileOutput::new(
        (2 * STORAGE_READ_GAS + COPY_WORD_GAS).min(gas_limit),
        out.into(),
    ))
}

/// gasEstimateL1Component(address,bool,bytes) → (uint64, uint256, uint256)
///
/// Returns: (gasEstimateForL1, baseFee, l1BaseFeeEstimate).
fn handle_gas_estimate_l1_component(
    input: &mut PrecompileInput<'_>,
    ctx: &ArbPrecompileCtx,
) -> PrecompileResult {
    let gas_limit = input.gas;
    load_arbos(input)?;

    let (l1_price, basefee, min_basefee, chain_id, brotli_level) =
        read_estimate_fields(input, ctx)?;
    let gas_for_l1 = estimate_l1_gas(
        input,
        l1_price,
        basefee,
        min_basefee,
        chain_id,
        brotli_level,
    );

    let mut out = Vec::with_capacity(96);
    out.extend_from_slice(&U256::from(gas_for_l1).to_be_bytes::<32>());
    out.extend_from_slice(&basefee.to_be_bytes::<32>());
    out.extend_from_slice(&l1_price.to_be_bytes::<32>());

    Ok(PrecompileOutput::new(
        (2 * STORAGE_READ_GAS + COPY_WORD_GAS).min(gas_limit),
        out.into(),
    ))
}

/// nitroGenesisBlock() → uint64
fn handle_nitro_genesis_block(
    input: &mut PrecompileInput<'_>,
    ctx: &ArbPrecompileCtx,
) -> PrecompileResult {
    let gas_limit = input.gas;
    load_arbos(input)?;

    let internals = input.internals_mut();
    let arb_state = ctx
        .block
        .arbos_state(internals)
        .map_err(ArbPrecompileError::fatal)?;
    let genesis_block_num = arb_state
        .genesis_block_num
        .get(internals)
        .map_err(ArbPrecompileError::fatal)?;

    Ok(PrecompileOutput::new(
        (STORAGE_READ_GAS + COPY_WORD_GAS).min(gas_limit),
        U256::from(genesis_block_num)
            .to_be_bytes::<32>()
            .to_vec()
            .into(),
    ))
}

fn handle_block_l1_num(
    input: &PrecompileInput<'_>,
    ctx: &ArbPrecompileCtx,
    block_num: u64,
) -> PrecompileResult {
    let l1_block = ctx.block.cached_l1_block_number(block_num).unwrap_or(0);
    Ok(PrecompileOutput::new(
        COPY_WORD_GAS.min(input.gas),
        U256::from(l1_block).to_be_bytes::<32>().to_vec().into(),
    ))
}

fn handle_zero_u64(input: &PrecompileInput<'_>) -> PrecompileResult {
    Ok(PrecompileOutput::new(
        COPY_WORD_GAS.min(input.gas),
        U256::ZERO.to_be_bytes::<32>().to_vec().into(),
    ))
}

/// legacyLookupMessageBatchProof returns the 9-value all-zero tuple —
/// the classic-chain outbox isn't reachable from arbreth.
///
/// ABI return:
///   (bytes32[] proof, uint256 path, address l2Sender, address l1Dest,
///    uint256 l2Block, uint256 l1Block, uint256 timestamp, uint256 amount,
///    bytes calldataForL1)
fn handle_legacy_lookup_empty(input: &PrecompileInput<'_>) -> PrecompileResult {
    let mut out = vec![0u8; 0x160];
    U256::from(0x140u64)
        .to_be_bytes::<32>()
        .iter()
        .enumerate()
        .for_each(|(i, b)| out[i] = *b);
    U256::from(0x160u64)
        .to_be_bytes::<32>()
        .iter()
        .enumerate()
        .for_each(|(i, b)| out[0x100 + i] = *b);
    Ok(PrecompileOutput::new(
        COPY_WORD_GAS.min(input.gas),
        out.into(),
    ))
}

fn read_estimate_fields(
    input: &mut PrecompileInput<'_>,
    ctx: &ArbPrecompileCtx,
) -> Result<(U256, U256, U256, ChainId, u64), ArbPrecompileError> {
    let internals = input.internals_mut();
    let arb_state = ctx
        .block
        .arbos_state(internals)
        .map_err(ArbPrecompileError::fatal)?;

    let l1_price = arb_state
        .l1_pricing_state
        .price_per_unit(internals)
        .map_err(ArbPrecompileError::fatal)?;
    let basefee = arb_state
        .l2_pricing_state
        .base_fee_wei(internals)
        .map_err(ArbPrecompileError::fatal)?;
    let min_basefee = arb_state
        .l2_pricing_state
        .min_base_fee_wei(internals)
        .map_err(ArbPrecompileError::fatal)?;
    let chain_id_u256 = arb_state
        .chain_id
        .get(internals)
        .map_err(ArbPrecompileError::fatal)?;
    let chain_id: ChainId = chain_id_u256.try_into().unwrap_or(0);
    let brotli_level = arb_state
        .brotli_compression_level
        .get(internals)
        .map_err(ArbPrecompileError::fatal)?;

    Ok((l1_price, basefee, min_basefee, chain_id, brotli_level))
}

fn estimate_l1_gas(
    input: &PrecompileInput<'_>,
    l1_price: U256,
    basefee: U256,
    min_basefee: U256,
    chain_id: ChainId,
    brotli_level: u64,
) -> u64 {
    let (to_addr, contract_creation, data) = match decode_estimate_args(input.data) {
        Some(v) => v,
        None => return 0,
    };
    compute_l1_gas_for_estimate(
        chain_id,
        to_addr,
        contract_creation,
        U256::ZERO,
        data,
        l1_price,
        basefee,
        min_basefee,
        brotli_level,
    )
}

/// L1 gas estimate: brotli-compress a fake EIP-1559 tx, pad units by
/// `(units + 256) * 1.01`, multiply by `pricePerUnit`, pad posterCost by
/// `1.10`, then divide by `max(basefee * 7/8, minBaseFee)`.
pub fn compute_l1_gas_for_estimate(
    chain_id: ChainId,
    to: Address,
    contract_creation: bool,
    value: U256,
    data: Bytes,
    l1_price: U256,
    basefee: U256,
    min_basefee: U256,
    brotli_level: u64,
) -> u64 {
    if basefee.is_zero() || l1_price.is_zero() {
        return 0;
    }
    let tx_bytes = build_fake_tx_bytes(chain_id, to, contract_creation, value, data);
    let raw_units = arbos::l1_pricing::poster_units_from_bytes(&tx_bytes, brotli_level);
    let padded_units = raw_units
        .saturating_add(arbos::l1_pricing::ESTIMATION_PADDING_UNITS)
        .saturating_mul(10_000 + arbos::l1_pricing::ESTIMATION_PADDING_BASIS_POINTS)
        / 10_000;
    let poster_cost = l1_price.saturating_mul(U256::from(padded_units));
    let posting_padded = poster_cost.saturating_mul(U256::from(11_000u64)) / U256::from(10_000u64);
    let adjusted = basefee.saturating_mul(U256::from(7u64)) / U256::from(8u64);
    let gas_price = if adjusted < min_basefee {
        min_basefee
    } else {
        adjusted
    };
    if gas_price.is_zero() {
        return 0;
    }
    (posting_padded / gas_price).try_into().unwrap_or(u64::MAX)
}

/// Decode `gasEstimateComponents(address,bool,bytes)` calldata into
/// `(to, contractCreation, data)`.
pub fn decode_estimate_args(data: &[u8]) -> Option<(Address, bool, Bytes)> {
    if data.len() < 4 + 4 * 32 {
        return None;
    }
    let to = Address::from_slice(&data[16..36]);
    let creation = data[4 + 32 + 31] != 0;
    let bytes_offset: usize = U256::from_be_slice(&data[4 + 64..4 + 96]).try_into().ok()?;
    let bytes_pos = 4usize.checked_add(bytes_offset)?;
    if data.len() < bytes_pos + 32 {
        return None;
    }
    let bytes_len: usize = U256::from_be_slice(&data[bytes_pos..bytes_pos + 32])
        .try_into()
        .ok()?;
    let data_start = bytes_pos + 32;
    if data.len() < data_start + bytes_len {
        return None;
    }
    Some((
        to,
        creation,
        Bytes::copy_from_slice(&data[data_start..data_start + bytes_len]),
    ))
}

fn hash_prefix_u64(input: &[u8]) -> u64 {
    let [b0, b1, b2, b3, b4, b5, b6, b7, ..] = keccak256(input).0;
    u64::from_be_bytes([b0, b1, b2, b3, b4, b5, b6, b7])
}

fn hash_prefix_u32(input: &[u8]) -> u32 {
    let [b0, b1, b2, b3, ..] = keccak256(input).0;
    u32::from_be_bytes([b0, b1, b2, b3])
}

/// Build the EIP-2718 envelope of a fake EIP-1559 tx used to size the
/// calldata payload for gas estimation (hard-coded random
/// nonce/tip/feeCap/gas/sig fields).
pub fn build_fake_tx_bytes(
    chain_id: ChainId,
    to: Address,
    contract_creation: bool,
    value: U256,
    data: Bytes,
) -> Vec<u8> {
    let nonce = hash_prefix_u64(b"Nonce");
    let max_priority = u128::from(hash_prefix_u32(b"GasTipCap"));
    let max_fee = u128::from(hash_prefix_u32(b"GasFeeCap"));
    let gas_limit = u64::from(hash_prefix_u32(b"Gas"));
    let r = U256::from_be_bytes(keccak256(b"R").0);
    let s = U256::from_be_bytes(keccak256(b"S").0);

    let kind = if contract_creation {
        revm::primitives::TxKind::Create
    } else {
        revm::primitives::TxKind::Call(to)
    };

    let tx = TxEip1559 {
        chain_id,
        nonce,
        gas_limit,
        max_fee_per_gas: max_fee,
        max_priority_fee_per_gas: max_priority,
        to: kind,
        value,
        access_list: Default::default(),
        input: data,
    };

    let signature = Signature::new(r, s, false);
    let signed = tx.into_signed(signature);
    use alloy_eips::eip2718::Encodable2718;
    let envelope = TxEnvelope::Eip1559(signed);
    envelope.encoded_2718()
}

fn load_arbos(input: &mut PrecompileInput<'_>) -> Result<(), ArbPrecompileError> {
    input
        .internals_mut()
        .load_account(ARBOS_STATE_ADDRESS)
        .map_err(ArbPrecompileError::fatal)?;
    Ok(())
}
