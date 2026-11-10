// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
use std::sync::Arc;

use alloy_evm::precompiles::{DynPrecompile, PrecompileInput};
use alloy_primitives::{Address, B256, Log, U256};
use alloy_sol_types::{SolCall, SolError, SolEvent, SolInterface};
use arb_chainspec::arbos_version::ARBOS_VERSION_70;
use arb_context::ArbPrecompileCtx;
use arb_storage::{
    ARBOS_STATE_ADDRESS, STORAGE_READ_GAS, STORAGE_WRITE_GAS, STORAGE_WRITE_ZERO_GAS,
};
use arb_stylus::{
    StylusError, activate_program, decompress_wasm, fragment_read_gas, get_wasm_from_root,
    is_stylus_deployable, is_stylus_fragment, is_stylus_root,
};
use arbos::{
    address_set::AddressSet,
    programs::{Program, Programs, hours_since_arbitrum, hours_to_age, params::StylusParams},
};
use revm::precompile::PrecompileOutput;

use crate::{
    ArbPrecompileError, ArbPrecompileResult, charge_precompile_gas, check_method_version,
    gas::{COLD_ACCOUNT_GAS, COPY_WORD_GAS, LOG_DATA_GAS, LOG_GAS, LOG_TOPIC_GAS, WARM_SLOAD_GAS},
    init_precompile_gas,
    interfaces::IArbWasm,
    revert_sol_error,
};

/// ArbWasm precompile address (0x71).
pub const ARBWASM_ADDRESS: Address = Address::new([
    0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00,
    0x00, 0x00, 0x00, 0x71,
]);

const FRAMEWORK_GAS_PROGRAM_ADDR: u64 = COPY_WORD_GAS + STORAGE_READ_GAS;
const PROGRAM_LOOKUP_GAS: u64 =
    FRAMEWORK_GAS_PROGRAM_ADDR + WARM_SLOAD_GAS + COLD_ACCOUNT_GAS + STORAGE_READ_GAS;

const MAX_PERMITTED_MEMBERS: u64 = 65_536;

const MIN_INIT_GAS_UNITS: u64 = 128;
const MIN_CACHED_GAS_UNITS: u64 = 32;
const COST_SCALAR_PERCENT: u64 = 2;

pub fn create_arbwasm_precompile(ctx: Arc<ArbPrecompileCtx>) -> DynPrecompile {
    crate::arb_precompile("arbwasm", move |input| handler(input, &ctx))
}

