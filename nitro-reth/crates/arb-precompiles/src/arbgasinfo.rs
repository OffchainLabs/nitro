// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
use std::sync::Arc;

use alloy_evm::precompiles::{DynPrecompile, PrecompileInput};
use alloy_primitives::{Address, U256};
use alloy_sol_types::SolInterface;
use arb_chainspec::arbos_version::{ARBOS_VERSION_4, ARBOS_VERSION_60, ARBOS_VERSION_61};
use arb_context::ArbPrecompileCtx;
use arb_storage::{ARBOS_STATE_ADDRESS, STORAGE_READ_GAS, STORAGE_WRITE_GAS};
use arbos::l1_pricing::TX_DATA_NON_ZERO_GAS_EIP2028;
use revm::{context_interface::block::Block, precompile::PrecompileOutput};

use crate::{
    ArbPrecompileError, ArbPrecompileResult, burn_all_revert, charge_precompile_gas,
    check_method_version, gas::COPY_WORD_GAS, init_precompile_gas, interfaces::IArbGasInfo,
    reject_delegate_nonpure, reject_nonpayable_value,
};

/// ArbGasInfo precompile address (0x6c).
pub const ARBGASINFO_ADDRESS: Address = Address::new([
    0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00,
    0x00, 0x00, 0x00, 0x6c,
]);

const ASSUMED_SIMPLE_TX_SIZE: u64 = 140;

use arbos::l1_pricing::L1_PRICER_FUNDS_POOL_ADDRESS;

pub fn create_arbgasinfo_precompile(ctx: Arc<ArbPrecompileCtx>) -> DynPrecompile {
    crate::arb_precompile("arbgasinfo", move |input| handler(input, &ctx))
}

