// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
//! Arbitrum precompile contracts.
//!
//! Implements the system contracts at addresses `0x64`+ that provide
//! on-chain access to ArbOS state, gas pricing, retryable tickets,
//! Stylus WASM management, and node interface queries.

mod error;
pub mod gas;
mod interfaces;

mod arbaddresstable;
mod arbaggregator;
mod arbbls;
mod arbdebug;
mod arbfilteredtxmanager;
mod arbfunctiontable;
mod arbgasinfo;
mod arbinfo;
mod arbnativetokenmanager;
mod arbosacts;
mod arbostest;
mod arbowner;
mod arbownerpublic;
mod arbretryabletx;
mod arbstatistics;
pub mod arbsys;
mod arbwasm;
mod arbwasmcache;
mod nodeinterface;
mod nodeinterface_debug;

use std::sync::Arc;

use alloy_evm::{
    EvmInternals,
    precompiles::{DynPrecompile, PrecompileInput, PrecompilesMap},
};
use alloy_primitives::{Address, U256, address};
use arb_chainspec::arbos_version::{
    ARBOS_VERSION_30, ARBOS_VERSION_41, ARBOS_VERSION_50, ARBOS_VERSION_STYLUS,
    ARBOS_VERSION_TRANSACTION_FILTERING,
};
use arb_context::ArbPrecompileCtx;
use arb_storage::STORAGE_READ_GAS;
pub use arbaddresstable::{ARBADDRESSTABLE_ADDRESS, create_arbaddresstable_precompile};
pub use arbaggregator::{ARBAGGREGATOR_ADDRESS, create_arbaggregator_precompile};
pub use arbbls::{ARBBLS_ADDRESS, create_arbbls_precompile};
pub use arbdebug::{ARBDEBUG_ADDRESS, create_arbdebug_precompile};
pub use arbfilteredtxmanager::{
    ARBFILTEREDTXMANAGER_ADDRESS, create_arbfilteredtxmanager_precompile,
};
pub use arbfunctiontable::{ARBFUNCTIONTABLE_ADDRESS, create_arbfunctiontable_precompile};
pub use arbgasinfo::{ARBGASINFO_ADDRESS, create_arbgasinfo_precompile};
pub use arbinfo::{ARBINFO_ADDRESS, create_arbinfo_precompile};
pub use arbnativetokenmanager::{
    ARBNATIVETOKENMANAGER_ADDRESS, create_arbnativetokenmanager_precompile,
    native_token_burned_topic, native_token_minted_topic,
};
use arbos::address_set::AddressSet;
pub use arbosacts::{ARBOSACTS_ADDRESS, create_arbosacts_precompile};
pub use arbostest::{ARBOSTEST_ADDRESS, create_arbostest_precompile};
pub use arbowner::{ARBOWNER_ADDRESS, create_arbowner_precompile};
pub use arbownerpublic::{ARBOWNERPUBLIC_ADDRESS, create_arbownerpublic_precompile};
pub use arbretryabletx::{
    ARBRETRYABLETX_ADDRESS, create_arbretryabletx_precompile, redeem_scheduled_topic,
    ticket_created_topic,
};
pub use arbstatistics::{ARBSTATISTICS_ADDRESS, create_arbstatistics_precompile};
pub use arbsys::{ARBSYS_ADDRESS, create_arbsys_precompile, l2_to_l1_tx_topic};
pub use arbwasm::{ARBWASM_ADDRESS, create_arbwasm_precompile};
pub use arbwasmcache::{ARBWASMCACHE_ADDRESS, create_arbwasmcache_precompile};
pub use error::{ArbPrecompileError, ArbPrecompileResult, into_revm_result};
pub use nodeinterface::{
    NODE_INTERFACE_ADDRESS, build_fake_tx_bytes, compute_l1_gas_for_estimate,
    create_nodeinterface_precompile, decode_estimate_args,
};
pub use nodeinterface_debug::{
    NODE_INTERFACE_DEBUG_ADDRESS, create_nodeinterface_debug_precompile,
};
use revm::precompile::{PrecompileId, PrecompileOutput};

use crate::gas::COPY_WORD_GAS;

/// RIP-7212 P256VERIFY precompile address (ArbOS v30+).
pub const P256VERIFY_ADDRESS: Address = address!("0000000000000000000000000000000000000100");

/// modexp precompile address (0x05).
const MODEXP_ADDRESS: Address = address!("0000000000000000000000000000000000000005");