fn handler(mut input: PrecompileInput<'_>, ctx: &ArbPrecompileCtx) -> ArbPrecompileResult {
    let gas_limit = input.gas;

    let call = match IArbWasm::ArbWasmCalls::abi_decode(input.data) {
        Ok(c) => c,
        Err(_) => return crate::burn_all_revert(gas_limit),
    };

    if let Some(r) = crate::reject_nonpayable_value(
        input.value,
        input.data,
        gas_limit,
        &[[0x58, 0xc7, 0x80, 0xc2], [0xc6, 0x89, 0xba, 0xd5]],
    ) {
        return r;
    }
    if let Some(r) = crate::reject_static_write(
        input.is_static,
        input.data,
        gas_limit,
        &[
            [0x58, 0xc7, 0x80, 0xc2],
            [0xc6, 0x89, 0xba, 0xd5],
            IArbWasm::deactivateCodehashCall::SELECTOR,
        ],
    ) {
        return r;
    }
    if let Some(r) = crate::reject_delegate_nonpure(
        input.target_address != input.bytecode_address,
        input.data,
        gas_limit,
        &[],
    ) {
        return r;
    }

    use IArbWasm::ArbWasmCalls as Calls;
    match &call {
        Calls::activateProgram(c) => return handle_activate_program(input, ctx, c.program),
        Calls::codehashKeepalive(c) => return handle_codehash_keepalive(input, ctx, c.codehash),
        _ => {}
    }

    let mut gas_used = 0u64;
    init_precompile_gas(&mut gas_used, input.data.len());

    let result = match call {
        Calls::stylusVersion(_) => {
            let params = load_params(&mut input, &mut gas_used, ctx)?;
            ok_u256(&mut gas_used, input.gas, U256::from(params.version))
        }
        Calls::inkPrice(_) => {
            let params = load_params(&mut input, &mut gas_used, ctx)?;
            ok_u256(&mut gas_used, input.gas, U256::from(params.ink_price))
        }
        Calls::maxStackDepth(_) => {
            let params = load_params(&mut input, &mut gas_used, ctx)?;
            ok_u256(&mut gas_used, input.gas, U256::from(params.max_stack_depth))
        }
        Calls::freePages(_) => {
            let params = load_params(&mut input, &mut gas_used, ctx)?;
            ok_u256(&mut gas_used, input.gas, U256::from(params.free_pages))
        }
        Calls::pageGas(_) => {
            let params = load_params(&mut input, &mut gas_used, ctx)?;
            ok_u256(&mut gas_used, input.gas, U256::from(params.page_gas))
        }
        Calls::pageRamp(_) => {
            let params = load_params(&mut input, &mut gas_used, ctx)?;
            ok_u256(&mut gas_used, input.gas, U256::from(params.page_ramp))
        }
        Calls::pageLimit(_) => {
            let params = load_params(&mut input, &mut gas_used, ctx)?;
            ok_u256(&mut gas_used, input.gas, U256::from(params.page_limit))
        }
        Calls::minInitGas(_) => {
            let params = load_params(&mut input, &mut gas_used, ctx)?;
            if ctx.block.arbos_version
                < arb_chainspec::arbos_version::ARBOS_VERSION_STYLUS_CHARGING_FIXES
            {
                let pre_revert_gas = (STORAGE_READ_GAS + WARM_SLOAD_GAS).min(input.gas);
                return Ok(PrecompileOutput::revert(
                    pre_revert_gas,
                    Default::default(),
                    0,
                ));
            }
            let init = (params.min_init_gas as u64).saturating_mul(MIN_INIT_GAS_UNITS);
            let cached = (params.min_cached_init_gas as u64).saturating_mul(MIN_CACHED_GAS_UNITS);
            ok_two_u256(
                &mut gas_used,
                input.gas,
                U256::from(init),
                U256::from(cached),
            )
        }
        Calls::initCostScalar(_) => {
            let params = load_params(&mut input, &mut gas_used, ctx)?;
            let scalar = params.init_cost_scalar as u64;
            ok_u256(
                &mut gas_used,
                input.gas,
                U256::from(scalar.saturating_mul(COST_SCALAR_PERCENT)),
            )
        }
        Calls::expiryDays(_) => {
            let params = load_params(&mut input, &mut gas_used, ctx)?;
            ok_u256(&mut gas_used, input.gas, U256::from(params.expiry_days))
        }
        Calls::keepaliveDays(_) => {
            let params = load_params(&mut input, &mut gas_used, ctx)?;
            ok_u256(&mut gas_used, input.gas, U256::from(params.keepalive_days))
        }
        Calls::blockCacheSize(_) => {
            let params = load_params(&mut input, &mut gas_used, ctx)?;
            ok_u256(
                &mut gas_used,
                input.gas,
                U256::from(params.block_cache_size),
            )
        }
        Calls::activationGas(_) => {
            if let Some(r) = crate::check_method_version(
                ctx,
                input.gas,
                arb_chainspec::arbos_version::ARBOS_VERSION_59,
                0,
            ) {
                return r;
            }
            load_arbos(&mut input)?;
            let internals = input.internals_mut();
            let arb_state = ctx
                .block
                .arbos_state(internals)
                .map_err(ArbPrecompileError::fatal)?;
            let gas = arb_state
                .programs
                .activation_gas(internals)
                .map_err(ArbPrecompileError::fatal)?;
            charge_precompile_gas(&mut gas_used, STORAGE_READ_GAS);
            ok_u256(&mut gas_used, input.gas, U256::from(gas))
        }
        Calls::codehashVersion(c) => {
            const LOOKUP_GAS: u64 =
                STORAGE_READ_GAS + WARM_SLOAD_GAS + STORAGE_READ_GAS + COPY_WORD_GAS;

            let (params, program) =
                load_params_and_program(&mut input, ctx, &mut gas_used, c.codehash)?;
            if let Err(r) = validate_active_program(
                &program,
                params.version,
                params.expiry_days,
                input.gas,
                LOOKUP_GAS,
            ) {
                return r;
            }
            ok_u256(&mut gas_used, input.gas, U256::from(program.version))
        }
        Calls::codehashAsmSize(c) => {
            const LOOKUP_GAS: u64 =
                STORAGE_READ_GAS + WARM_SLOAD_GAS + STORAGE_READ_GAS + COPY_WORD_GAS;

            let (params, program) =
                load_params_and_program(&mut input, ctx, &mut gas_used, c.codehash)?;
            if let Err(r) = validate_active_program(
                &program,
                params.version,
                params.expiry_days,
                input.gas,
                LOOKUP_GAS,
            ) {
                return r;
            }
            ok_u256(&mut gas_used, input.gas, U256::from(program.asm_size()))
        }
        Calls::programVersion(c) => {
            let codehash = get_account_codehash(&mut input, &mut gas_used, c.program)?;
            let (params, program) =
                load_params_and_program(&mut input, ctx, &mut gas_used, codehash)?;
            if let Err(r) = validate_active_program(
                &program,
                params.version,
                params.expiry_days,
                input.gas,
                PROGRAM_LOOKUP_GAS,
            ) {
                return r;
            }
            ok_u256(&mut gas_used, input.gas, U256::from(program.version))
        }
        Calls::programInitGas(c) => {
            let codehash = get_account_codehash(&mut input, &mut gas_used, c.program)?;
            let (params, program) =
                load_params_and_program(&mut input, ctx, &mut gas_used, codehash)?;
            if let Err(r) = validate_active_program(
                &program,
                params.version,
                params.expiry_days,
                input.gas,
                PROGRAM_LOOKUP_GAS,
            ) {
                return r;
            }

            let mut init_gas = program.init_gas(&params);
            let cached_gas = program.cached_gas(&params);
            if params.version > 1 {
                init_gas = init_gas.saturating_add(cached_gas);
            }

            ok_two_u256(
                &mut gas_used,
                input.gas,
                U256::from(init_gas),
                U256::from(cached_gas),
            )
        }
        Calls::programMemoryFootprint(c) => {
            let codehash = get_account_codehash(&mut input, &mut gas_used, c.program)?;
            let (params, program) =
                load_params_and_program(&mut input, ctx, &mut gas_used, codehash)?;
            if let Err(r) = validate_active_program(
                &program,
                params.version,
                params.expiry_days,
                input.gas,
                PROGRAM_LOOKUP_GAS,
            ) {
                return r;
            }
            ok_u256(&mut gas_used, input.gas, U256::from(program.footprint))
        }
        Calls::programTimeLeft(c) => {
            let codehash = get_account_codehash(&mut input, &mut gas_used, c.program)?;
            let (params, program) =
                load_params_and_program(&mut input, ctx, &mut gas_used, codehash)?;
            if let Err(r) = validate_active_program(
                &program,
                params.version,
                params.expiry_days,
                input.gas,
                PROGRAM_LOOKUP_GAS,
            ) {
                return r;
            }

            let expiry_seconds = (params.expiry_days as u64) * 24 * 3600;
            let time_left = expiry_seconds.saturating_sub(program.age_seconds);
            ok_u256(&mut gas_used, input.gas, U256::from(time_left))
        }
        Calls::deactivateCodehash(call) => {
            if let Some(method_not_active_revert) =
                check_method_version(ctx, input.gas, ARBOS_VERSION_70, 0)
            {
                return method_not_active_revert;
            }
            handle_deactivate_codehash(&mut input, ctx, &mut gas_used, call.codehash)
        }
        Calls::isActivator(call) => {
            if let Some(method_not_active_revert) =
                check_method_version(ctx, input.gas, ARBOS_VERSION_70, 0)
            {
                return method_not_active_revert;
            }
            handle_is_permitted(
                &mut input,
                ctx,
                &mut gas_used,
                ProgramPermission::Activate,
                call.account,
            )
        }
        Calls::allActivators(_) => {
            if let Some(method_not_active_revert) =
                check_method_version(ctx, input.gas, ARBOS_VERSION_70, 0)
            {
                return method_not_active_revert;
            }
            handle_all_permitted(&mut input, ctx, &mut gas_used, ProgramPermission::Activate)
        }
        Calls::isDeactivator(call) => {
            if let Some(method_not_active_revert) =
                check_method_version(ctx, input.gas, ARBOS_VERSION_70, 0)
            {
                return method_not_active_revert;
            }
            handle_is_permitted(
                &mut input,
                ctx,
                &mut gas_used,
                ProgramPermission::Deactivate,
                call.account,
            )
        }
        Calls::allDeactivators(_) => {
            if let Some(method_not_active_revert) =
                check_method_version(ctx, input.gas, ARBOS_VERSION_70, 0)
            {
                return method_not_active_revert;
            }
            handle_all_permitted(
                &mut input,
                ctx,
                &mut gas_used,
                ProgramPermission::Deactivate,
            )
        }
        Calls::activateProgram(_) | Calls::codehashKeepalive(_) => unreachable!(),
    };
    crate::gas_check(ctx, input.gas, gas_used, result)
}