fn handler(mut input: PrecompileInput<'_>, ctx: &ArbPrecompileCtx) -> ArbPrecompileResult {
    let mut gas_used = 0u64;
    let gas_limit = input.gas;
    init_precompile_gas(&mut gas_used, input.data.len());

    let call = match IArbGasInfo::ArbGasInfoCalls::abi_decode(input.data) {
        Ok(c) => c,
        Err(_) => return burn_all_revert(gas_limit),
    };
    if let Some(nonpayable_value_revert) =
        reject_nonpayable_value(input.value, input.data, gas_limit, &[])
    {
        return nonpayable_value_revert;
    }
    if let Some(delegate_call_revert) = reject_delegate_nonpure(
        input.target_address != input.bytecode_address,
        input.data,
        gas_limit,
        &[],
    ) {
        return delegate_call_revert;
    }

    use IArbGasInfo::ArbGasInfoCalls as Calls;
    let result = match call {
        Calls::getL1BaseFeeEstimate(_) | Calls::getL1GasPriceEstimate(_) => {
            read_l1_price_per_unit(&mut input, &mut gas_used, ctx)
        }
        Calls::getMinimumGasPrice(_) => read_l2_min_base_fee(&mut input, &mut gas_used, ctx),
        Calls::getPricesInWei(_) | Calls::getPricesInWeiWithAggregator(_) => {
            handle_prices_in_wei(&mut input, &mut gas_used, ctx)
        }
        Calls::getGasAccountingParams(_) => {
            handle_gas_accounting_params(&mut input, &mut gas_used, ctx)
        }
        Calls::getCurrentTxL1GasFees(_) => {
            let fee = U256::from(ctx.tx_snapshot().poster_fee);
            charge_precompile_gas(&mut gas_used, COPY_WORD_GAS);
            Ok(PrecompileOutput::new(
                gas_used.min(gas_limit),
                fee.to_be_bytes::<32>().to_vec().into(),
                0,
            ))
        }
        Calls::getPricesInArbGas(_) | Calls::getPricesInArbGasWithAggregator(_) => {
            handle_prices_in_arbgas(&mut input, &mut gas_used, ctx)
        }
        Calls::getL1BaseFeeEstimateInertia(_) => read_l1_inertia(&mut input, &mut gas_used, ctx),
        Calls::getGasBacklog(_) => read_l2_gas_backlog(&mut input, &mut gas_used, ctx),
        Calls::getPricingInertia(_) => read_l2_pricing_inertia(&mut input, &mut gas_used, ctx),
        Calls::getGasBacklogTolerance(_) => {
            read_l2_backlog_tolerance(&mut input, &mut gas_used, ctx)
        }
        Calls::getL1PricingSurplus(_) => handle_l1_pricing_surplus(&mut input, &mut gas_used, ctx),
        Calls::getPerBatchGasCharge(_) => {
            read_l1_per_batch_gas_cost(&mut input, &mut gas_used, ctx)
        }
        Calls::getAmortizedCostCapBips(_) => {
            read_l1_amortized_cost_cap_bips(&mut input, &mut gas_used, ctx)
        }
        Calls::getL1FeesAvailable(_) => {
            if let Some(method_not_active_revert) = check_method_version(ctx, gas_limit, 10, 0) {
                return method_not_active_revert;
            }
            read_l1_fees_available(&mut input, &mut gas_used, ctx)
        }
        Calls::getL1RewardRate(_) => {
            if let Some(method_not_active_revert) = check_method_version(ctx, gas_limit, 11, 0) {
                return method_not_active_revert;
            }
            read_l1_per_unit_reward(&mut input, &mut gas_used, ctx)
        }
        Calls::getL1RewardRecipient(_) => {
            if let Some(method_not_active_revert) = check_method_version(ctx, gas_limit, 11, 0) {
                return method_not_active_revert;
            }
            read_l1_pay_rewards_to(&mut input, &mut gas_used, ctx)
        }
        Calls::getL1PricingEquilibrationUnits(_) => {
            if let Some(method_not_active_revert) = check_method_version(ctx, gas_limit, 20, 0) {
                return method_not_active_revert;
            }
            read_l1_equilibration_units(&mut input, &mut gas_used, ctx)
        }
        Calls::getLastL1PricingUpdateTime(_) => {
            if let Some(method_not_active_revert) = check_method_version(ctx, gas_limit, 20, 0) {
                return method_not_active_revert;
            }
            read_l1_last_update_time(&mut input, &mut gas_used, ctx)
        }
        Calls::getL1PricingFundsDueForRewards(_) => {
            if let Some(method_not_active_revert) = check_method_version(ctx, gas_limit, 20, 0) {
                return method_not_active_revert;
            }
            read_l1_funds_due_for_rewards(&mut input, &mut gas_used, ctx)
        }
        Calls::getL1PricingUnitsSinceUpdate(_) => {
            if let Some(method_not_active_revert) = check_method_version(ctx, gas_limit, 20, 0) {
                return method_not_active_revert;
            }
            read_l1_units_since_update(&mut input, &mut gas_used, ctx)
        }
        Calls::getLastL1PricingSurplus(_) => {
            if let Some(method_not_active_revert) = check_method_version(ctx, gas_limit, 20, 0) {
                return method_not_active_revert;
            }
            read_l1_last_surplus(&mut input, &mut gas_used, ctx)
        }
        Calls::getMaxBlockGasLimit(_) => {
            if let Some(method_not_active_revert) = check_method_version(ctx, gas_limit, 50, 0) {
                return method_not_active_revert;
            }
            read_l2_per_block_gas_limit(&mut input, &mut gas_used, ctx)
        }
        Calls::getMaxTxGasLimit(_) => {
            if let Some(method_not_active_revert) = check_method_version(ctx, gas_limit, 50, 0) {
                return method_not_active_revert;
            }
            read_l2_per_tx_gas_limit(&mut input, &mut gas_used, ctx)
        }
        Calls::getGasPricingConstraints(_) => {
            if let Some(method_not_active_revert) = check_method_version(ctx, gas_limit, 50, 0) {
                return method_not_active_revert;
            }
            handle_gas_pricing_constraints(&mut input, &mut gas_used, ctx)
        }
        Calls::getMultiGasPricingConstraints(_) => {
            if let Some(method_not_active_revert) =
                check_method_version(ctx, gas_limit, ARBOS_VERSION_60, 0)
            {
                return method_not_active_revert;
            }
            handle_multi_gas_pricing_constraints(&mut input, &mut gas_used)
        }
        Calls::getMultiGasBaseFee(_) => {
            if let Some(method_not_active_revert) =
                check_method_version(ctx, gas_limit, ARBOS_VERSION_60, 0)
            {
                return method_not_active_revert;
            }
            handle_multi_gas_base_fee(&mut input, &mut gas_used, ctx)
        }
    };
    crate::gas_check(ctx, gas_limit, gas_used, result)
}

// ── helpers ──────────────────────────────────────────────────────────

fn load_arbos(input: &mut PrecompileInput<'_>) -> Result<(), ArbPrecompileError> {
    input
        .internals_mut()
        .load_account(ARBOS_STATE_ADDRESS)
        .map_err(ArbPrecompileError::fatal)?;
    Ok(())
}

