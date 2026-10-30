// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
use std::collections::HashMap;

use alloy_primitives::U256;
use arb_chainspec::arbos_version::{ARBOS_VERSION_60, ARBOS_VERSION_61};
use arb_storage::{
    ARBOS_STATE_ADDRESS,
    layout::{VERSION_OFFSET, root_slot},
};
use arb_test_utils::ArbosHarness;
use arbos::arbos_state::ArbosStateError;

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
        .upgrade_arbos_version_if_necessary(&mut backend, UPGRADE_TIMESTAMP)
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

    let result = arbos_state.upgrade_arbos_version_if_necessary(&mut backend, UPGRADE_TIMESTAMP);

    let Err(ArbosStateError::UnsupportedScheduledVersion { version, max }) = result else {
        panic!("expected UnsupportedScheduledVersion, got {result:?}");
    };
    assert_eq!(version, ARBOS_VERSION_61 + 1);
    assert_eq!(max, ARBOS_VERSION_61);
}