// ── Helpers ──────────────────────────────────────────────────────────

fn load_arbos(input: &mut PrecompileInput<'_>) -> Result<(), ArbPrecompileError> {
    input
        .internals_mut()
        .load_account(ARBOS_STATE_ADDRESS)
        .map_err(ArbPrecompileError::fatal)?;
    Ok(())
}

/// Load the active Stylus parameters. The framework's OpenArbosState SLOAD is
/// already charged by `init_precompile_gas`; here we only add the warm follow-up
/// access for the params slot.
fn load_params(
    input: &mut PrecompileInput<'_>,
    gas_used: &mut u64,
    ctx: &ArbPrecompileCtx,
) -> Result<StylusParams, ArbPrecompileError> {
    load_arbos(input)?;
    let internals = input.internals_mut();
    let arb_state = ctx
        .block
        .arbos_state(internals)
        .map_err(ArbPrecompileError::fatal)?;
    let params = arb_state
        .programs
        .params(internals)
        .map_err(ArbPrecompileError::fatal)?;
    charge_precompile_gas(gas_used, crate::gas::WARM_SLOAD_GAS);
    Ok(params)
}

fn load_params_and_program(
    input: &mut PrecompileInput<'_>,
    ctx: &ArbPrecompileCtx,
    gas_used: &mut u64,
    codehash: B256,
) -> Result<(StylusParams, Program), ArbPrecompileError> {
    load_arbos(input)?;
    let time = ctx.block.block_timestamp;
    let internals = input.internals_mut();
    let arb_state = ctx
        .block
        .arbos_state(internals)
        .map_err(ArbPrecompileError::fatal)?;
    let params = arb_state
        .programs
        .params(internals)
        .map_err(ArbPrecompileError::fatal)?;
    let program = arb_state
        .programs
        .get_program(internals, codehash, time)
        .map_err(ArbPrecompileError::fatal)?;
    // params (warm, computation) + program slot (one SLOAD).
    charge_precompile_gas(gas_used, crate::gas::WARM_SLOAD_GAS);
    charge_precompile_gas(gas_used, STORAGE_READ_GAS);
    Ok((params, program))
}

/// Read an account's code hash, charging the per-lookup code-hash storage read.
fn get_account_codehash(
    input: &mut PrecompileInput<'_>,
    gas_used: &mut u64,
    address: Address,
) -> Result<B256, ArbPrecompileError> {
    let codehash = crate::without_access_list_effect(input.internals_mut(), |internals| {
        Ok::<_, ArbPrecompileError>(
            internals
                .load_account(address)
                .map_err(ArbPrecompileError::fatal)?
                .data
                .info
                .code_hash,
        )
    })?;
    charge_precompile_gas(gas_used, COLD_ACCOUNT_GAS);
    Ok(codehash)
}

