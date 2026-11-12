// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
use std::collections::HashMap;

use alloy_primitives::{Bytes, U256};
use arb_chainspec::arbos_version::{ARBOS_VERSION_60, ARBOS_VERSION_61, ARBOS_VERSION_70};
use arb_primitives::arbos_versions::{DETERMINISTIC_FACTORY_ADDRESS, DETERMINISTIC_FACTORY_CODE};
use arb_storage::{
    ARBOS_STATE_ADDRESS, AccountBackend,
    layout::{VERSION_OFFSET, root_slot},
    set_account_code,
};
use arb_test_utils::ArbosHarness;
use arbos::{
    arbos_state::ArbosStateError,
    l1_pricing::{
        GLAMSTERDAM_COMPENSATED_PER_BATCH_GAS_COST, INITIAL_PER_BATCH_GAS_COST_V12,
        INITIAL_PER_BATCH_GAS_COST_V70, TX_COST_FLOOR_PER_TOKEN_EIP7623,
        TX_COST_FLOOR_PER_TOKEN_EIP7976,
    },
    programs::params::StylusParams,
    types::GLAMSTERDAM_BATCH_POSTING_GAS_INCREASE,
};

const UPGRADE_TIMESTAMP: u64 = 1_787_245_200;

fn arbos_storage(harness: &mut ArbosHarness) -> HashMap<U256, U256> {
    harness
        .state()
        .cache
        .accounts
        .get(&ARBOS_STATE_ADDRESS)
        .and_then(|cached| cached.account.as_ref())
        .map(|account| account.storage.clone().into_iter().collect())
        .unwrap_or_default()
}

#[test]
fn scheduled_upgrade_from_60_to_61_only_bumps_the_version() {
    let mut harness = ArbosHarness::new()
        .with_arbos_version(ARBOS_VERSION_60)
        .initialize();
    let mut arbos_state = harness.arbos_state();
    let mut backend = arbos_state.backing_storage.clone();
    arbos_state
        .schedule_arbos_upgrade(&mut backend, ARBOS_VERSION_61, UPGRADE_TIMESTAMP)
        .unwrap();
    let mut expected_storage = arbos_storage(&mut harness);
    expected_storage.insert(root_slot(VERSION_OFFSET), U256::from(ARBOS_VERSION_61));

    arbos_state
        .upgrade_arbos_version_if_necessary(harness.state(), UPGRADE_TIMESTAMP)
        .unwrap();

    assert_eq!(arbos_state.arbos_version(), ARBOS_VERSION_61);
    assert_eq!(harness.arbos_state().arbos_version(), ARBOS_VERSION_61);
    assert_eq!(arbos_storage(&mut harness), expected_storage);
}

#[test]
fn scheduled_upgrade_beyond_61_is_rejected() {
    let mut harness = ArbosHarness::new()
        .with_arbos_version(ARBOS_VERSION_61)
        .initialize();
    let mut arbos_state = harness.arbos_state();
    let mut backend = arbos_state.backing_storage.clone();
    arbos_state
        .schedule_arbos_upgrade(&mut backend, ARBOS_VERSION_61 + 1, UPGRADE_TIMESTAMP)
        .unwrap();

    let result = arbos_state.upgrade_arbos_version_if_necessary(harness.state(), UPGRADE_TIMESTAMP);

    let Err(ArbosStateError::UnsupportedScheduledVersion { version, max }) = result else {
        panic!("expected UnsupportedScheduledVersion, got {result:?}");
    };
    assert_eq!(version, ARBOS_VERSION_61 + 1);
    assert_eq!(max, ARBOS_VERSION_61);
}

#[test]
fn arbos_70_per_batch_gas_cost() {
    assert_eq!(
        upgraded_per_batch_gas_cost(true, 0),
        INITIAL_PER_BATCH_GAS_COST_V70
    );

    let cases = [
        (
            "compensated chain",
            GLAMSTERDAM_COMPENSATED_PER_BATCH_GAS_COST,
            INITIAL_PER_BATCH_GAS_COST_V70,
        ),
        (
            "default chain",
            INITIAL_PER_BATCH_GAS_COST_V12,
            INITIAL_PER_BATCH_GAS_COST_V12 - GLAMSTERDAM_BATCH_POSTING_GAS_INCREASE as i64,
        ),
        ("below the increase", 100_000, 0),
    ];
    for (name, before, want) in cases {
        assert_eq!(upgraded_per_batch_gas_cost(false, before), want, "{name}");
    }
}

