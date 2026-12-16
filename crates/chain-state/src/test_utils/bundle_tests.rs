// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
//! Tests that a bundle and the hand-written fixture of the same state agree.
//!
//! The point of [`StateFixture::from_bundle`] is that a test can build its
//! starting state by running real code instead of transcribing slots, so every
//! test here pins it against the transcription it replaces.

use alloy_primitives::{Address, B256, Bytes, U256, keccak256};
use revm::{
    Database,
    database::BundleState,
    primitives::{KECCAK_EMPTY, StorageKey, StorageKeyMap, StorageValue},
    state::{AccountInfo, Bytecode},
};

use crate::{
    BlockStateDb, Preimages,
    test_utils::{AccountFixture, StateFixture, file_header},
};

const ALICE: Address = Address::repeat_byte(0xaa);
const BOB: Address = Address::repeat_byte(0xbb);

const SLOT_1: U256 = U256::from_limbs([1, 0, 0, 0]);
const SLOT_2: U256 = U256::from_limbs([2, 0, 0, 0]);
/// Written during execution and then cleared: zero is absence on chain, so it
/// must not reach the trie as a leaf.
const SLOT_CLEARED: U256 = U256::from_limbs([3, 0, 0, 0]);

fn info(nonce: u64, balance: u64) -> AccountInfo {
    AccountInfo {
        nonce,
        balance: U256::from(balance),
        code_hash: KECCAK_EMPTY,
        ..Default::default()
    }
}

fn storage(
    slots: impl IntoIterator<Item = (U256, u64)>,
) -> StorageKeyMap<(StorageValue, StorageValue)> {
    slots
        .into_iter()
        .map(|(slot, value)| (StorageKey::from(slot), (U256::ZERO, U256::from(value))))
        .collect()
}

/// Alice with two live slots and one cleared, Bob with none.
fn bundle() -> BundleState {
    BundleState::builder(0..=0)
        .state_present_account_info(ALICE, info(7, 1_000))
        .state_storage(
            ALICE,
            storage([(SLOT_1, 11), (SLOT_2, 22), (SLOT_CLEARED, 0)]),
        )
        .state_present_account_info(BOB, info(1, 0))
        .build()
}

/// The same state, written out by hand the way the existing fixtures are.
fn transcribed_accounts() -> Vec<AccountFixture> {
    let mut alice = AccountFixture::with_storage(
        ALICE,
        [
            (B256::from(SLOT_1), U256::from(11u64)),
            (B256::from(SLOT_2), U256::from(22u64)),
        ],
    );
    alice.nonce = 7;
    alice.balance = U256::from(1_000u64);
    vec![alice, AccountFixture::with_storage(BOB, [])]
}

fn transcribed() -> StateFixture {
    StateFixture::build(transcribed_accounts())
}

#[test]
fn bundle_and_transcription_produce_the_same_root() {
    assert_eq!(
        StateFixture::from_bundle(&bundle()).state_root(),
        transcribed().state_root(),
        "converting a bundle disagrees with writing the same state out by hand"
    );
}

#[test]
fn storage_roots_survive_the_conversion() {
    let from_bundle = StateFixture::from_bundle(&bundle());
    let by_hand = transcribed();
    for address in [ALICE, BOB] {
        assert_eq!(
            from_bundle.storage_root(address),
            by_hand.storage_root(address),
            "{address} storage root differs"
        );
    }
}

#[test]
fn a_cleared_slot_is_absent_rather_than_zero() {
    let fixture = StateFixture::from_bundle(&bundle());
    let proof = fixture.eip1186_response(ALICE, &[B256::from(SLOT_CLEARED)]);
    assert_eq!(
        proof.storage_proof[0].value,
        U256::ZERO,
        "a cleared slot must prove absent"
    );
    // The root is the honest check: a zero leaf would change it.
    assert_eq!(fixture.state_root(), transcribed().state_root());
}