/// BLS12-381 precompile addresses (EIP-2537), enabled from ArbOS v50.
const BLS12_381_ADDRESSES: [Address; 7] = [
    address!("000000000000000000000000000000000000000b"),
    address!("000000000000000000000000000000000000000c"),
    address!("000000000000000000000000000000000000000d"),
    address!("000000000000000000000000000000000000000e"),
    address!("000000000000000000000000000000000000000f"),
    address!("0000000000000000000000000000000000000010"),
    address!("0000000000000000000000000000000000000011"),
];

const KZG_POINT_EVALUATION_ADDRESS: Address = address!("000000000000000000000000000000000000000a");

const ARB_PRECOMPILES: &[ArbPrecompile] = &[
    ArbPrecompile {
        address: ARBSYS_ADDRESS,
        introduced_in: 0,
        create: create_arbsys_precompile,
    },
    ArbPrecompile {
        address: ARBGASINFO_ADDRESS,
        introduced_in: 0,
        create: create_arbgasinfo_precompile,
    },
    ArbPrecompile {
        address: ARBINFO_ADDRESS,
        introduced_in: 0,
        create: create_arbinfo_precompile,
    },
    ArbPrecompile {
        address: ARBSTATISTICS_ADDRESS,
        introduced_in: 0,
        create: create_arbstatistics_precompile,
    },
    ArbPrecompile {
        address: ARBFUNCTIONTABLE_ADDRESS,
        introduced_in: 0,
        create: create_arbfunctiontable_precompile,
    },
    ArbPrecompile {
        address: ARBOSACTS_ADDRESS,
        introduced_in: 0,
        create: create_arbosacts_precompile,
    },
    ArbPrecompile {
        address: ARBOSTEST_ADDRESS,
        introduced_in: 0,
        create: create_arbostest_precompile,
    },
    ArbPrecompile {
        address: ARBOWNERPUBLIC_ADDRESS,
        introduced_in: 0,
        create: create_arbownerpublic_precompile,
    },
    ArbPrecompile {
        address: ARBADDRESSTABLE_ADDRESS,
        introduced_in: 0,
        create: create_arbaddresstable_precompile,
    },
    ArbPrecompile {
        address: ARBAGGREGATOR_ADDRESS,
        introduced_in: 0,
        create: create_arbaggregator_precompile,
    },
    ArbPrecompile {
        address: ARBRETRYABLETX_ADDRESS,
        introduced_in: 0,
        create: create_arbretryabletx_precompile,
    },
    ArbPrecompile {
        address: ARBOWNER_ADDRESS,
        introduced_in: 0,
        create: create_arbowner_precompile,
    },
    ArbPrecompile {
        address: ARBBLS_ADDRESS,
        introduced_in: 0,
        create: |_| create_arbbls_precompile(),
    },
    ArbPrecompile {
        address: ARBDEBUG_ADDRESS,
        introduced_in: 0,
        create: create_arbdebug_precompile,
    },
    ArbPrecompile {
        address: ARBWASM_ADDRESS,
        introduced_in: ARBOS_VERSION_STYLUS,
        create: create_arbwasm_precompile,
    },
    ArbPrecompile {
        address: ARBWASMCACHE_ADDRESS,
        introduced_in: ARBOS_VERSION_STYLUS,
        create: create_arbwasmcache_precompile,
    },
    ArbPrecompile {
        address: ARBNATIVETOKENMANAGER_ADDRESS,
        introduced_in: ARBOS_VERSION_41,
        create: create_arbnativetokenmanager_precompile,
    },
    ArbPrecompile {
        address: ARBFILTEREDTXMANAGER_ADDRESS,
        introduced_in: ARBOS_VERSION_TRANSACTION_FILTERING,
        create: create_arbfilteredtxmanager_precompile,
    },
];

struct ArbPrecompile {
    address: Address,
    introduced_in: u64,
    create: fn(Arc<ArbPrecompileCtx>) -> DynPrecompile,
}

fn create_p256verify_precompile() -> DynPrecompile {
    DynPrecompile::new(PrecompileId::P256Verify, |input: PrecompileInput<'_>| {
        Ok(PrecompileOutput::from_eth_result(
            revm::precompile::secp256r1::p256_verify(input.data, input.gas),
            input.reservoir,
        ))
    })
}

fn create_p256verify_osaka_precompile() -> DynPrecompile {
    DynPrecompile::new(PrecompileId::P256Verify, |input: PrecompileInput<'_>| {
        Ok(PrecompileOutput::from_eth_result(
            revm::precompile::secp256r1::p256_verify_osaka(input.data, input.gas),
            input.reservoir,
        ))
    })
}