fn field_read_output(gas_used: &mut u64, gas_limit: u64, value: U256) -> ArbPrecompileResult {
    // init already charged the OpenArbosState read and L2Calldata; body
    // adds one storage read for the field and the result-copy as computation.
    charge_precompile_gas(gas_used, STORAGE_READ_GAS);
    charge_precompile_gas(gas_used, COPY_WORD_GAS);
    Ok(PrecompileOutput::new(
        (*gas_used).min(gas_limit),
        value.to_be_bytes::<32>().to_vec().into(),
        0,
    ))
}

// ── L1 pricing field readers ────────────────────────────────────────

fn read_l1_price_per_unit(
    input: &mut PrecompileInput<'_>,
    gas_used: &mut u64,
    ctx: &ArbPrecompileCtx,
) -> ArbPrecompileResult {
    let gas_limit = input.gas;
    load_arbos(input)?;
    let internals = input.internals_mut();
    let arb_state = ctx
        .block
        .arbos_state(internals)
        .map_err(ArbPrecompileError::fatal)?;
    let value = arb_state
        .l1_pricing_state
        .price_per_unit(internals)
        .map_err(ArbPrecompileError::fatal)?;
    field_read_output(gas_used, gas_limit, value)
}

fn read_l1_inertia(
    input: &mut PrecompileInput<'_>,
    gas_used: &mut u64,
    ctx: &ArbPrecompileCtx,
) -> ArbPrecompileResult {
    let gas_limit = input.gas;
    load_arbos(input)?;
    let internals = input.internals_mut();
    let arb_state = ctx
        .block
        .arbos_state(internals)
        .map_err(ArbPrecompileError::fatal)?;
    let value = arb_state
        .l1_pricing_state
        .inertia(internals)
        .map_err(ArbPrecompileError::fatal)?;
    field_read_output(gas_used, gas_limit, U256::from(value))
}

fn read_l1_per_unit_reward(
    input: &mut PrecompileInput<'_>,
    gas_used: &mut u64,
    ctx: &ArbPrecompileCtx,
) -> ArbPrecompileResult {
    let gas_limit = input.gas;
    load_arbos(input)?;
    let internals = input.internals_mut();
    let arb_state = ctx
        .block
        .arbos_state(internals)
        .map_err(ArbPrecompileError::fatal)?;
    let value = arb_state
        .l1_pricing_state
        .per_unit_reward(internals)
        .map_err(ArbPrecompileError::fatal)?;
    field_read_output(gas_used, gas_limit, U256::from(value))
}

fn read_l1_pay_rewards_to(
    input: &mut PrecompileInput<'_>,
    gas_used: &mut u64,
    ctx: &ArbPrecompileCtx,
) -> ArbPrecompileResult {
    let gas_limit = input.gas;
    load_arbos(input)?;
    let internals = input.internals_mut();
    let arb_state = ctx
        .block
        .arbos_state(internals)
        .map_err(ArbPrecompileError::fatal)?;
    let addr = arb_state
        .l1_pricing_state
        .pay_rewards_to(internals)
        .map_err(ArbPrecompileError::fatal)?;
    field_read_output(gas_used, gas_limit, U256::from_be_slice(addr.as_slice()))
}

fn read_l1_last_surplus(
    input: &mut PrecompileInput<'_>,
    gas_used: &mut u64,
    ctx: &ArbPrecompileCtx,
) -> ArbPrecompileResult {
    let gas_limit = input.gas;
    load_arbos(input)?;
    let internals = input.internals_mut();
    let arb_state = ctx
        .block
        .arbos_state(internals)
        .map_err(ArbPrecompileError::fatal)?;
    let (magnitude, negative) = arb_state
        .l1_pricing_state
        .last_surplus(internals)
        .map_err(ArbPrecompileError::fatal)?;
    let raw = if negative {
        U256::ZERO.wrapping_sub(magnitude)
    } else {
        magnitude
    };
    field_read_output(gas_used, gas_limit, raw)
}

fn read_l1_per_batch_gas_cost(
    input: &mut PrecompileInput<'_>,
    gas_used: &mut u64,
    ctx: &ArbPrecompileCtx,
) -> ArbPrecompileResult {
    let gas_limit = input.gas;
    load_arbos(input)?;
    let internals = input.internals_mut();
    let arb_state = ctx
        .block
        .arbos_state(internals)
        .map_err(ArbPrecompileError::fatal)?;
    let value = arb_state
        .l1_pricing_state
        .per_batch_gas_cost(internals)
        .map_err(ArbPrecompileError::fatal)?;
    field_read_output(gas_used, gas_limit, U256::from(value as u64))
}