#[test]
fn an_empty_account_is_dropped() {
    // Touched during execution but left at nonce 0, balance 0, no code: EIP-161
    // says the trie does not hold it.
    let with_empty = BundleState::builder(0..=0)
        .state_present_account_info(ALICE, info(7, 1_000))
        .state_storage(ALICE, storage([(SLOT_1, 11), (SLOT_2, 22)]))
        .state_present_account_info(BOB, info(1, 0))
        .state_present_account_info(Address::repeat_byte(0xcc), info(0, 0))
        .build();

    assert_eq!(
        StateFixture::from_bundle(&with_empty).state_root(),
        transcribed().state_root(),
        "an empty account reached the trie"
    );
}

#[test]
fn a_destroyed_account_is_dropped() {
    let mut destroyed = bundle();
    destroyed
        .state
        .get_mut(&BOB)
        .expect("bob is in the bundle")
        .info = None;

    let mut without_bob = transcribed_accounts();
    without_bob.retain(|a| a.address != BOB);

    assert_eq!(
        StateFixture::from_bundle(&destroyed).state_root(),
        StateFixture::build(without_bob).state_root(),
        "an account the bundle destroyed reached the trie"
    );
}

#[test]
fn a_recorded_bundle_serves_every_read() {
    let fixture = StateFixture::from_bundle(&bundle());
    let mut preimages = Preimages::default();
    fixture.record_all(&mut preimages);
    let last = file_header(&mut preimages, 9, B256::ZERO, fixture.state_root());

    let mut db = BlockStateDb::open(preimages, last).expect("open over the recorded fixture");

    let alice = db.basic(ALICE).unwrap().expect("alice is in the trie");
    assert_eq!(alice.nonce, 7);
    assert_eq!(alice.balance, U256::from(1_000u64));

    assert_eq!(db.storage(ALICE, SLOT_1).unwrap(), U256::from(11u64));
    assert_eq!(db.storage(ALICE, SLOT_2).unwrap(), U256::from(22u64));

    // Neither was named when recording, and both resolve by exclusion.
    assert_eq!(
        db.storage(ALICE, SLOT_CLEARED).unwrap(),
        U256::ZERO,
        "a cleared slot must read back zero, not fail"
    );
    assert_eq!(
        db.basic(Address::repeat_byte(0xee)).unwrap(),
        None,
        "an account that was never in the bundle must prove absent"
    );
}

#[test]
fn an_account_with_code_keeps_it() {
    let code = Bytes::from_static(&[0xFE]);
    let with_code = BundleState::builder(0..=0)
        .state_present_account_info(
            ALICE,
            AccountInfo {
                code_hash: keccak256(&code),
                code: Some(Bytecode::new_raw(code.clone())),
                ..info(1, 0)
            },
        )
        .build();

    let fixture = StateFixture::from_bundle(&with_code);
    let mut preimages = Preimages::default();
    fixture.record_all(&mut preimages);
    let last = file_header(&mut preimages, 9, B256::ZERO, fixture.state_root());

    let mut db = BlockStateDb::open(preimages, last).unwrap();
    let account = db.basic(ALICE).unwrap().expect("alice is in the trie");
    assert_eq!(
        account.code_hash,
        keccak256(&code),
        "the leaf must commit the deployed code"
    );
    assert_eq!(
        db.code_by_hash(account.code_hash).unwrap().original_bytes(),
        code,
        "the oracle must serve the code the leaf commits"
    );
}

#[test]
#[should_panic(expected = "that the bundle does not carry")]
fn code_the_bundle_does_not_carry_is_refused() {
    let orphaned = BundleState::builder(0..=0)
        .state_present_account_info(
            ALICE,
            AccountInfo {
                code_hash: keccak256([0x60, 0x00]),
                ..info(1, 0)
            },
        )
        .build();

    StateFixture::from_bundle(&orphaned);
}
