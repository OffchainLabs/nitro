// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
use std::sync::Arc;

use alloy_evm::precompiles::{DynPrecompile, PrecompileInput};
use alloy_primitives::{Address, U256};
use alloy_sol_types::SolInterface;
use arb_context::ArbPrecompileCtx;
use nitro_arbutil::evm as evm_gas;
use revm::precompile::{PrecompileId, PrecompileOutput, PrecompileResult};

use crate::{ArbPrecompileError, interfaces::IArbFunctionTable};

/// ArbFunctionTable precompile address (0x68).
pub const ARBFUNCTIONTABLE_ADDRESS: Address = Address::new([
    0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00,
    0x00, 0x00, 0x00, 0x68,
]);

const COPY_WORD_GAS: u64 = evm_gas::COPY_WORD_GAS.0;

pub fn create_arbfunctiontable_precompile(ctx: Arc<ArbPrecompileCtx>) -> DynPrecompile {
    DynPrecompile::new_stateful(PrecompileId::custom("arbfunctiontable"), move |input| {
        handler(input, &ctx)
    })
}

fn handler(input: PrecompileInput<'_>, ctx: &ArbPrecompileCtx) -> PrecompileResult {
    let mut gas_used = 0u64;
    let gas_limit = input.gas;
    crate::init_precompile_gas(&mut gas_used, ctx, input.data.len());

    let call = match IArbFunctionTable::ArbFunctionTableCalls::abi_decode(input.data) {
        Ok(c) => c,
        Err(_) => return crate::burn_all_revert(gas_limit),
    };
    if let Some(r) = crate::reject_nonpayable_value(input.value, input.data, gas_limit, &[]) {
        return r;
    }
    if let Some(r) = crate::reject_static_write(
        input.is_static,
        input.data,
        gas_limit,
        &[[0xce, 0x2a, 0xe1, 0x59]],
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

    use IArbFunctionTable::ArbFunctionTableCalls;
    let result = match call {
        // Upload: no-op. Cost = OpenArbosState + argsCost (pre-charged).
        ArbFunctionTableCalls::upload(_) => Ok(PrecompileOutput::new(
            gas_used.min(gas_limit),
            vec![].into(),
        )),
        // Size: no-op returning 0. Cost = OpenArbosState + argsCost + 1-word resultCost.
        ArbFunctionTableCalls::size(_) => {
            crate::charge_computation(&mut gas_used, ctx, COPY_WORD_GAS);
            Ok(PrecompileOutput::new(
                gas_used.min(gas_limit),
                U256::ZERO.to_be_bytes::<32>().to_vec().into(),
            ))
        }
        // Get unconditionally reverts (table is empty). gas_check will return
        // accumulated_gas (OpenArbosState + argsCost) on the revert path.
        ArbFunctionTableCalls::get(_) => Err(ArbPrecompileError::empty_revert(gas_used).into()),
    };
    crate::gas_check(ctx, gas_limit, gas_used, result)
}