fn read_l1_amortized_cost_cap_bips(
    input: &mut PrecompileInput<'_>,
    gas_used: &mut u64,
    ctx: &ArbPrecompileCtx,
) -> ArbPrecompileResult {
    let gas_limit = input.gas;
    load_arbos(input)?;
    let internals = input.internals_mut();
    let arb_state = ctx
        .block
        .arbos_state(internals)
        .map_err(ArbPrecompileError::fatal)?;
    let value = arb_state
        .l1_pricing_state
        .amortized_cost_cap_bips(internals)
        .map_err(ArbPrecompileError::fatal)?;
    field_read_output(gas_used, gas_limit, U256::from(value))
}

fn read_l1_equilibration_units(
    input: &mut PrecompileInput<'_>,
    gas_used: &mut u64,
    ctx: &ArbPrecompileCtx,
) -> ArbPrecompileResult {
    let gas_limit = input.gas;
    load_arbos(input)?;
    let internals = input.internals_mut();
    let arb_state = ctx
        .block
        .arbos_state(internals)
        .map_err(ArbPrecompileError::fatal)?;
    let value = arb_state
        .l1_pricing_state
        .equilibration_units(internals)
        .map_err(ArbPrecompileError::fatal)?;
    field_read_output(gas_used, gas_limit, value)
}

fn read_l1_last_update_time(
    input: &mut PrecompileInput<'_>,
    gas_used: &mut u64,
    ctx: &ArbPrecompileCtx,
) -> ArbPrecompileResult {
    let gas_limit = input.gas;
    load_arbos(input)?;
    let internals = input.internals_mut();
    let arb_state = ctx
        .block
        .arbos_state(internals)
        .map_err(ArbPrecompileError::fatal)?;
    let value = arb_state
        .l1_pricing_state
        .last_update_time(internals)
        .map_err(ArbPrecompileError::fatal)?;
    field_read_output(gas_used, gas_limit, U256::from(value))
}

fn read_l1_funds_due_for_rewards(
    input: &mut PrecompileInput<'_>,
    gas_used: &mut u64,
    ctx: &ArbPrecompileCtx,
) -> ArbPrecompileResult {
    let gas_limit = input.gas;
    load_arbos(input)?;
    let internals = input.internals_mut();
    let arb_state = ctx
        .block
        .arbos_state(internals)
        .map_err(ArbPrecompileError::fatal)?;
    let value = arb_state
        .l1_pricing_state
        .funds_due_for_rewards(internals)
        .map_err(ArbPrecompileError::fatal)?;
    field_read_output(gas_used, gas_limit, value)
}

fn read_l1_units_since_update(
    input: &mut PrecompileInput<'_>,
    gas_used: &mut u64,
    ctx: &ArbPrecompileCtx,
) -> ArbPrecompileResult {
    let gas_limit = input.gas;
    load_arbos(input)?;
    let internals = input.internals_mut();
    let arb_state = ctx
        .block
        .arbos_state(internals)
        .map_err(ArbPrecompileError::fatal)?;
    let value = arb_state
        .l1_pricing_state
        .units_since_update(internals)
        .map_err(ArbPrecompileError::fatal)?;
    field_read_output(gas_used, gas_limit, U256::from(value))
}

fn read_l1_fees_available(
    input: &mut PrecompileInput<'_>,
    gas_used: &mut u64,
    ctx: &ArbPrecompileCtx,
) -> ArbPrecompileResult {
    let gas_limit = input.gas;
    load_arbos(input)?;
    let internals = input.internals_mut();
    let arb_state = ctx
        .block
        .arbos_state(internals)
        .map_err(ArbPrecompileError::fatal)?;
    let value = arb_state
        .l1_pricing_state
        .l1_fees_available(internals)
        .map_err(ArbPrecompileError::fatal)?;
    field_read_output(gas_used, gas_limit, value)
}

// ── L2 pricing field readers ────────────────────────────────────────

fn read_l2_min_base_fee(
    input: &mut PrecompileInput<'_>,
    gas_used: &mut u64,
    ctx: &ArbPrecompileCtx,
) -> ArbPrecompileResult {
    let gas_limit = input.gas;
    load_arbos(input)?;
    let internals = input.internals_mut();
    let arb_state = ctx
        .block
        .arbos_state(internals)
        .map_err(ArbPrecompileError::fatal)?;
    let value = arb_state
        .l2_pricing_state
        .min_base_fee_wei(internals)
        .map_err(ArbPrecompileError::fatal)?;
    field_read_output(gas_used, gas_limit, value)
}

