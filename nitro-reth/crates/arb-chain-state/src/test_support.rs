// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
//! A small recorded state for the database tests: two accounts, one with
//! storage, under a header chain, all filed by hash the way a recording node
//! leaves them.

use std::cell::Cell;

use alloy_consensus::Header;
use alloy_primitives::{Address, B256, U256, keccak256};
use mel0_chain_storage::{
    PreimageError, PreimageResolver, PreimageType, Preimages, record_preimage,
    test_utils::{AccountFixture, StateFixture, record_proof_node_preimages},
};

pub const ALICE: Address = Address::repeat_byte(0xaa);
pub const BOB: Address = Address::repeat_byte(0xbb);
/// Never in the trie: reads of it must be proven absent, not fail.
pub const NOBODY: Address = Address::repeat_byte(0xee);

pub const SLOT_1: B256 = B256::with_last_byte(1);
pub const SLOT_2: B256 = B256::with_last_byte(2);
/// Never written: a read must come back zero by exclusion proof.
pub const SLOT_EMPTY: B256 = B256::with_last_byte(9);

pub const ALICE_BALANCE: u64 = 1_000;
pub const ALICE_NONCE: u64 = 7;
pub const SLOT_1_VALUE: u64 = 11;
pub const SLOT_2_VALUE: u64 = 22;

/// Alice with two storage words and Bob with none.
pub fn fixture() -> StateFixture {
    let mut alice = AccountFixture::with_storage(
        ALICE,
        [
            (SLOT_1, U256::from(SLOT_1_VALUE)),
            (SLOT_2, U256::from(SLOT_2_VALUE)),
        ],
    );
    alice.balance = U256::from(ALICE_BALANCE);
    alice.nonce = ALICE_NONCE;
    let bob = AccountFixture::with_storage(BOB, []);
    StateFixture::build([alice, bob])
}

/// Files a header under the hash of its encoding and returns that hash.
pub fn file_header(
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

/// Files every trie node an `eth_getProof` for each read would return.
pub fn record_reads(
    preimages: &mut Preimages,
    fixture: &StateFixture,
    reads: &[(Address, &[B256])],
) {
    for (address, slots) in reads {
        record_proof_node_preimages(preimages, &fixture.eip1186_response(*address, slots));
    }
}

/// The whole fixture, provable for every account and slot the tests touch,
/// under a last header numbered `last_number`. Returns the preimages and the
/// last block's hash.
pub fn recorded(last_number: u64) -> (Preimages, B256) {
    let fixture = fixture();
    let mut preimages = Preimages::default();
    record_reads(
        &mut preimages,
        &fixture,
        &[
            (ALICE, &[SLOT_1, SLOT_2, SLOT_EMPTY]),
            (BOB, &[SLOT_1]),
            (NOBODY, &[]),
        ],
    );
    let last = file_header(
        &mut preimages,
        last_number,
        B256::ZERO,
        fixture.state_root(),
    );
    (preimages, last)
}

/// Counts resolutions, so a test can show a read was served from cache.
pub struct CountingResolver<'a> {
    inner: &'a Preimages,
    pub calls: Cell<usize>,
}

impl<'a> CountingResolver<'a> {
    pub fn new(inner: &'a Preimages) -> Self {
        Self {
            inner,
            calls: Cell::new(0),
        }
    }
}

impl PreimageResolver for CountingResolver<'_> {
    fn resolve_typed_preimage(
        &self,
        preimage_type: PreimageType,
        hash: B256,
    ) -> Result<Vec<u8>, PreimageError> {
        self.calls.set(self.calls.get() + 1);
        self.inner.resolve_typed_preimage(preimage_type, hash)
    }
}
