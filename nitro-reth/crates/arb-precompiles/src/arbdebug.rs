// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
use nitro_arbutil::evm as evm_gas;
use std::sync::Arc;

use alloy_evm::precompiles::{DynPrecompile, PrecompileInput};
use alloy_primitives::{Address, B256, Bytes, U256};
use alloy_sol_types::{SolError, SolEvent, SolInterface};
use arb_context::ArbPrecompileCtx;
use arb_storage::{ARBOS_STATE_ADDRESS, STORAGE_READ_GAS, STORAGE_WRITE_GAS};
use revm::{
    precompile::{PrecompileId, PrecompileOutput, PrecompileResult},
    primitives::Log,
};

use crate::{ArbPrecompileError, interfaces::IArbDebug};

/// ArbDebug precompile address (0xff).
pub const ARBDEBUG_ADDRESS: Address = Address::new([
    0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00,
    0x00, 0x00, 0x00, 0xff,
]);

const SLOAD_GAS: u64 = STORAGE_READ_GAS;
const SSTORE_GAS: u64 = STORAGE_WRITE_GAS;
const COPY_GAS: u64 = evm_gas::COPY_WORD_GAS.0;
/// `params.LogGas`, equal to the per-topic charge.
const LOG_GAS: u64 = evm_gas::LOG_TOPIC_GAS.0;
const LOG_TOPIC_GAS: u64 = evm_gas::LOG_TOPIC_GAS.0;
const LOG_DATA_GAS: u64 = evm_gas::LOG_DATA_GAS.0;

pub fn create_arbdebug_precompile(ctx: Arc<ArbPrecompileCtx>) -> DynPrecompile {
    DynPrecompile::new_stateful(PrecompileId::custom("arbdebug"), move |input| {
        handler(input, &ctx)
    })
}

fn handler(mut input: PrecompileInput<'_>, ctx: &ArbPrecompileCtx) -> PrecompileResult {
    let mut gas_used = 0u64;
    let gas_limit = input.gas;
    if !ctx.block.allow_debug_precompiles {
        return crate::burn_all_revert(gas_limit);
    }
    crate::init_precompile_gas(&mut gas_used, ctx, input.data.len());

    let call = match IArbDebug::ArbDebugCalls::abi_decode(input.data) {
        Ok(c) => c,
        Err(_) => return crate::burn_all_revert(gas_limit),
    };

    use IArbDebug::ArbDebugCalls;
    let input_len = input.data.len();
    let result = match call {
        ArbDebugCalls::becomeChainOwner(_) => {
            handle_become_chain_owner(&mut input, &mut gas_used, ctx)
        }
        ArbDebugCalls::events(c) => handle_events(&mut input, &mut gas_used, ctx, c.flag, c.value),
        ArbDebugCalls::eventsView(_) => handle_events_view(&mut input, &mut gas_used, ctx),
        ArbDebugCalls::customRevert(c) => {
            gas_used = 0;
            crate::init_precompile_gas_pure(&mut gas_used, ctx, input_len);
            handle_custom_revert(&mut gas_used, ctx, c.number, gas_limit)
        }
        ArbDebugCalls::legacyError(_) => {
            gas_used = 0;
            crate::init_precompile_gas_pure(&mut gas_used, ctx, input_len);
            Err(ArbPrecompileError::empty_revert(gas_used).into())
        }
        ArbDebugCalls::panic(_) => {
            if let Some(r) = crate::check_method_version(
                ctx,
                gas_limit,
                arb_chainspec::arbos_version::ARBOS_VERSION_STYLUS,
                0,
            ) {
                return r;
            }
            panic!("called ArbDebug's debug-only Panic method")
        }
        ArbDebugCalls::overwriteContractCode(c) => {
            handle_overwrite_contract_code(&mut input, &mut gas_used, ctx, c.target, c.newCode)
        }
    };

    crate::gas_check(ctx, gas_limit, gas_used, result)
}