fn read_l2_gas_backlog(
    input: &mut PrecompileInput<'_>,
    gas_used: &mut u64,
    ctx: &ArbPrecompileCtx,
) -> ArbPrecompileResult {
    let gas_limit = input.gas;
    load_arbos(input)?;
    let internals = input.internals_mut();
    let arb_state = ctx
        .block
        .arbos_state(internals)
        .map_err(ArbPrecompileError::fatal)?;
    let value = arb_state
        .l2_pricing_state
        .gas_backlog(internals)
        .map_err(ArbPrecompileError::fatal)?;
    field_read_output(gas_used, gas_limit, U256::from(value))
}

fn read_l2_pricing_inertia(
    input: &mut PrecompileInput<'_>,
    gas_used: &mut u64,
    ctx: &ArbPrecompileCtx,
) -> ArbPrecompileResult {
    let gas_limit = input.gas;
    load_arbos(input)?;
    let internals = input.internals_mut();
    let arb_state = ctx
        .block
        .arbos_state(internals)
        .map_err(ArbPrecompileError::fatal)?;
    let value = arb_state
        .l2_pricing_state
        .pricing_inertia(internals)
        .map_err(ArbPrecompileError::fatal)?;
    field_read_output(gas_used, gas_limit, U256::from(value))
}

fn read_l2_backlog_tolerance(
    input: &mut PrecompileInput<'_>,
    gas_used: &mut u64,
    ctx: &ArbPrecompileCtx,
) -> ArbPrecompileResult {
    let gas_limit = input.gas;
    load_arbos(input)?;
    let internals = input.internals_mut();
    let arb_state = ctx
        .block
        .arbos_state(internals)
        .map_err(ArbPrecompileError::fatal)?;
    let value = arb_state
        .l2_pricing_state
        .backlog_tolerance(internals)
        .map_err(ArbPrecompileError::fatal)?;
    field_read_output(gas_used, gas_limit, U256::from(value))
}

fn read_l2_per_block_gas_limit(
    input: &mut PrecompileInput<'_>,
    gas_used: &mut u64,
    ctx: &ArbPrecompileCtx,
) -> ArbPrecompileResult {
    let gas_limit = input.gas;
    load_arbos(input)?;
    let internals = input.internals_mut();
    let arb_state = ctx
        .block
        .arbos_state(internals)
        .map_err(ArbPrecompileError::fatal)?;
    let value = arb_state
        .l2_pricing_state
        .per_block_gas_limit(internals)
        .map_err(ArbPrecompileError::fatal)?;
    field_read_output(gas_used, gas_limit, U256::from(value))
}

fn read_l2_per_tx_gas_limit(
    input: &mut PrecompileInput<'_>,
    gas_used: &mut u64,
    ctx: &ArbPrecompileCtx,
) -> ArbPrecompileResult {
    let gas_limit = input.gas;
    load_arbos(input)?;
    let internals = input.internals_mut();
    let arb_state = ctx
        .block
        .arbos_state(internals)
        .map_err(ArbPrecompileError::fatal)?;
    let value = arb_state
        .l2_pricing_state
        .per_tx_gas_limit(internals)
        .map_err(ArbPrecompileError::fatal)?;
    field_read_output(gas_used, gas_limit, U256::from(value))
}

// ── Compound handlers ───────────────────────────────────────────────

/// Compute L1 pricing surplus.
/// v10+: `L1FeesAvailable - (TotalFundsDue + FundsDueForRewards)` (signed).
/// pre-v10: `Balance(L1PricerFundsPool) - (TotalFundsDue + FundsDueForRewards)`.
fn handle_l1_pricing_surplus(
    input: &mut PrecompileInput<'_>,
    gas_used: &mut u64,
    ctx: &ArbPrecompileCtx,
) -> ArbPrecompileResult {
    let gas_limit = input.gas;
    let arbos_version = ctx.block.arbos_version;
    load_arbos(input)?;

    let internals = input.internals_mut();
    let arb_state = ctx
        .block
        .arbos_state(internals)
        .map_err(ArbPrecompileError::fatal)?;

    let bpt = arb_state.l1_pricing_state.batch_poster_table();
    let total_funds_due = bpt
        .total_funds_due(internals)
        .map_err(ArbPrecompileError::fatal)?;
    let funds_due_for_rewards = arb_state
        .l1_pricing_state
        .funds_due_for_rewards(internals)
        .map_err(ArbPrecompileError::fatal)?;
    let need_funds = total_funds_due.saturating_add(funds_due_for_rewards);

    let have_funds = if arbos_version >= 10 {
        arb_state
            .l1_pricing_state
            .l1_fees_available(internals)
            .map_err(ArbPrecompileError::fatal)?
    } else {
        let account = internals
            .load_account(L1_PRICER_FUNDS_POOL_ADDRESS)
            .map_err(ArbPrecompileError::fatal)?;
        account.data.info.balance
    };

    let surplus = if have_funds >= need_funds {
        have_funds - need_funds
    } else {
        let deficit = need_funds - have_funds;
        U256::ZERO.wrapping_sub(deficit)
    };

    // body reads (init covers the OpenArbosState).
    let body_sloads = if arbos_version >= 10 { 3 } else { 2 };
    charge_precompile_gas(gas_used, body_sloads * STORAGE_READ_GAS);
    charge_precompile_gas(gas_used, COPY_WORD_GAS);
    Ok(PrecompileOutput::new(
        (*gas_used).min(gas_limit),
        surplus.to_be_bytes::<32>().to_vec().into(),
        0,
    ))
}