/// Returns ProgramNotActivated, ProgramNeedsUpgrade(progV, paramsV),
/// or ProgramExpired(ageSeconds), in that order. `lookup_gas` is the
/// method's argsCost + state-access charges (everything except the
/// result-copy cost). The revert charges `lookup_gas + COPY_WORD_GAS * words`
/// where `words` is rounded up from the actual error payload length.
fn validate_active_program(
    program: &Program,
    params_version: u16,
    expiry_days: u16,
    gas_limit: u64,
    lookup_gas: u64,
) -> Result<(), ArbPrecompileResult> {
    if program.version == 0 {
        let data = IArbWasm::ProgramNotActivated {}.abi_encode();
        return Err(revert_with_payload(data, lookup_gas, gas_limit));
    }
    if program.version != params_version {
        let data = IArbWasm::ProgramNeedsUpgrade {
            version: program.version,
            stylusVersion: params_version,
        }
        .abi_encode();
        return Err(revert_with_payload(data, lookup_gas, gas_limit));
    }
    let expiry_seconds = (expiry_days as u64).saturating_mul(86_400);
    if program.age_seconds > expiry_seconds {
        let data = IArbWasm::ProgramExpired {
            ageInSeconds: program.age_seconds,
        }
        .abi_encode();
        return Err(revert_with_payload(data, lookup_gas, gas_limit));
    }
    Ok(())
}

/// Revert with `lookup_gas + CopyGas * ceil(payload_len / 32)` charged.
fn revert_with_payload(payload: Vec<u8>, lookup_gas: u64, gas_limit: u64) -> ArbPrecompileResult {
    let result_cost = COPY_WORD_GAS.saturating_mul((payload.len() as u64).div_ceil(32));
    let gas_used = lookup_gas.saturating_add(result_cost);
    Ok(PrecompileOutput::revert(
        gas_used.min(gas_limit),
        payload.into(),
        0,
    ))
}

/// Return a single `uint256` view result. Charges the result-copy as
/// computation and returns whatever the gas accumulator currently holds.
fn ok_u256(gas_used: &mut u64, gas_limit: u64, value: U256) -> ArbPrecompileResult {
    charge_precompile_gas(gas_used, COPY_WORD_GAS);
    Ok(PrecompileOutput::new(
        (*gas_used).min(gas_limit),
        value.to_be_bytes::<32>().to_vec().into(),
        0,
    ))
}

fn ok_two_u256(gas_used: &mut u64, gas_limit: u64, a: U256, b: U256) -> ArbPrecompileResult {
    let mut out = Vec::with_capacity(64);
    out.extend_from_slice(&a.to_be_bytes::<32>());
    out.extend_from_slice(&b.to_be_bytes::<32>());
    charge_precompile_gas(gas_used, 2 * COPY_WORD_GAS);
    Ok(PrecompileOutput::new(
        (*gas_used).min(gas_limit),
        out.into(),
        0,
    ))
}

fn div_ceil(a: u64, b: u64) -> u64 {
    a.div_ceil(b)
}

#[derive(Clone, Copy)]
enum ProgramPermission {
    Activate,
    Deactivate,
}

fn permission_set<'s, 'a, D>(
    programs: &'s Programs<'a, D>,
    permission: ProgramPermission,
) -> &'s AddressSet<'a, D> {
    match permission {
        ProgramPermission::Activate => &programs.activators,
        ProgramPermission::Deactivate => &programs.deactivators,
    }
}

fn handle_is_permitted(
    input: &mut PrecompileInput<'_>,
    ctx: &ArbPrecompileCtx,
    gas_used: &mut u64,
    permission: ProgramPermission,
    account: Address,
) -> ArbPrecompileResult {
    load_arbos(input)?;
    let gas_limit = input.gas;
    let internals = input.internals_mut();
    let arb_state = ctx
        .block
        .arbos_state(internals)
        .map_err(ArbPrecompileError::fatal)?;
    let is_member = permission_set(&arb_state.programs, permission)
        .is_member(internals, account)
        .map_err(ArbPrecompileError::fatal)?;
    charge_precompile_gas(gas_used, STORAGE_READ_GAS);
    ok_u256(gas_used, gas_limit, U256::from(is_member))
}

fn handle_all_permitted(
    input: &mut PrecompileInput<'_>,
    ctx: &ArbPrecompileCtx,
    gas_used: &mut u64,
    permission: ProgramPermission,
) -> ArbPrecompileResult {
    load_arbos(input)?;
    let gas_limit = input.gas;
    let internals = input.internals_mut();
    let arb_state = ctx
        .block
        .arbos_state(internals)
        .map_err(ArbPrecompileError::fatal)?;
    let members = permission_set(&arb_state.programs, permission)
        .all_members(internals, MAX_PERMITTED_MEMBERS)
        .map_err(ArbPrecompileError::fatal)?;
    let count = members.len() as u64;

    let mut output = Vec::with_capacity(64 + members.len() * 32);
    output.extend_from_slice(&U256::from(32u64).to_be_bytes::<32>());
    output.extend_from_slice(&U256::from(count).to_be_bytes::<32>());
    for member in &members {
        output.extend_from_slice(member.into_word().as_slice());
    }

    charge_precompile_gas(gas_used, (1 + count) * STORAGE_READ_GAS);
    charge_precompile_gas(gas_used, COPY_WORD_GAS * (output.len() as u64).div_ceil(32));
    Ok(PrecompileOutput::new(
        (*gas_used).min(gas_limit),
        output.into(),
        0,
    ))
}

