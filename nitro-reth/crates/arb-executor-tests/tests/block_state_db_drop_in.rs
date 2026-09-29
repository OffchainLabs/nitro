// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
//! revm's `State`, the executor's database layer, reads through `BlockStateDb`
//! over recorded preimages instead of a state provider.

use alloy_consensus::Header;
use alloy_primitives::{Address, B256, U256, keccak256};
use arb_chain_state::BlockStateDb;
use mel0_chain_storage::{
    PreimageType, Preimages, record_preimage,
    test_utils::{AccountFixture, StateFixture, record_proof_node_preimages},
};
use revm::{
    Database,
    database::{State, StateBuilder},
    primitives::{StorageKey, StorageValue},
};

const ALICE: Address = Address::repeat_byte(0xaa);
const SLOT: B256 = B256::with_last_byte(1);
const LAST_NUMBER: u64 = 9;

/// Files a header under the hash of its encoding and returns that hash.
fn file_header(
    preimages: &mut Preimages,
    number: u64,
    parent_hash: B256,
    state_root: B256,
) -> B256 {
    let header = Header {
        number,
        parent_hash,
        state_root,
        ..Default::default()
    };
    let encoded = alloy_rlp::encode(&header);
    let hash = keccak256(&encoded);
    record_preimage(preimages, PreimageType::Keccak256, hash, encoded);
    hash
}

/// Alice with one storage word, provable, under a two-header chain; returns
/// the state and the hashes of the parent and last blocks.
fn recorded_state() -> (State<BlockStateDb<Preimages>>, [B256; 2]) {
    let mut alice = AccountFixture::with_storage(ALICE, [(SLOT, U256::from(42))]);
    alice.balance = U256::from(1_000);
    let fixture = StateFixture::build([alice]);

    let mut preimages = Preimages::default();
    record_proof_node_preimages(&mut preimages, &fixture.eip1186_response(ALICE, &[SLOT]));
    let root = fixture.state_root();
    let parent_hash = file_header(
        &mut preimages,
        LAST_NUMBER - 1,
        B256::repeat_byte(0x66),
        root,
    );
    let last_hash = file_header(&mut preimages, LAST_NUMBER, parent_hash, root);

    let db = BlockStateDb::open(preimages, last_hash).expect("last header is recorded");
    let state = StateBuilder::new()
        .with_database(db)
        .with_bundle_update()
        .build();
    (state, [parent_hash, last_hash])
}

#[test]
fn revm_state_reads_through_the_block_state_db() {
    let (mut state, [parent_hash, last_hash]) = recorded_state();

    let alice = state.basic(ALICE).unwrap().expect("alice is in the trie");
    assert_eq!(alice.balance, U256::from(1_000));
    assert_eq!(
        state.storage(ALICE, StorageKey::from(1)).unwrap(),
        StorageValue::from(42)
    );
    assert_eq!(state.block_hash(LAST_NUMBER).unwrap(), last_hash);
    // The executor's pre-execution step asks for these: one header walked.
    assert_eq!(state.block_hash(LAST_NUMBER - 1).unwrap(), parent_hash);
    assert_eq!(state.basic(Address::repeat_byte(0xee)).unwrap(), None);
}