fn handle_prices_in_wei(
    input: &mut PrecompileInput<'_>,
    gas_used: &mut u64,
    ctx: &ArbPrecompileCtx,
) -> ArbPrecompileResult {
    let data_len = input.data.len();
    let gas_limit = input.gas;
    let arbos_version = ctx.block.arbos_version;

    // Reth zeros BlockEnv basefee for eth_call without a gas price;
    // fall back to the L2PricingState slot (written at StartBlock) so
    // eth_call returns the current block's basefee.
    let block_basefee = U256::from(input.internals().block_env().basefee());
    load_arbos(input)?;

    let internals = input.internals_mut();
    let arb_state = ctx
        .block
        .arbos_state(internals)
        .map_err(ArbPrecompileError::fatal)?;

    let l1_price = arb_state
        .l1_pricing_state
        .price_per_unit(internals)
        .map_err(ArbPrecompileError::fatal)?;

    // Pre-v4: no MinBaseFeeWei read; perArbGasBase = l2GasPrice, congestion = 0.
    let read_min_base = arbos_version >= ARBOS_VERSION_4;
    let l2_min = if read_min_base {
        arb_state
            .l2_pricing_state
            .min_base_fee_wei(internals)
            .map_err(ArbPrecompileError::fatal)?
    } else {
        U256::ZERO
    };
    let l2_gas_price = if block_basefee.is_zero() {
        arb_state
            .l2_pricing_state
            .base_fee_wei(internals)
            .map_err(ArbPrecompileError::fatal)?
    } else {
        block_basefee
    };

    let wei_for_l1_calldata = l1_price.saturating_mul(U256::from(TX_DATA_NON_ZERO_GAS_EIP2028));
    let per_l2_tx = wei_for_l1_calldata.saturating_mul(U256::from(ASSUMED_SIMPLE_TX_SIZE));
    let (per_arbgas_base, per_arbgas_congestion) = if read_min_base {
        let base = l2_gas_price.min(l2_min);
        (base, l2_gas_price.saturating_sub(base))
    } else {
        (l2_gas_price, U256::ZERO)
    };
    let per_arbgas_total = l2_gas_price;
    let wei_for_l2_storage = l2_gas_price.saturating_mul(U256::from(STORAGE_WRITE_GAS));

    let mut out = Vec::with_capacity(192);
    out.extend_from_slice(&per_l2_tx.to_be_bytes::<32>());
    out.extend_from_slice(&wei_for_l1_calldata.to_be_bytes::<32>());
    out.extend_from_slice(&wei_for_l2_storage.to_be_bytes::<32>());
    out.extend_from_slice(&per_arbgas_base.to_be_bytes::<32>());
    out.extend_from_slice(&per_arbgas_congestion.to_be_bytes::<32>());
    out.extend_from_slice(&per_arbgas_total.to_be_bytes::<32>());

    // body reads (1 pre-v4, 2 v4+); copy for result words (6).
    let _ = data_len;
    let body_sloads = if read_min_base { 2 } else { 1 };
    charge_precompile_gas(gas_used, body_sloads * STORAGE_READ_GAS);
    charge_precompile_gas(gas_used, 6 * COPY_WORD_GAS);
    Ok(PrecompileOutput::new(
        (*gas_used).min(gas_limit),
        out.into(),
        0,
    ))
}