fn handle_deactivate_codehash(
    input: &mut PrecompileInput<'_>,
    ctx: &ArbPrecompileCtx,
    gas_used: &mut u64,
    codehash: B256,
) -> ArbPrecompileResult {
    let caller = input.caller;
    let gas_limit = input.gas;
    load_arbos(input)?;
    let program = {
        let internals = input.internals_mut();
        let arb_state = ctx
            .block
            .arbos_state(internals)
            .map_err(ArbPrecompileError::fatal)?;
        let is_deactivator = arb_state
            .programs
            .deactivators
            .is_member(internals, caller)
            .map_err(ArbPrecompileError::fatal)?;
        charge_precompile_gas(gas_used, STORAGE_READ_GAS);
        let permitted = is_deactivator || {
            charge_precompile_gas(gas_used, STORAGE_READ_GAS);
            arb_state
                .chain_owners
                .is_member(internals, caller)
                .map_err(ArbPrecompileError::fatal)?
        };
        if !permitted {
            return revert_sol_error(
                gas_used,
                IArbWasm::ProgramDeactivationNotPermitted { caller }.abi_encode(),
                gas_limit,
            );
        }
        let program = arb_state
            .programs
            .get_program(internals, codehash, ctx.block.block_timestamp)
            .map_err(ArbPrecompileError::fatal)?;
        charge_precompile_gas(gas_used, STORAGE_READ_GAS);
        program
    };
    if program.version == 0 {
        return revert_sol_error(
            gas_used,
            IArbWasm::ProgramNotActivated {}.abi_encode(),
            gas_limit,
        );
    }

    charge_precompile_gas(gas_used, LOG_GAS + 3 * LOG_TOPIC_GAS);
    input.internals_mut().log(Log::new_unchecked(
        ARBWASM_ADDRESS,
        vec![
            IArbWasm::ProgramDeactivated::SIGNATURE_HASH,
            caller.into_word(),
            codehash,
        ],
        Default::default(),
    ));

    {
        let internals = input.internals_mut();
        let arb_state = ctx
            .block
            .arbos_state(internals)
            .map_err(ArbPrecompileError::fatal)?;
        arb_state
            .programs
            .clear_program(internals, codehash)
            .map_err(ArbPrecompileError::fatal)?;
    }
    // Go reads the module hash before clearing it and the program, even when the program is
    // not cached, so that read is charged here although Rust never reads it.
    charge_precompile_gas(gas_used, STORAGE_READ_GAS + 2 * STORAGE_WRITE_ZERO_GAS);
    if program.cached {
        charge_precompile_gas(gas_used, program.init_cost as u64);
    }

    Ok(PrecompileOutput::new(
        (*gas_used).min(gas_limit),
        Vec::new().into(),
        0,
    ))
}