fn create_modexp_osaka_precompile() -> DynPrecompile {
    DynPrecompile::new(PrecompileId::ModExp, |input: PrecompileInput<'_>| {
        Ok(PrecompileOutput::from_eth_result(
            revm::precompile::modexp::osaka_run(input.data, input.gas),
            input.reservoir,
        ))
    })
}

/// Wraps an Arbitrum precompile handler as a stateful [`DynPrecompile`].
fn arb_precompile<F>(name: &'static str, handler: F) -> DynPrecompile
where
    F: Fn(PrecompileInput<'_>) -> ArbPrecompileResult + Send + Sync + 'static,
{
    DynPrecompile::new_stateful(PrecompileId::custom(name), move |input| {
        let (gas_limit, reservoir) = (input.gas, input.reservoir);
        into_revm_result(handler(input), gas_limit, reservoir)
    })
}

pub fn charge_precompile_gas(gas_used: &mut u64, gas: u64) {
    *gas_used = gas_used.saturating_add(gas);
}

pub(crate) fn all_members_output<D>(
    set: &AddressSet<'_, D>,
    internals: &mut EvmInternals<'_>,
    max_members: u64,
    gas_used: &mut u64,
    gas_limit: u64,
) -> ArbPrecompileResult {
    let count = set
        .size(internals)
        .map_err(ArbPrecompileError::fatal)?
        .min(max_members);
    charge_precompile_gas(gas_used, (1 + count) * STORAGE_READ_GAS);
    if *gas_used > gas_limit {
        return Err(ArbPrecompileError::OutOfGas);
    }
    let members = set
        .all_members(internals, count)
        .map_err(ArbPrecompileError::fatal)?;

    let mut output = Vec::with_capacity(64 + members.len() * 32);
    output.extend_from_slice(&U256::from(32u64).to_be_bytes::<32>());
    output.extend_from_slice(&U256::from(members.len()).to_be_bytes::<32>());
    for member in &members {
        output.extend_from_slice(member.into_word().as_slice());
    }

    charge_precompile_gas(gas_used, COPY_WORD_GAS * (output.len() as u64).div_ceil(32));
    Ok(PrecompileOutput::new(
        (*gas_used).min(gas_limit),
        output.into(),
        0,
    ))
}

/// Runs `f`, reverting the access-list warming its loads record so a touched
/// address stays cold for the caller's later EIP-2929 access. For precompile
/// reads of account code/balance, which must not warm the address.
pub(crate) fn without_access_list_effect<R>(
    internals: &mut EvmInternals<'_>,
    f: impl FnOnce(&mut EvmInternals<'_>) -> R,
) -> R {
    let checkpoint = internals.checkpoint();
    let result = f(internals);
    internals.checkpoint_revert(checkpoint);
    result
}

/// Initialize gas tracking for a precompile call by charging `argsCost` and the
/// 800 gas `OpenArbosState` read, the same as the reference framework.
pub fn init_precompile_gas(gas_used: &mut u64, input_len: usize) {
    let args_cost = COPY_WORD_GAS * (input_len as u64).saturating_sub(4).div_ceil(32);
    charge_precompile_gas(gas_used, args_cost);
    charge_precompile_gas(gas_used, STORAGE_READ_GAS);
}

/// Initialize gas tracking for a `pure` precompile method: like
/// [`init_precompile_gas`] but skips the `OpenArbosState` SLOAD, matching the
/// reference framework's pure-method path which does not open ArbOS state.
pub fn init_precompile_gas_pure(gas_used: &mut u64, input_len: usize) {
    let args_cost = COPY_WORD_GAS * (input_len as u64).saturating_sub(4).div_ceil(32);
    charge_precompile_gas(gas_used, args_cost);
}

/// Pre-dispatch error: consumes all supplied gas and reverts.
fn burn_all_revert(gas_limit: u64) -> ArbPrecompileResult {
    Ok(PrecompileOutput::revert(gas_limit, Default::default(), 0))
}

/// Revert with an ABI-encoded Solidity error, charging the result copy as
/// computation. Consumes all gas if the result cannot be afforded.
pub(crate) fn revert_sol_error(
    gas_used: &mut u64,
    payload: Vec<u8>,
    input_gas: u64,
) -> ArbPrecompileResult {
    charge_precompile_gas(gas_used, 3 * (payload.len() as u64).div_ceil(32));
    if *gas_used > input_gas {
        return Err(ArbPrecompileError::OutOfGas);
    }
    Ok(PrecompileOutput::revert(*gas_used, payload.into(), 0))
}

/// Reject call value sent to a non-payable method, reverting and consuming all
/// forwarded gas. `payable` lists the selectors that may receive value. Call
/// only once the precompile is active for the current ArbOS version.
pub fn reject_nonpayable_value(
    value: alloy_primitives::U256,
    data: &[u8],
    gas_limit: u64,
    payable: &[[u8; 4]],
) -> Option<ArbPrecompileResult> {
    if value.is_zero() {
        return None;
    }
    if payable.contains(&input_selector(data)) {
        return None;
    }
    Some(burn_all_revert(gas_limit))
}

fn input_selector(data: &[u8]) -> [u8; 4] {
    data.get(..4)
        .and_then(|s| s.try_into().ok())
        .unwrap_or([0u8; 4])
}

/// Reject a state-modifying method invoked under STATICCALL, reverting and
/// consuming all forwarded gas. `write` lists the state-modifying selectors.
pub fn reject_static_write(
    is_static: bool,
    data: &[u8],
    gas_limit: u64,
    write: &[[u8; 4]],
) -> Option<ArbPrecompileResult> {
    if is_static && write.contains(&input_selector(data)) {
        return Some(burn_all_revert(gas_limit));
    }
    None
}

/// Like [`reject_static_write`] but for a mostly-writing precompile: under
/// read-only, reject every method except the listed read-only (view/pure)
/// selectors.
pub fn reject_static_unless_read(
    is_static: bool,
    data: &[u8],
    gas_limit: u64,
    reads: &[[u8; 4]],
) -> Option<ArbPrecompileResult> {
    if is_static && !reads.contains(&input_selector(data)) {
        return Some(burn_all_revert(gas_limit));
    }
    None
}

/// Reject a non-`pure` method invoked via DELEGATECALL, reverting and consuming
/// all forwarded gas. `is_delegate` is true when acting as an address other than
/// the precompile; `pure` lists the stateless selectors.
pub fn reject_delegate_nonpure(
    is_delegate: bool,
    data: &[u8],
    gas_limit: u64,
    pure: &[[u8; 4]],
) -> Option<ArbPrecompileResult> {
    if is_delegate && !pure.contains(&input_selector(data)) {
        return Some(burn_all_revert(gas_limit));
    }
    None
}

/// Emit a pre-encoded Solidity custom-error payload (selector + ABI args)
/// as a revert. Adds the copy cost for the payload to the accumulated gas,
/// attributed to `Computation` to mirror the reference framework's
/// `resultCost` burn.
pub fn sol_error_revert(
    gas_used: &mut u64,
    payload: Vec<u8>,
    gas_limit: u64,
) -> ArbPrecompileResult {
    let result_cost = COPY_WORD_GAS * (payload.len() as u64).div_ceil(32);
    charge_precompile_gas(gas_used, result_cost);
    Ok(PrecompileOutput::revert(
        (*gas_used).min(gas_limit),
        payload.into(),
        0,
    ))
}

fn gas_check(
    ctx: &ArbPrecompileCtx,
    gas_limit: u64,
    gas_used: u64,
    result: ArbPrecompileResult,
) -> ArbPrecompileResult {
    if gas_used > gas_limit {
        return Err(ArbPrecompileError::OutOfGas);
    }
    match result {
        Err(ArbPrecompileError::Revert { .. }) if ctx.block.arbos_version >= 11 => Ok(
            PrecompileOutput::revert(gas_used.min(gas_limit), Default::default(), 0),
        ),
        other => other,
    }
}

/// Returns a revert that consumes the full `gas_limit` if the current ArbOS
/// version is outside `[min_version, max_version]`. `max_version == 0` is
/// unbounded.
fn check_method_version(
    ctx: &ArbPrecompileCtx,
    gas_limit: u64,
    min_version: u64,
    max_version: u64,
) -> Option<ArbPrecompileResult> {
    let v = ctx.block.arbos_version;
    if v < min_version || (max_version > 0 && v > max_version) {
        Some(burn_all_revert(gas_limit))
    } else {
        None
    }
}

/// Registers Arbitrum precompiles into `map` and applies the per-ArbOS-version
/// adjustments to the standard Ethereum precompile set.
///
/// `ctx` is captured into every handler closure so that handlers read the
/// per-block / per-tx context as a typed function parameter rather than via
/// a thread-local.
pub fn register_arb_precompiles(map: &mut PrecompilesMap, ctx: Arc<ArbPrecompileCtx>) {
    let arbos_version = ctx.block.arbos_version;
    map.extend_precompiles(
        ARB_PRECOMPILES
            .iter()
            .filter(|precompile| arbos_version >= precompile.introduced_in)
            .map(|precompile| (precompile.address, (precompile.create)(ctx.clone()))),
    );

    if arbos_version >= ARBOS_VERSION_50 {
        // P256VERIFY adopts the EIP-7951 Osaka schedule (6900 gas) at v50+.
        map.extend_precompiles([(P256VERIFY_ADDRESS, create_p256verify_osaka_precompile())]);
    } else if arbos_version >= ARBOS_VERSION_30 {
        // RIP-7212 P256VERIFY at 3450 gas (ArbOS 30..49).
        map.extend_precompiles([(P256VERIFY_ADDRESS, create_p256verify_precompile())]);
    } else {
        map.apply_precompile(&KZG_POINT_EVALUATION_ADDRESS, |_| None);
        map.apply_precompile(&P256VERIFY_ADDRESS, |_| None);
    }

    if arbos_version >= ARBOS_VERSION_50 {
        // ArbOS 50+ switches modexp to the EIP-7823 + EIP-7883 gas schedule.
        map.extend_precompiles([(MODEXP_ADDRESS, create_modexp_osaka_precompile())]);
    } else {
        // BLS12-381 precompiles are not available before ArbOS 50.
        for addr in &BLS12_381_ADDRESSES {
            map.apply_precompile(addr, |_| None);
        }
    }
}

#[cfg(test)]
mod recent_wasms_tests {
    use alloy_primitives::B256;
    use arb_context::BlockCtx;

    #[test]
    fn reset_clears_entries_and_sets_capacity() {
        let block = BlockCtx::default();
        let h1 = B256::repeat_byte(0xa1);
        let h2 = B256::repeat_byte(0xa2);
        block.reset_recent_wasms(8);
        assert!(!block.insert_recent_wasm(h1));
        assert!(!block.insert_recent_wasm(h2));
        assert!(block.insert_recent_wasm(h1));
        block.reset_recent_wasms(8);
        assert!(
            !block.insert_recent_wasm(h1),
            "reset must wipe prior entries"
        );
    }

    #[test]
    fn capacity_evicts_oldest() {
        let block = BlockCtx::default();
        let h1 = B256::repeat_byte(0x01);
        let h2 = B256::repeat_byte(0x02);
        let h3 = B256::repeat_byte(0x03);
        block.reset_recent_wasms(2);
        assert!(!block.insert_recent_wasm(h1));
        assert!(!block.insert_recent_wasm(h2));
        assert!(!block.insert_recent_wasm(h3));
        assert!(
            !block.insert_recent_wasm(h1),
            "h1 should be evicted after h3 push"
        );
    }

    #[test]
    fn zero_capacity_is_no_op_cache() {
        let block = BlockCtx::default();
        let h = B256::repeat_byte(0xff);
        block.reset_recent_wasms(0);
        assert!(!block.insert_recent_wasm(h));
        block.reset_recent_wasms(0);
        assert!(!block.insert_recent_wasm(h));
    }
}

#[cfg(test)]
mod p256_gas_tests {
    //! P256VERIFY gas: 3450 for ArbOS 30..49, 6900 for v50+ (EIP-7951 Osaka).
    use revm::precompile::secp256r1::{p256_verify, p256_verify_osaka};

    // Valid p256 signature input from the upstream RIP-7212 test vectors.
    const VALID_INPUT_HEX: &str = "4cee90eb86eaa050036147a12d49004b6b9c72bd725d39d4785011fe190f0b4da73bd4903f0ce3b639bbbf6e8e80d16931ff4bcf5993d58468e8fb19086e8cac36dbcd03009df8c59286b162af3bd7fcc0450c9aa81be5d10d312af6c66b1d604aebd3099c618202fcfe16ae7770b0c49ab5eadf74b754204a3bb6060e44eff37618b065f9832de4ca6ca971a7a1adc826d0f7c00181a5fb2ddf79ae00b4e10e";

    fn input_bytes() -> Vec<u8> {
        (0..VALID_INPUT_HEX.len() / 2)
            .map(|i| u8::from_str_radix(&VALID_INPUT_HEX[i * 2..i * 2 + 2], 16).unwrap())
            .collect()
    }

    #[test]
    fn rip7212_charges_3450() {
        let input = input_bytes();
        let out = p256_verify(&input, 10_000).expect("ok");
        assert_eq!(out.gas_used, 3450);
    }

    #[test]
    fn osaka_charges_6900() {
        let input = input_bytes();
        let out = p256_verify_osaka(&input, 10_000).expect("ok");
        assert_eq!(out.gas_used, 6900);
    }
}