fn handle_gas_accounting_params(
    input: &mut PrecompileInput<'_>,
    gas_used: &mut u64,
    ctx: &ArbPrecompileCtx,
) -> ArbPrecompileResult {
    let gas_limit = input.gas;
    load_arbos(input)?;

    let internals = input.internals_mut();
    let arb_state = ctx
        .block
        .arbos_state(internals)
        .map_err(ArbPrecompileError::fatal)?;
    let speed_limit = arb_state
        .l2_pricing_state
        .speed_limit_per_second(internals)
        .map_err(ArbPrecompileError::fatal)?;
    let gas_limit_val = arb_state
        .l2_pricing_state
        .per_block_gas_limit(internals)
        .map_err(ArbPrecompileError::fatal)?;

    let speed_word = U256::from(speed_limit);
    let limit_word = U256::from(gas_limit_val);
    let mut out = Vec::with_capacity(96);
    out.extend_from_slice(&speed_word.to_be_bytes::<32>());
    out.extend_from_slice(&limit_word.to_be_bytes::<32>());
    out.extend_from_slice(&limit_word.to_be_bytes::<32>());

    charge_precompile_gas(gas_used, 2 * STORAGE_READ_GAS);
    charge_precompile_gas(gas_used, 3 * COPY_WORD_GAS);
    Ok(PrecompileOutput::new(
        (*gas_used).min(gas_limit),
        out.into(),
        0,
    ))
}

fn handle_prices_in_arbgas(
    input: &mut PrecompileInput<'_>,
    gas_used: &mut u64,
    ctx: &ArbPrecompileCtx,
) -> ArbPrecompileResult {
    let data_len = input.data.len();
    let gas_limit = input.gas;

    let block_basefee = U256::from(input.internals().block_env().basefee());
    load_arbos(input)?;

    let internals = input.internals_mut();
    let arb_state = ctx
        .block
        .arbos_state(internals)
        .map_err(ArbPrecompileError::fatal)?;
    let l1_price = arb_state
        .l1_pricing_state
        .price_per_unit(internals)
        .map_err(ArbPrecompileError::fatal)?;
    let l2_gas_price = if block_basefee.is_zero() {
        arb_state
            .l2_pricing_state
            .base_fee_wei(internals)
            .map_err(ArbPrecompileError::fatal)?
    } else {
        block_basefee
    };

    let arbos_version = ctx.block.arbos_version;
    let wei_for_l1_calldata = l1_price.saturating_mul(U256::from(TX_DATA_NON_ZERO_GAS_EIP2028));

    let gas_for_l1_calldata = if l2_gas_price > U256::ZERO {
        wei_for_l1_calldata / l2_gas_price
    } else {
        U256::ZERO
    };
    // Pre-v4: gasPerL2Tx = AssumedSimpleTxSize (constant).
    // v4+: gasPerL2Tx = wei_per_l2_tx / l2_gas_price.
    let gas_per_l2_tx = if arbos_version >= ARBOS_VERSION_4 {
        let wei_per_l2_tx = wei_for_l1_calldata.saturating_mul(U256::from(ASSUMED_SIMPLE_TX_SIZE));
        if l2_gas_price > U256::ZERO {
            wei_per_l2_tx / l2_gas_price
        } else {
            U256::ZERO
        }
    } else {
        U256::from(ASSUMED_SIMPLE_TX_SIZE)
    };

    let mut out = Vec::with_capacity(96);
    out.extend_from_slice(&gas_per_l2_tx.to_be_bytes::<32>());
    out.extend_from_slice(&gas_for_l1_calldata.to_be_bytes::<32>());
    out.extend_from_slice(&U256::from(STORAGE_WRITE_GAS).to_be_bytes::<32>());

    // body reads (1 SLOAD for L1 price). l2GasPrice comes from evm.Context.BaseFee (free).
    let _ = data_len;
    charge_precompile_gas(gas_used, STORAGE_READ_GAS);
    charge_precompile_gas(gas_used, 3 * COPY_WORD_GAS);
    Ok(PrecompileOutput::new(
        (*gas_used).min(gas_limit),
        out.into(),
        0,
    ))
}

// ── Constraint getters (ArbOS v50+) ─────────────────────────────────

/// Number of resource kinds in the multi-gas pricing model, and so the width of
/// `getMultiGasBaseFee`'s result.
const MULTI_GAS_RESOURCE_KINDS: u64 = 9;