fn handle_activate_program(
    mut input: PrecompileInput<'_>,
    ctx: &ArbPrecompileCtx,
    program_address: Address,
) -> ArbPrecompileResult {
    const ACTIVATION_UPFRONT_GAS: u64 = 1_659_168;

    let mut gas_used = 0u64;
    let args_cost = COPY_WORD_GAS * (input.data.len() as u64).saturating_sub(4).div_ceil(32);
    charge_precompile_gas(&mut gas_used, args_cost);
    charge_precompile_gas(&mut gas_used, STORAGE_READ_GAS);

    if ctx.block.arbos_version >= ARBOS_VERSION_70 {
        let caller = input.caller;
        let code_hash = get_account_codehash(&mut input, &mut gas_used, program_address)?;
        load_arbos(&mut input)?;
        let internals = input.internals_mut();
        let arb_state = ctx
            .block
            .arbos_state(internals)
            .map_err(ArbPrecompileError::fatal)?;
        let params = arb_state
            .programs
            .params(internals)
            .map_err(ArbPrecompileError::fatal)?;
        let (version, expired, _) = arb_state
            .programs
            .program_exists(internals, code_hash, ctx.block.block_timestamp, &params)
            .map_err(ArbPrecompileError::fatal)?;
        charge_precompile_gas(&mut gas_used, WARM_SLOAD_GAS + STORAGE_READ_GAS);
        // Anyone may reactivate a live program, but only an activator may activate a new or
        // expired one.
        let permitted = if version != 0 && !expired {
            true
        } else {
            charge_precompile_gas(&mut gas_used, STORAGE_READ_GAS);
            arb_state
                .programs
                .activators
                .is_member(internals, caller)
                .map_err(ArbPrecompileError::fatal)?
        };
        if !permitted {
            return revert_sol_error(
                &mut gas_used,
                IArbWasm::ProgramActivationNotPermitted { caller }.abi_encode(),
                input.gas,
            );
        }
    }

    if ctx.block.arbos_version >= arb_chainspec::arbos_version::ARBOS_VERSION_59 {
        load_arbos(&mut input)?;
        let internals = input.internals_mut();
        let arb_state = ctx
            .block
            .arbos_state(internals)
            .map_err(ArbPrecompileError::fatal)?;
        let activation_gas = arb_state
            .programs
            .activation_gas(internals)
            .map_err(ArbPrecompileError::fatal)?;
        charge_precompile_gas(&mut gas_used, STORAGE_READ_GAS);
        // The configurable activation gas is burned up front (default 0).
        charge_precompile_gas(&mut gas_used, activation_gas);
    }

    charge_precompile_gas(&mut gas_used, ACTIVATION_UPFRONT_GAS);

    let (code_hash, code_bytes) =
        crate::without_access_list_effect(input.internals_mut(), |internals| {
            let code_hash = internals
                .load_account(program_address)
                .map_err(ArbPrecompileError::fatal)?
                .data
                .info
                .code_hash;
            let code_bytes = internals
                .load_account_code(program_address)
                .map_err(ArbPrecompileError::fatal)?
                .data
                .code()
                .map(|c| c.original_bytes())
                .unwrap_or_default()
                .to_vec();
            Ok::<_, ArbPrecompileError>((code_hash, code_bytes))
        })?;

    load_arbos(&mut input)?;
    let time = ctx.block.block_timestamp;
    charge_precompile_gas(&mut gas_used, WARM_SLOAD_GAS);
    let (params, existing_program) = {
        let internals = input.internals_mut();
        let arb_state = ctx
            .block
            .arbos_state(internals)
            .map_err(ArbPrecompileError::fatal)?;
        let params = arb_state
            .programs
            .params(internals)
            .map_err(ArbPrecompileError::fatal)?;
        let existing = arb_state
            .programs
            .get_program(internals, code_hash, time)
            .map_err(ArbPrecompileError::fatal)?;
        (params, existing)
    };
    charge_precompile_gas(&mut gas_used, STORAGE_READ_GAS);

    // An already-current program short-circuits before reconstructing its WASM,
    // so a fragmented root is not billed for fragment reads it never needs.
    if existing_program.version == params.version
        && existing_program.age_seconds <= (params.expiry_days as u64) * 86400
    {
        return revert_sol_error(
            &mut gas_used,
            IArbWasm::ProgramUpToDate {}.abi_encode(),
            input.gas,
        );
    }

    if code_bytes.is_empty() {
        return revert_sol_error(
            &mut gas_used,
            IArbWasm::ProgramNotWasm {}.abi_encode(),
            input.gas,
        );
    }
    if !is_stylus_deployable(&code_bytes, ctx.block.arbos_version) {
        let arbos_v = ctx.block.arbos_version;
        if arbos_v < arb_chainspec::arbos_version::ARBOS_VERSION_STYLUS_CONTRACT_LIMIT
            || is_stylus_fragment(&code_bytes)
        {
            return Ok(PrecompileOutput::revert(
                gas_used.min(input.gas),
                Default::default(),
                0,
            ));
        }
        return revert_sol_error(
            &mut gas_used,
            IArbWasm::ProgramNotWasm {}.abi_encode(),
            input.gas,
        );
    }

    // A root program's WASM lives in fragment contracts referenced by the root;
    // reconstruct it, charging each fragment read and enforcing the size and
    // count limits. A classic program decompresses inline.
    let gas_limit = input.gas;
    let wasm_result = if is_stylus_root(&code_bytes) {
        let max_wasm_size = params.max_wasm_size;
        let max_fragment_count = params.max_fragment_count;
        get_wasm_from_root(
            &code_bytes,
            max_wasm_size,
            max_fragment_count,
            true,
            |addr| {
                let (warm, code) = {
                    let load = input
                        .internals_mut()
                        .load_account_code(addr)
                        .map_err(|err| StylusError::Activation(format!("{err}")))?;
                    let code = load
                        .data
                        .code()
                        .map(|c| c.original_bytes())
                        .unwrap_or_default()
                        .to_vec();
                    (!load.is_cold, code)
                };
                // Fail before charging the actual read unless a max-sized
                // fragment read is affordable; out of gas consumes all of it.
                if gas_limit.saturating_sub(gas_used)
                    < fragment_read_gas(warm, ctx.block.code_size_limit as u64)
                {
                    gas_used = gas_limit;
                    return Err(StylusError::InvalidProgram("out of gas reading fragment"));
                }
                charge_precompile_gas(&mut gas_used, fragment_read_gas(warm, code.len() as u64));
                Ok(code)
            },
        )
    } else {
        decompress_wasm(&code_bytes)
    };
    let wasm = match wasm_result {
        Ok(w) => w,
        Err(_) => {
            // Reconstruction and decompression failures surface as non-solidity
            // errors, which revert with empty data and no result-copy charge.
            return Ok(PrecompileOutput::revert(
                gas_used.min(input.gas),
                Default::default(),
                0,
            ));
        }
    };

    let was_cached = existing_program.cached;

    let gas_available = input.gas.saturating_sub(gas_used);
    let mut gas_for_prover = gas_available;

    let info = match activate_program(
        &wasm,
        code_hash.as_ref(),
        params.version,
        ctx.block.arbos_version,
        params.page_limit,
        ctx.block.allow_debug_precompiles,
        &mut gas_for_prover,
    ) {
        Ok(info) => info,
        Err(_) => {
            charge_precompile_gas(&mut gas_used, gas_available);
            return Err(ArbPrecompileError::empty_revert(gas_used));
        }
    };

    let prover_gas_used = gas_available.saturating_sub(gas_for_prover);
    charge_precompile_gas(&mut gas_used, prover_gas_used);

    // Re-activating a cached program reads its previous module hash so the stale
    // cache entry can be evicted before the new one is stored.
    if was_cached {
        let _prev_module_hash = {
            let internals = input.internals_mut();
            let arb_state = ctx
                .block
                .arbos_state(internals)
                .map_err(ArbPrecompileError::fatal)?;
            arb_state
                .programs
                .get_module_hash(internals, code_hash)
                .map_err(ArbPrecompileError::fatal)?
        };
        charge_precompile_gas(&mut gas_used, STORAGE_READ_GAS);
    }

    {
        let internals = input.internals_mut();
        let arb_state = ctx
            .block
            .arbos_state(internals)
            .map_err(ArbPrecompileError::fatal)?;
        arb_state
            .programs
            .set_module_hash(internals, code_hash, info.module_hash)
            .map_err(ArbPrecompileError::fatal)?;
    }
    charge_precompile_gas(&mut gas_used, STORAGE_WRITE_GAS);

    let data_fee = {
        let internals = input.internals_mut();
        let arb_state = ctx
            .block
            .arbos_state(internals)
            .map_err(ArbPrecompileError::fatal)?;
        arb_state
            .programs
            .data_pricer
            .update_model(internals, info.asm_estimate, time)
            .map_err(ArbPrecompileError::fatal)?
    };
    charge_precompile_gas(&mut gas_used, 5 * STORAGE_READ_GAS);
    charge_precompile_gas(&mut gas_used, 2 * STORAGE_WRITE_GAS);

    let estimate_kb = div_ceil(info.asm_estimate as u64, 1024).min(0xFF_FFFF) as u32;
    let new_program = Program {
        version: params.version,
        init_cost: info.init_gas,
        cached_cost: info.cached_init_gas,
        footprint: info.footprint,
        asm_estimate_kb: estimate_kb,
        activated_at: hours_since_arbitrum(time),
        age_seconds: 0,
        cached: was_cached,
    };
    {
        let internals = input.internals_mut();
        let arb_state = ctx
            .block
            .arbos_state(internals)
            .map_err(ArbPrecompileError::fatal)?;
        arb_state
            .programs
            .set_program(internals, code_hash, new_program)
            .map_err(ArbPrecompileError::fatal)?;
    }
    charge_precompile_gas(&mut gas_used, STORAGE_WRITE_GAS);

    let stashed_outer_value = ctx.stylus_call_value();
    let inner_call_value = input.value;
    let effective_value = if inner_call_value > U256::ZERO {
        inner_call_value
    } else {
        stashed_outer_value
    };
    if effective_value < data_fee {
        return revert_sol_error(
            &mut gas_used,
            IArbWasm::ProgramInsufficientValue {
                have: effective_value,
                want: data_fee,
            }
            .abi_encode(),
            input.gas,
        );
    }

    if inner_call_value > U256::ZERO {
        let caller = input.caller;
        let network_addr = {
            let internals = input.internals_mut();
            let arb_state = ctx
                .block
                .arbos_state(internals)
                .map_err(ArbPrecompileError::fatal)?;
            arb_state
                .network_fee_account(internals)
                .map_err(ArbPrecompileError::fatal)?
        };
        charge_precompile_gas(&mut gas_used, STORAGE_READ_GAS);
        let _ = input
            .internals_mut()
            .transfer(ARBWASM_ADDRESS, network_addr, data_fee);
        let repay = inner_call_value.saturating_sub(data_fee);
        if repay > U256::ZERO {
            let _ = input
                .internals_mut()
                .transfer(ARBWASM_ADDRESS, caller, repay);
        }
        ctx.set_stylus_activation_addr(Some(program_address));
    } else {
        charge_precompile_gas(&mut gas_used, STORAGE_READ_GAS);
        ctx.set_stylus_activation_addr(Some(program_address));
        ctx.set_stylus_activation_data_fee(data_fee);
    }

    let event_topic = IArbWasm::ProgramActivated::SIGNATURE_HASH;
    let mut event_data = Vec::with_capacity(128);
    event_data.extend_from_slice(&info.module_hash.0);
    event_data.extend_from_slice(&[0u8; 12]);
    event_data.extend_from_slice(program_address.as_slice());
    event_data.extend_from_slice(&data_fee.to_be_bytes::<32>());
    let mut ver = [0u8; 32];
    ver[30..32].copy_from_slice(&params.version.to_be_bytes());
    event_data.extend_from_slice(&ver);
    let event_gas = 3 * LOG_TOPIC_GAS + LOG_DATA_GAS * event_data.len() as u64;
    charge_precompile_gas(&mut gas_used, event_gas);
    input.internals_mut().log(Log::new_unchecked(
        ARBWASM_ADDRESS,
        vec![event_topic, code_hash],
        event_data.into(),
    ));

    let return_data = {
        let mut output = Vec::with_capacity(64);
        let mut ver_out = [0u8; 32];
        ver_out[30..32].copy_from_slice(&params.version.to_be_bytes());
        output.extend_from_slice(&ver_out);
        output.extend_from_slice(&data_fee.to_be_bytes::<32>());
        output
    };
    let return_gas = COPY_WORD_GAS * (return_data.len() as u64).div_ceil(32);
    charge_precompile_gas(&mut gas_used, return_gas);

    if gas_used > input.gas {
        return Err(ArbPrecompileError::OutOfGas);
    }
    Ok(PrecompileOutput::new(gas_used, return_data.into(), 0))
}