fn handle_become_chain_owner(
    input: &mut PrecompileInput<'_>,
    gas_used: &mut u64,
    ctx: &ArbPrecompileCtx,
) -> PrecompileResult {
    let caller = input.caller;
    let gas_limit = input.gas;

    input
        .internals_mut()
        .load_account(ARBOS_STATE_ADDRESS)
        .map_err(ArbPrecompileError::fatal)?;

    let internals = input.internals_mut();
    let arb_state = ctx
        .block
        .arbos_state(internals)
        .map_err(ArbPrecompileError::fatal)?;

    let was_member = arb_state
        .chain_owners
        .is_member(internals, caller)
        .map_err(ArbPrecompileError::fatal)?;
    crate::charge_storage_read(gas_used, ctx, SLOAD_GAS);

    if !was_member {
        arb_state
            .chain_owners
            .add(internals, caller)
            .map_err(ArbPrecompileError::fatal)?;
        crate::charge_storage_read(gas_used, ctx, 2 * SLOAD_GAS);
        crate::charge_storage_write(gas_used, ctx, 3 * SSTORE_GAS);
    }

    Ok(PrecompileOutput::new(
        (*gas_used).min(gas_limit),
        Vec::new().into(),
    ))
}

fn handle_events(
    input: &mut PrecompileInput<'_>,
    gas_used: &mut u64,
    ctx: &ArbPrecompileCtx,
    flag: bool,
    value: B256,
) -> PrecompileResult {
    let gas_limit = input.gas;
    let caller = input.caller;
    let value_received = input.value;

    input
        .internals_mut()
        .load_account(ARBOS_STATE_ADDRESS)
        .map_err(ArbPrecompileError::fatal)?;

    emit_basic_event(input, !flag, value);
    emit_mixed_event(input, flag, !flag, value, ARBDEBUG_ADDRESS, caller);

    let mut out = Vec::with_capacity(64);
    out.extend_from_slice(B256::left_padding_from(caller.as_slice()).as_slice());
    out.extend_from_slice(&value_received.to_be_bytes::<32>());

    let result_words = (out.len() as u64).div_ceil(32);
    let basic_log_gas = LOG_GAS + LOG_TOPIC_GAS * 2 + LOG_DATA_GAS * 32;
    let mixed_log_gas = LOG_GAS + LOG_TOPIC_GAS * 4 + LOG_DATA_GAS * 64;
    crate::charge_history_growth(gas_used, ctx, basic_log_gas + mixed_log_gas);
    crate::charge_computation(gas_used, ctx, COPY_GAS * result_words);
    Ok(PrecompileOutput::new(
        (*gas_used).min(gas_limit),
        out.into(),
    ))
}

fn handle_events_view(
    input: &mut PrecompileInput<'_>,
    gas_used: &mut u64,
    ctx: &ArbPrecompileCtx,
) -> PrecompileResult {
    // v < 11: view-method log writes are permitted; emit and succeed.
    // v >= 11: framework rejects with ErrWriteProtection.
    if ctx.block.arbos_version >= arb_chainspec::arbos_version::ARBOS_VERSION_11 {
        return Err(ArbPrecompileError::empty_revert(*gas_used).into());
    }

    let gas_limit = input.gas;
    let caller = input.caller;

    input
        .internals_mut()
        .load_account(ARBOS_STATE_ADDRESS)
        .map_err(ArbPrecompileError::fatal)?;

    let value = B256::ZERO;
    let flag = true;
    emit_basic_event(input, !flag, value);
    emit_mixed_event(input, flag, !flag, value, ARBDEBUG_ADDRESS, caller);

    let basic_log_gas = LOG_GAS + LOG_TOPIC_GAS * 2 + LOG_DATA_GAS * 32;
    let mixed_log_gas = LOG_GAS + LOG_TOPIC_GAS * 4 + LOG_DATA_GAS * 64;
    crate::charge_history_growth(gas_used, ctx, basic_log_gas + mixed_log_gas);

    Ok(PrecompileOutput::new(
        (*gas_used).min(gas_limit),
        Vec::new().into(),
    ))
}