/// Returns `[][3]uint64` — (target, adjustmentWindow, backlog) per constraint.
fn handle_gas_pricing_constraints(
    input: &mut PrecompileInput<'_>,
    gas_used: &mut u64,
    ctx: &ArbPrecompileCtx,
) -> ArbPrecompileResult {
    let gas_limit = input.gas;
    load_arbos(input)?;

    let internals = input.internals_mut();
    let arb_state = ctx
        .block
        .arbos_state(internals)
        .map_err(ArbPrecompileError::fatal)?;

    let count = arb_state
        .l2_pricing_state
        .gas_constraints_length(internals)
        .map_err(ArbPrecompileError::fatal)?;
    let mut sloads: u64 = 2; // OAS + vec length

    // ABI: offset to dynamic array, then length, then N×3 uint64 values.
    let mut out = Vec::with_capacity(64 + count as usize * 96);
    out.extend_from_slice(&U256::from(32u64).to_be_bytes::<32>());
    out.extend_from_slice(&U256::from(count).to_be_bytes::<32>());

    for i in 0..count {
        let constraint = arb_state.l2_pricing_state.open_gas_constraint_at(i);
        let target = constraint
            .target(internals)
            .map_err(ArbPrecompileError::fatal)?;
        let window = constraint
            .adjustment_window(internals)
            .map_err(ArbPrecompileError::fatal)?;
        let backlog = constraint
            .backlog(internals)
            .map_err(ArbPrecompileError::fatal)?;

        out.extend_from_slice(&U256::from(target).to_be_bytes::<32>());
        out.extend_from_slice(&U256::from(window).to_be_bytes::<32>());
        out.extend_from_slice(&U256::from(backlog).to_be_bytes::<32>());
        sloads += 3;
    }

    let result_words = (out.len() as u64).div_ceil(32);
    // Subtract the OpenArbosState SLOAD already covered by init.
    let body_sloads = sloads.saturating_sub(1);
    charge_precompile_gas(gas_used, body_sloads * STORAGE_READ_GAS);
    charge_precompile_gas(gas_used, result_words * COPY_WORD_GAS);
    Ok(PrecompileOutput::new(
        (*gas_used).min(gas_limit),
        out.into(),
        0,
    ))
}

/// Returns an empty `[]MultiGasConstraint`. Multi-gas pricing is not supported
/// and no chain ever configured a constraint. The constraint-count read is still
/// charged so ArbOS 60 blocks replay identically.
fn handle_multi_gas_pricing_constraints(
    input: &mut PrecompileInput<'_>,
    gas_used: &mut u64,
) -> ArbPrecompileResult {
    let gas_limit = input.gas;
    load_arbos(input)?;

    let mut out = Vec::with_capacity(64);
    out.extend_from_slice(&U256::from(32u64).to_be_bytes::<32>());
    out.extend_from_slice(&U256::ZERO.to_be_bytes::<32>());

    let result_words = (out.len() as u64).div_ceil(32);
    charge_precompile_gas(gas_used, STORAGE_READ_GAS);
    charge_precompile_gas(gas_used, result_words * COPY_WORD_GAS);
    Ok(PrecompileOutput::new(
        (*gas_used).min(gas_limit),
        out.into(),
        0,
    ))
}

/// Returns `uint256[]` with the base fee for every multi-gas resource
/// kind. The per-kind fee reads are still charged so ArbOS 60 blocks replay
/// identically.
fn handle_multi_gas_base_fee(
    input: &mut PrecompileInput<'_>,
    gas_used: &mut u64,
    ctx: &ArbPrecompileCtx,
) -> ArbPrecompileResult {
    let gas_limit = input.gas;
    let block_basefee = U256::from(input.internals().block_env().basefee());
    load_arbos(input)?;

    let internals = input.internals_mut();
    let arbos_state = ctx
        .block
        .arbos_state(internals)
        .map_err(ArbPrecompileError::fatal)?;
    let reads_state_base_fee = arbos_state.arbos_version() < ARBOS_VERSION_61;
    let base_fee = if reads_state_base_fee || block_basefee.is_zero() {
        arbos_state
            .l2_pricing_state
            .base_fee_wei(internals)
            .map_err(ArbPrecompileError::fatal)?
    } else {
        block_basefee
    };
    let body_sloads = MULTI_GAS_RESOURCE_KINDS + u64::from(reads_state_base_fee);

    let mut out = Vec::with_capacity(64 + MULTI_GAS_RESOURCE_KINDS as usize * 32);
    out.extend_from_slice(&U256::from(32u64).to_be_bytes::<32>());
    out.extend_from_slice(&U256::from(MULTI_GAS_RESOURCE_KINDS).to_be_bytes::<32>());
    for _ in 0..MULTI_GAS_RESOURCE_KINDS {
        out.extend_from_slice(&base_fee.to_be_bytes::<32>());
    }

    let result_words = (out.len() as u64).div_ceil(32);
    charge_precompile_gas(gas_used, body_sloads * STORAGE_READ_GAS);
    charge_precompile_gas(gas_used, result_words * COPY_WORD_GAS);
    Ok(PrecompileOutput::new(
        (*gas_used).min(gas_limit),
        out.into(),
        0,
    ))
}
