// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
use std::{collections::BTreeSet, sync::Arc};

use alloy_evm::{eth::EthEvmContext, precompiles::PrecompilesMap};
use alloy_primitives::Address;
use arb_chainspec::{
    arbos_version::{
        ARBOS_VERSION_11, ARBOS_VERSION_20, ARBOS_VERSION_30, ARBOS_VERSION_31, ARBOS_VERSION_40,
        ARBOS_VERSION_41, ARBOS_VERSION_50, ARBOS_VERSION_60, ARBOS_VERSION_TRANSACTION_FILTERING,
    },
    spec_id_by_arbos_version,
};
use arb_context::{ArbPrecompileCtx, BlockCtx};
use arb_precompiles::{
    ARBADDRESSTABLE_ADDRESS, ARBAGGREGATOR_ADDRESS, ARBBLS_ADDRESS, ARBDEBUG_ADDRESS,
    ARBFILTEREDTXMANAGER_ADDRESS, ARBFUNCTIONTABLE_ADDRESS, ARBGASINFO_ADDRESS, ARBINFO_ADDRESS,
    ARBNATIVETOKENMANAGER_ADDRESS, ARBOSACTS_ADDRESS, ARBOSTEST_ADDRESS, ARBOWNER_ADDRESS,
    ARBOWNERPUBLIC_ADDRESS, ARBRETRYABLETX_ADDRESS, ARBSTATISTICS_ADDRESS, ARBSYS_ADDRESS,
    ARBWASM_ADDRESS, ARBWASMCACHE_ADDRESS, P256VERIFY_ADDRESS, register_arb_precompiles,
};
use revm::{
    database::EmptyDB,
    handler::{EthPrecompiles, PrecompileProvider},
};

const ARBOS_PRECOMPILES_BEFORE_30: [Address; 14] = [
    ARBSYS_ADDRESS,
    ARBINFO_ADDRESS,
    ARBADDRESSTABLE_ADDRESS,
    ARBBLS_ADDRESS,
    ARBFUNCTIONTABLE_ADDRESS,
    ARBOSTEST_ADDRESS,
    ARBOWNERPUBLIC_ADDRESS,
    ARBGASINFO_ADDRESS,
    ARBAGGREGATOR_ADDRESS,
    ARBRETRYABLETX_ADDRESS,
    ARBSTATISTICS_ADDRESS,
    ARBOWNER_ADDRESS,
    ARBOSACTS_ADDRESS,
    ARBDEBUG_ADDRESS,
];

fn registered(arbos_version: u64) -> BTreeSet<Address> {
    let mut map =
        PrecompilesMap::from(EthPrecompiles::new(spec_id_by_arbos_version(arbos_version)));
    let block = BlockCtx::new(arbos_version, 0, 0, 0, false);
    register_arb_precompiles(
        &mut map,
        Arc::new(ArbPrecompileCtx::with_block(Arc::new(block))),
    );
    <PrecompilesMap as PrecompileProvider<EthEvmContext<EmptyDB>>>::warm_addresses(&map)
        .iter()
        .copied()
        .collect()
}

fn nitro_precompiles(arbos_version: u64) -> BTreeSet<Address> {
    let mut expected: BTreeSet<Address> = ARBOS_PRECOMPILES_BEFORE_30.into_iter().collect();
    let last_ethereum_precompile = if arbos_version < ARBOS_VERSION_30 {
        0x09
    } else if arbos_version < ARBOS_VERSION_50 {
        0x0a
    } else {
        0x11
    };
    expected.extend((0x01..=last_ethereum_precompile).map(Address::with_last_byte));
    if arbos_version >= ARBOS_VERSION_30 {
        expected.extend([P256VERIFY_ADDRESS, ARBWASM_ADDRESS, ARBWASMCACHE_ADDRESS]);
    }
    if arbos_version >= ARBOS_VERSION_41 {
        expected.insert(ARBNATIVETOKENMANAGER_ADDRESS);
    }
    if arbos_version >= ARBOS_VERSION_TRANSACTION_FILTERING {
        expected.insert(ARBFILTEREDTXMANAGER_ADDRESS);
    }
    expected
}

#[test]
fn registered_precompiles_match_nitro_at_every_arbos_version_boundary() {
    for arbos_version in [
        ARBOS_VERSION_11,
        ARBOS_VERSION_20,
        ARBOS_VERSION_30 - 1,
        ARBOS_VERSION_30,
        ARBOS_VERSION_31,
        ARBOS_VERSION_40,
        ARBOS_VERSION_41,
        ARBOS_VERSION_50 - 1,
        ARBOS_VERSION_50,
        ARBOS_VERSION_60 - 1,
        ARBOS_VERSION_60,
    ] {
        let registered = registered(arbos_version);
        let expected = nitro_precompiles(arbos_version);
        assert_eq!(
            registered,
            expected,
            "ArbOS {arbos_version}: unexpected {:?}, missing {:?}",
            registered.difference(&expected).collect::<Vec<_>>(),
            expected.difference(&registered).collect::<Vec<_>>(),
        );
    }
}
