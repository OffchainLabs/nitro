// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
//! A Bridge to read from in tests: an account with the accumulator arrays laid
//! out as the contract lays them out, and a MEL config naming it, on top of
//! `arb-chain-state`'s fixtures, which this module re-exports so a test imports
//! everything from one place.

use alloy_primitives::{Address, B256, U256};
pub use arb_chain_state::test_utils::*;

use crate::slots::{
    BRIDGE_DELAYED_INBOX_ACCS_LEN_SLOT, BRIDGE_SEQUENCER_INBOX_ACCS_LEN_SLOT,
    MEL_CONFIG_BRIDGE_SLOT, array_element_slot, slot,
};

/// The Bridge in [`bridge_fixture`].
pub const BRIDGE: Address = Address::repeat_byte(0xb0);
/// A second account in [`bridge_fixture`], so its state trie branches.
pub const OTHER: Address = Address::repeat_byte(0xc0);
/// An address [`bridge_fixture`] does not hold, for absent-account cases.
pub const MISSING: Address = Address::repeat_byte(0xde);
/// The MEL config contract in every fixture, pointing at [`BRIDGE`].
pub const MEL_CONFIG: Address = Address::repeat_byte(0xcf);
/// The fixture Bridge's code hash: a deployed Bridge is a contract.
pub const BRIDGE_CODE_HASH: B256 = B256::repeat_byte(0xbc);

/// The accumulators the fixture bridge holds.
pub const SEQUENCER_ACCS: [u64; 2] = [0xa1, 0xa2];
pub const DELAYED_ACCS: [u64; 1] = [0xd1];

/// The storage word `value` as [`ParentChainState`](crate::ParentChainState)
/// returns it.
pub fn word(value: u64) -> B256 {
    B256::from(U256::from(value))
}

/// A bridge-shaped account: both array lengths, and entries of each array,
/// with the MEL config naming it, so a read can start from the config address.
pub fn bridge_fixture() -> StateFixture {
    StateFixture::build(bridge_accounts())
}

/// The [`MEL_CONFIG`] account, its Bridge slot holding `bridge`.
pub fn config_account(bridge: Address) -> AccountFixture {
    AccountFixture::with_storage(
        MEL_CONFIG,
        [(
            slot(MEL_CONFIG_BRIDGE_SLOT),
            U256::from_be_slice(bridge.as_slice()),
        )],
    )
}

fn bridge_accounts() -> Vec<AccountFixture> {
    let mut storage = vec![
        (
            slot(BRIDGE_DELAYED_INBOX_ACCS_LEN_SLOT),
            U256::from(DELAYED_ACCS.len()),
        ),
        (
            slot(BRIDGE_SEQUENCER_INBOX_ACCS_LEN_SLOT),
            U256::from(SEQUENCER_ACCS.len()),
        ),
    ];
    for (i, acc) in SEQUENCER_ACCS.iter().enumerate() {
        storage.push((
            array_element_slot(BRIDGE_SEQUENCER_INBOX_ACCS_LEN_SLOT, i as u64),
            U256::from(*acc),
        ));
    }
    for (i, acc) in DELAYED_ACCS.iter().enumerate() {
        storage.push((
            array_element_slot(BRIDGE_DELAYED_INBOX_ACCS_LEN_SLOT, i as u64),
            U256::from(*acc),
        ));
    }
    vec![
        AccountFixture::with_storage(BRIDGE, storage).with_code_hash(BRIDGE_CODE_HASH),
        // So the state trie branches rather than holding a lone leaf.
        AccountFixture::with_storage(OTHER, [(B256::repeat_byte(0x01), U256::from(5))]),
        config_account(BRIDGE),
    ]
}

/// How many entries [`deep_bridge_fixture`] puts in each accumulator array.
pub const DEEP_ACCS: u64 = 256;

/// The sequencer accumulator [`deep_bridge_fixture`] holds at `index`.
pub fn deep_sequencer_acc(index: u64) -> U256 {
    U256::from(0x5e00_0000u64 + index)
}

/// The delayed accumulator [`deep_bridge_fixture`] holds at `index`.
pub fn deep_delayed_acc(index: u64) -> U256 {
    U256::from(0xde00_0000u64 + index)
}

/// A Bridge with [`DEEP_ACCS`] entries in each array.
///
/// [`bridge_fixture`]'s five slots all sit near the storage root, so proofs
/// over it never cross a branch or an extension. This one is deep enough that
/// they do, and that an absent index ends at a diverging leaf.
pub fn deep_bridge_fixture() -> StateFixture {
    let mut storage = vec![
        (
            slot(BRIDGE_DELAYED_INBOX_ACCS_LEN_SLOT),
            U256::from(DEEP_ACCS),
        ),
        (
            slot(BRIDGE_SEQUENCER_INBOX_ACCS_LEN_SLOT),
            U256::from(DEEP_ACCS),
        ),
    ];
    for index in 0..DEEP_ACCS {
        storage.push((
            array_element_slot(BRIDGE_SEQUENCER_INBOX_ACCS_LEN_SLOT, index),
            deep_sequencer_acc(index),
        ));
        storage.push((
            array_element_slot(BRIDGE_DELAYED_INBOX_ACCS_LEN_SLOT, index),
            deep_delayed_acc(index),
        ));
    }
    StateFixture::build([
        AccountFixture::with_storage(BRIDGE, storage).with_code_hash(BRIDGE_CODE_HASH),
        AccountFixture::with_storage(OTHER, [(B256::repeat_byte(0x01), U256::from(5))]),
        config_account(BRIDGE),
    ])
}