fn handle_custom_revert(
    gas_used: &mut u64,
    ctx: &ArbPrecompileCtx,
    number: u64,
    gas_limit: u64,
) -> PrecompileResult {
    let payload = IArbDebug::Custom {
        _0: number,
        _1: "This spider family wards off bugs: /\\oo/\\ //\\(oo)//\\ /\\oo/\\".to_string(),
        _2: true,
    }
    .abi_encode();
    crate::sol_error_revert(gas_used, ctx, payload, gas_limit)
}

fn emit_basic_event(input: &mut PrecompileInput<'_>, flag: bool, value: B256) {
    let topic0 = IArbDebug::Basic::SIGNATURE_HASH;
    let topic1 = value;
    let mut data = [0u8; 32];
    if flag {
        data[31] = 1;
    }
    input.internals_mut().log(Log::new_unchecked(
        ARBDEBUG_ADDRESS,
        vec![topic0, topic1],
        Bytes::copy_from_slice(&data),
    ));
}

/// `ArbDebug.overwriteContractCode(address target, bytes newCode) -> bytes oldCode`.
/// Replaces the target account's runtime code with `newCode` and returns the
/// previous code, without any code-size or EIP-3541 checks (debug-only).
fn handle_overwrite_contract_code(
    input: &mut PrecompileInput<'_>,
    gas_used: &mut u64,
    ctx: &ArbPrecompileCtx,
    target: Address,
    new_code: Bytes,
) -> PrecompileResult {
    let gas_limit = input.gas;

    let old_code: Vec<u8> = match input.internals_mut().load_account_code(target) {
        Ok(state_load) => state_load
            .data
            .code()
            .map(|bc| bc.original_byte_slice().to_vec())
            .unwrap_or_default(),
        Err(e) => return Err(ArbPrecompileError::fatal(e).into()),
    };

    let bytecode = revm::bytecode::Bytecode::new_raw(new_code.clone());
    if let Err(e) = input.internals_mut().set_code(target, bytecode) {
        return Err(ArbPrecompileError::fatal(e).into());
    }

    // ABI-encode `bytes memory oldCode`: offset(0x20) | length(N) | data padded.
    let len = old_code.len();
    let padded_len = len.div_ceil(32) * 32;
    let mut out = Vec::with_capacity(64 + padded_len);
    out.extend_from_slice(&U256::from(32u64).to_be_bytes::<32>());
    out.extend_from_slice(&U256::from(len as u64).to_be_bytes::<32>());
    out.extend_from_slice(&old_code);
    out.resize(64 + padded_len, 0);

    let result_words = (out.len() as u64).div_ceil(32);
    crate::charge_computation(gas_used, ctx, COPY_GAS.saturating_mul(result_words));
    Ok(PrecompileOutput::new(
        (*gas_used).min(gas_limit),
        out.into(),
    ))
}

fn emit_mixed_event(
    input: &mut PrecompileInput<'_>,
    flag1: bool,
    flag2: bool,
    value: B256,
    addr1: Address,
    addr2: Address,
) {
    let topic0 = IArbDebug::Mixed::SIGNATURE_HASH;
    let mut t1 = [0u8; 32];
    if flag1 {
        t1[31] = 1;
    }
    let topic1 = B256::from(t1);
    let topic2 = value;
    let topic3 = B256::left_padding_from(addr2.as_slice());
    let mut data = Vec::with_capacity(64);
    let mut flag2_word = [0u8; 32];
    if flag2 {
        flag2_word[31] = 1;
    }
    data.extend_from_slice(&flag2_word);
    data.extend_from_slice(B256::left_padding_from(addr1.as_slice()).as_slice());
    input.internals_mut().log(Log::new_unchecked(
        ARBDEBUG_ADDRESS,
        vec![topic0, topic1, topic2, topic3],
        Bytes::copy_from_slice(&data),
    ));
}