#[test]
fn arbos_70_parent_gas_floor_per_token() {
    let cases = [
        (
            "EIP-7623 price",
            TX_COST_FLOOR_PER_TOKEN_EIP7623,
            TX_COST_FLOOR_PER_TOKEN_EIP7976,
        ),
        ("no floor", 0, 0),
        ("custom price", 12, 12),
        (
            "already EIP-7976 price",
            TX_COST_FLOOR_PER_TOKEN_EIP7976,
            TX_COST_FLOOR_PER_TOKEN_EIP7976,
        ),
    ];
    for (name, before, want) in cases {
        let mut harness = ArbosHarness::new()
            .with_arbos_version(ARBOS_VERSION_61)
            .initialize();
        let mut arbos_state = harness.arbos_state();
        arbos_state
            .l1_pricing_state
            .set_parent_gas_floor_per_token(harness.state(), before)
            .expect("set parent gas floor per token");

        arbos_state
            .upgrade_arbos_version(harness.state(), ARBOS_VERSION_70, false)
            .expect("upgrade to ArbOS 70");

        let got = arbos_state
            .l1_pricing_state
            .parent_gas_floor_per_token(harness.state())
            .expect("parent gas floor per token");
        assert_eq!(got, want, "{name}");
    }
}

#[test]
fn upgrade_from_61_to_70_deploys_deterministic_factory() {
    let mut harness = ArbosHarness::new()
        .with_arbos_version(ARBOS_VERSION_61)
        .initialize();
    assert!(
        !harness
            .state()
            .has_code(DETERMINISTIC_FACTORY_ADDRESS)
            .expect("read factory")
    );
    let mut arbos_state = harness.arbos_state();

    arbos_state
        .upgrade_arbos_version(harness.state(), ARBOS_VERSION_70, false)
        .expect("upgrade to ArbOS 70");

    assert_eq!(arbos_state.arbos_version(), ARBOS_VERSION_70);
    let (code, nonce) = factory_code_and_nonce(&mut harness);
    assert_eq!(code, DETERMINISTIC_FACTORY_CODE);
    assert_eq!(nonce, 1);
}

#[test]
fn upgrade_from_61_to_70_moves_stylus_to_version_4() {
    let mut harness = ArbosHarness::new()
        .with_arbos_version(ARBOS_VERSION_61)
        .initialize();
    let mut arbos_state = harness.arbos_state();
    let before = arbos_state
        .programs
        .params(harness.state())
        .expect("load Stylus params");
    assert_eq!(before.version, 3);

    arbos_state
        .upgrade_arbos_version(harness.state(), ARBOS_VERSION_70, false)
        .expect("upgrade to ArbOS 70");

    let after = arbos_state
        .programs
        .params(harness.state())
        .expect("load Stylus params");
    let expected = StylusParams {
        arbos_version: after.arbos_version,
        version: 4,
        ..before
    };
    assert_eq!(after, expected);
}

#[test]
fn upgrade_to_70_keeps_existing_factory_code() {
    let mut harness = ArbosHarness::new()
        .with_arbos_version(ARBOS_VERSION_61)
        .initialize();
    let existing = Bytes::from_static(&[0x60, 0x00, 0x60, 0x00, 0xf3]);
    set_account_code(
        harness.state(),
        DETERMINISTIC_FACTORY_ADDRESS,
        existing.clone(),
    )
    .expect("set account code");
    let mut arbos_state = harness.arbos_state();

    arbos_state
        .upgrade_arbos_version(harness.state(), ARBOS_VERSION_70, false)
        .expect("upgrade to ArbOS 70");

    let (code, nonce) = factory_code_and_nonce(&mut harness);
    assert_eq!(code, existing);
    assert_eq!(nonce, 0);
}

fn upgraded_per_batch_gas_cost(first_time: bool, before: i64) -> i64 {
    let mut harness = ArbosHarness::new()
        .with_arbos_version(ARBOS_VERSION_61)
        .initialize();
    let mut arbos_state = harness.arbos_state();
    arbos_state
        .l1_pricing_state
        .set_per_batch_gas_cost(harness.state(), before)
        .expect("set per batch gas cost");

    arbos_state
        .upgrade_arbos_version(harness.state(), ARBOS_VERSION_70, first_time)
        .expect("upgrade to ArbOS 70");

    arbos_state
        .l1_pricing_state
        .per_batch_gas_cost(harness.state())
        .expect("per batch gas cost")
}

fn factory_code_and_nonce(harness: &mut ArbosHarness) -> (Bytes, u64) {
    let account = harness
        .state()
        .cache
        .accounts
        .get(&DETERMINISTIC_FACTORY_ADDRESS)
        .and_then(|cached| cached.account.as_ref())
        .expect("factory account");
    let code = account
        .info
        .code
        .as_ref()
        .map(|bytecode| bytecode.original_bytes())
        .unwrap_or_default();
    (code, account.info.nonce)
}