fn handle_codehash_keepalive(
    mut input: PrecompileInput<'_>,
    ctx: &ArbPrecompileCtx,
    codehash: B256,
) -> ArbPrecompileResult {
    let mut gas_used = 0u64;
    let args_cost = COPY_WORD_GAS * (input.data.len() as u64).saturating_sub(4).div_ceil(32);
    charge_precompile_gas(&mut gas_used, args_cost);

    load_arbos(&mut input)?;
    let time = ctx.block.block_timestamp;
    let (params, mut program) = {
        let internals = input.internals_mut();
        let arb_state = ctx
            .block
            .arbos_state(internals)
            .map_err(ArbPrecompileError::fatal)?;
        let params = arb_state
            .programs
            .params(internals)
            .map_err(ArbPrecompileError::fatal)?;
        let program = arb_state
            .programs
            .get_program(internals, codehash, time)
            .map_err(ArbPrecompileError::fatal)?;
        (params, program)
    };
    charge_precompile_gas(&mut gas_used, crate::gas::WARM_SLOAD_GAS);
    charge_precompile_gas(&mut gas_used, 2 * STORAGE_READ_GAS);

    if program.version == 0 {
        return revert_sol_error(
            &mut gas_used,
            IArbWasm::ProgramNotActivated {}.abi_encode(),
            input.gas,
        );
    }
    if program.version != params.version {
        return revert_sol_error(
            &mut gas_used,
            IArbWasm::ProgramNeedsUpgrade {
                version: program.version,
                stylusVersion: params.version,
            }
            .abi_encode(),
            input.gas,
        );
    }
    let age = hours_to_age(time, program.activated_at);
    if age > (params.expiry_days as u64) * 86400 {
        return revert_sol_error(
            &mut gas_used,
            IArbWasm::ProgramExpired { ageInSeconds: age }.abi_encode(),
            input.gas,
        );
    }
    if age < (params.keepalive_days as u64) * 86400 {
        return revert_sol_error(
            &mut gas_used,
            IArbWasm::ProgramKeepaliveTooSoon { ageInSeconds: age }.abi_encode(),
            input.gas,
        );
    }

    let asm_size = program.asm_size();

    let data_fee = {
        let internals = input.internals_mut();
        let arb_state = ctx
            .block
            .arbos_state(internals)
            .map_err(ArbPrecompileError::fatal)?;
        arb_state
            .programs
            .data_pricer
            .update_model(internals, asm_size, time)
            .map_err(ArbPrecompileError::fatal)?
    };
    charge_precompile_gas(&mut gas_used, 5 * STORAGE_READ_GAS);
    charge_precompile_gas(&mut gas_used, 2 * STORAGE_WRITE_GAS);

    program.activated_at = hours_since_arbitrum(time);
    program.age_seconds = 0;
    {
        let internals = input.internals_mut();
        let arb_state = ctx
            .block
            .arbos_state(internals)
            .map_err(ArbPrecompileError::fatal)?;
        arb_state
            .programs
            .set_program(internals, codehash, program)
            .map_err(ArbPrecompileError::fatal)?;
    }
    charge_precompile_gas(&mut gas_used, STORAGE_WRITE_GAS);

    let stashed_outer_value = ctx.stylus_call_value();
    let inner_call_value = input.value;
    let effective_value = if inner_call_value > U256::ZERO {
        inner_call_value
    } else {
        stashed_outer_value
    };
    if effective_value < data_fee {
        return revert_sol_error(
            &mut gas_used,
            IArbWasm::ProgramInsufficientValue {
                have: effective_value,
                want: data_fee,
            }
            .abi_encode(),
            input.gas,
        );
    }

    if inner_call_value > U256::ZERO {
        let caller = input.caller;
        let network_addr = {
            let internals = input.internals_mut();
            let arb_state = ctx
                .block
                .arbos_state(internals)
                .map_err(ArbPrecompileError::fatal)?;
            arb_state
                .network_fee_account(internals)
                .map_err(ArbPrecompileError::fatal)?
        };
        charge_precompile_gas(&mut gas_used, STORAGE_READ_GAS);
        let _ = input
            .internals_mut()
            .transfer(ARBWASM_ADDRESS, network_addr, data_fee);
        let repay = inner_call_value.saturating_sub(data_fee);
        if repay > U256::ZERO {
            let _ = input
                .internals_mut()
                .transfer(ARBWASM_ADDRESS, caller, repay);
        }
        ctx.set_stylus_keepalive_hash(Some(codehash));
    } else {
        charge_precompile_gas(&mut gas_used, STORAGE_READ_GAS);
        ctx.set_stylus_keepalive_hash(Some(codehash));
        ctx.set_stylus_activation_data_fee(data_fee);
    }

    let event_topic = IArbWasm::ProgramLifetimeExtended::SIGNATURE_HASH;
    let mut event_data = Vec::with_capacity(32);
    event_data.extend_from_slice(&data_fee.to_be_bytes::<32>());
    let event_gas = 3 * LOG_TOPIC_GAS + LOG_DATA_GAS * event_data.len() as u64;
    charge_precompile_gas(&mut gas_used, event_gas);
    input.internals_mut().log(Log::new_unchecked(
        ARBWASM_ADDRESS,
        vec![event_topic, codehash],
        event_data.into(),
    ));

    if gas_used > input.gas {
        return Err(ArbPrecompileError::OutOfGas);
    }
    Ok(PrecompileOutput::new(gas_used, Vec::new().into(), 0))
}

#[cfg(test)]
mod failure_gas_tests {
    use super::*;

    fn unactivated() -> Program {
        Program {
            version: 0,
            init_cost: 0,
            cached_cost: 0,
            footprint: 0,
            asm_estimate_kb: 0,
            activated_at: 0,
            age_seconds: 0,
            cached: false,
        }
    }

    fn revert_gas(lookup_gas: u64) -> u64 {
        let r = validate_active_program(&unactivated(), 1, 365, 1_000_000, lookup_gas)
            .expect_err("unactivated program should revert");
        let out = r.expect("revert wraps an Ok(PrecompileOutput)");
        out.gas_used
    }

    #[test]
    fn codehash_asm_size_failure_charges_lookup_plus_error_word() {
        const LOOKUP_GAS: u64 =
            STORAGE_READ_GAS + WARM_SLOAD_GAS + STORAGE_READ_GAS + COPY_WORD_GAS;
        assert_eq!(LOOKUP_GAS, 1703);
        assert_eq!(revert_gas(LOOKUP_GAS), 1706);
    }

    #[test]
    fn program_version_family_failure_charges_lookup_plus_error_word() {
        assert_eq!(PROGRAM_LOOKUP_GAS, 4303);
        assert_eq!(revert_gas(PROGRAM_LOOKUP_GAS), 4306);
    }

    #[test]
    fn revert_is_capped_at_gas_limit() {
        let r = validate_active_program(&unactivated(), 1, 365, 500, 1703)
            .expect_err("unactivated program should revert");
        let out = r.expect("revert wraps an Ok(PrecompileOutput)");
        assert_eq!(out.gas_used, 500);
    }
}
