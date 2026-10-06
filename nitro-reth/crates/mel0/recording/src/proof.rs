// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
//! Turning a node's answers — a header and an `eth_getProof` response — into
//! oracle contents a replay can use.
//!
//! Verification reads the values back out of the nodes being recorded, through
//! the same walk the replay runs.

use std::collections::HashMap;

use alloy_primitives::{Address, B256, Bytes, U256, keccak256};
use alloy_rpc_types_eth::{EIP1186AccountProofResponse, Header};
use arb_chain_state::{BlockStateDb, PreimageType, Preimages, StorageReadError, record_preimage};

/// A proof or header that cannot be recorded as it stands.
#[derive(Debug, thiserror::Error)]
pub enum ProofError {
    #[error("header {number} RLP hashes to {computed}, but the RPC reported {reported}")]
    HeaderHashMismatch {
        number: u64,
        computed: B256,
        reported: B256,
    },

    #[error("eth_getProof for {requested} answered for {returned} instead")]
    AccountMismatch {
        requested: Address,
        returned: Address,
    },

    #[error("eth_getProof for {address} returned {got} storage proofs, expected {expected}")]
    StorageProofCountMismatch {
        address: Address,
        expected: usize,
        got: usize,
    },

    #[error(
        "eth_getProof for {address} returned a proof for slot {got} at index {index}, expected {expected}"
    )]
    StorageProofKeyMismatch {
        address: Address,
        index: usize,
        expected: B256,
        got: B256,
    },

    /// The proof does not reach, or does not decode into, what it claims.
    #[error(transparent)]
    Read(#[from] StorageReadError),

    #[error("eth_getProof reported {address} slot {slot} as {reported}, but proves it is {proven}")]
    StorageValueMismatch {
        address: Address,
        slot: B256,
        reported: U256,
        proven: U256,
    },
}

/// Records `header`'s RLP under its hash, and returns that hash.
///
/// The key is recomputed from the encoding, not taken from the RPC: an entry
/// filed under an unverified hash would never be found by a replay.
pub fn record_header(preimages: &mut Preimages, header: &Header) -> Result<B256, ProofError> {
    let encoded = alloy_rlp::encode(&header.inner);
    let computed_hash = keccak256(&encoded);
    if computed_hash != header.hash {
        return Err(ProofError::HeaderHashMismatch {
            number: header.inner.number,
            computed: computed_hash,
            reported: header.hash,
        });
    }
    record_preimage(preimages, PreimageType::Keccak256, computed_hash, encoded);
    Ok(computed_hash)
}

/// Records an `eth_getProof` response's trie nodes, returning each slot's
/// value in request order.
///
/// Values are read *out of the proof*, through a [`BlockStateDb`] on `header`
/// over the nodes being recorded, as a replay reads them; the node's own
/// reported values are only checked against them. That establishes
/// what a replay needs — these nodes reach these values — and rejects a
/// truncated proof rather than reading it as an empty slot. Nothing is recorded
/// unless all of it checks out.
pub fn record_trie_storage_proof(
    preimages: &mut Preimages,
    header: &Header,
    account: Address,
    slots: &[B256],
    proof: &EIP1186AccountProofResponse,
) -> Result<Vec<B256>, ProofError> {
    if proof.address != account {
        return Err(ProofError::AccountMismatch {
            requested: account,
            returned: proof.address,
        });
    }
    check_storage_proof_keys(proof, slots)?;

    // A scratch copy, so a bad response leaves the caller's preimages untouched.
    let mut nodes = HashMap::new();
    collect(&mut nodes, &proof.account_proof);
    for sp in &proof.storage_proof {
        collect(&mut nodes, &sp.proof);
    }

    // The database opens on a block hash, so the header rides along for the
    // walk; it is taken out again before recording, which is `record_header`'s
    // job. A header that does not hash to `header.hash` fails the open.
    nodes.insert(header.hash, alloy_rlp::encode(&header.inner));
    let mut db = BlockStateDb::open(&mut nodes, header.hash)?;
    // Walked even when no slot is asked for: the account proof is recorded too.
    db.storage_root(account)?;

    let mut values = Vec::with_capacity(proof.storage_proof.len());
    for sp in &proof.storage_proof {
        let slot = sp.key.as_b256();
        let proven = db.storage_at(account, slot)?;
        if proven != sp.value {
            return Err(ProofError::StorageValueMismatch {
                address: account,
                slot,
                reported: sp.value,
                proven,
            });
        }
        values.push(B256::from(proven));
    }
    nodes.remove(&header.hash);

    for (hash, node) in nodes {
        record_preimage(preimages, PreimageType::Keccak256, hash, node);
    }
    Ok(values)
}

/// One storage proof per requested slot, in request order.
fn check_storage_proof_keys(
    proof: &EIP1186AccountProofResponse,
    slots: &[B256],
) -> Result<(), ProofError> {
    if proof.storage_proof.len() != slots.len() {
        return Err(ProofError::StorageProofCountMismatch {
            address: proof.address,
            expected: slots.len(),
            got: proof.storage_proof.len(),
        });
    }
    for (index, (sp, expected)) in proof.storage_proof.iter().zip(slots).enumerate() {
        let got = sp.key.as_b256();
        if got != *expected {
            return Err(ProofError::StorageProofKeyMismatch {
                address: proof.address,
                index,
                expected: *expected,
                got,
            });
        }
    }
    Ok(())
}

fn collect(nodes: &mut HashMap<B256, Vec<u8>>, list: &[Bytes]) {
    for node in list {
        nodes.insert(keccak256(node), node.to_vec());
    }
}

#[cfg(test)]
mod tests {
    use alloy_rlp::Decodable;
    use alloy_trie::{Nibbles, TrieAccount, proof::verify_proof};
    use arb_chain_state::TrieWalkError;
    use mel0_chain_storage::{
        BRIDGE_DELAYED_INBOX_ACCS_LEN_SLOT, BRIDGE_SEQUENCER_INBOX_ACCS_LEN_SLOT,
        array_element_slot, slot, slot_to_u64,
        test_utils::{
            BRIDGE, DELAYED_ACCS, MISSING, OTHER, SEQUENCER_ACCS, StateFixture, assert_proven,
            assert_slot_proven, bridge_fixture, header_at, keccak_bucket, leaf_trie,
        },
    };

    use super::*;

    /// The header the proofs are checked against: the fixture's state root.
    fn pinned(fixture: &StateFixture) -> Header {
        header_at(42, fixture.state_root())
    }

    /// Length and element 0 are one keccak apart as slots, two as trie paths;
    /// one hash too few reads the length.
    #[test]
    fn array_length_and_first_element_are_distinct_leaves() {
        let fixture = bridge_fixture();
        let length_slot = slot(BRIDGE_SEQUENCER_INBOX_ACCS_LEN_SLOT);
        let element_slot = array_element_slot(BRIDGE_SEQUENCER_INBOX_ACCS_LEN_SLOT, 0);

        // The element's *slot* is the hash of the length slot ...
        assert_eq!(element_slot, keccak256(length_slot));
        // ... so their trie *paths* differ by one more hash.
        assert_ne!(keccak256(length_slot), keccak256(element_slot));

        let slots = [length_slot, element_slot];
        let resp = fixture.eip1186_response(BRIDGE, &slots);
        let mut preimages = Preimages::new();
        let values =
            record_trie_storage_proof(&mut preimages, &pinned(&fixture), BRIDGE, &slots, &resp)
                .unwrap();

        assert_eq!(slot_to_u64(values[0]), SEQUENCER_ACCS.len() as u64);
        assert_eq!(slot_to_u64(values[1]), SEQUENCER_ACCS[0]);

        let nodes = keccak_bucket(&preimages);
        let storage_root = fixture.storage_root(BRIDGE);
        assert_slot_proven(
            &nodes,
            storage_root,
            length_slot,
            Some(U256::from(SEQUENCER_ACCS.len())),
        );
        assert_slot_proven(
            &nodes,
            storage_root,
            element_slot,
            Some(U256::from(SEQUENCER_ACCS[0])),
        );
    }

    #[test]
    fn recorded_nodes_are_keyed_by_their_own_hash() {
        let slots = [slot(BRIDGE_SEQUENCER_INBOX_ACCS_LEN_SLOT)];
        let fixture = bridge_fixture();
        let resp = fixture.eip1186_response(BRIDGE, &slots);
        let mut preimages = Preimages::new();
        record_trie_storage_proof(&mut preimages, &pinned(&fixture), BRIDGE, &slots, &resp)
            .unwrap();

        let nodes = keccak_bucket(&preimages);
        assert!(!nodes.is_empty());
        for (hash, value) in &nodes {
            assert_eq!(keccak256(value), *hash);
        }
        for node in resp
            .account_proof
            .iter()
            .chain(resp.storage_proof.iter().flat_map(|sp| sp.proof.iter()))
        {
            assert_eq!(nodes.get(&keccak256(node)), Some(&node.to_vec()));
        }
    }

    #[test]
    fn recording_twice_changes_nothing() {
        let slots = [
            slot(BRIDGE_DELAYED_INBOX_ACCS_LEN_SLOT),
            slot(BRIDGE_SEQUENCER_INBOX_ACCS_LEN_SLOT),
        ];
        let fixture = bridge_fixture();
        let resp = fixture.eip1186_response(BRIDGE, &slots);

        let mut once = Preimages::new();
        record_trie_storage_proof(&mut once, &pinned(&fixture), BRIDGE, &slots, &resp).unwrap();
        let mut twice = once.clone();
        record_trie_storage_proof(&mut twice, &pinned(&fixture), BRIDGE, &slots, &resp).unwrap();

        assert_eq!(keccak_bucket(&once), keccak_bucket(&twice));
    }

    #[test]
    fn recording_leaves_other_preimage_buckets_alone() {
        let slots = [slot(BRIDGE_SEQUENCER_INBOX_ACCS_LEN_SLOT)];
        let fixture = bridge_fixture();
        let resp = fixture.eip1186_response(BRIDGE, &slots);

        let mut preimages = Preimages::new();
        preimages.insert(
            PreimageType::Sha2_256,
            HashMap::from([(B256::repeat_byte(0xee), vec![1, 2, 3])]),
        );
        record_trie_storage_proof(&mut preimages, &pinned(&fixture), BRIDGE, &slots, &resp)
            .unwrap();

        assert_eq!(
            preimages[&PreimageType::Sha2_256],
            HashMap::from([(B256::repeat_byte(0xee), vec![1, 2, 3])])
        );
    }

    /// The contract recording exists for: from the state root, hash lookups
    /// alone reach the account, its storage root, and every value. Checked with
    /// alloy-trie's verifier, independent of the walk that recorded them.
    #[test]
    fn recorded_set_carries_a_replay_from_state_root_to_values() {
        let fixture = bridge_fixture();
        let slots = [
            slot(BRIDGE_DELAYED_INBOX_ACCS_LEN_SLOT),
            slot(BRIDGE_SEQUENCER_INBOX_ACCS_LEN_SLOT),
            array_element_slot(BRIDGE_SEQUENCER_INBOX_ACCS_LEN_SLOT, 0),
            array_element_slot(BRIDGE_SEQUENCER_INBOX_ACCS_LEN_SLOT, 1),
        ];
        let resp = fixture.eip1186_response(BRIDGE, &slots);

        let mut preimages = Preimages::new();
        let values =
            record_trie_storage_proof(&mut preimages, &pinned(&fixture), BRIDGE, &slots, &resp)
                .unwrap();
        let nodes = keccak_bucket(&preimages);

        // Take the storage root from the leaf, not the fixture.
        let account_leaf = alloy_rlp::encode(fixture.trie_account(BRIDGE).unwrap());
        assert_proven(
            &nodes,
            fixture.state_root(),
            keccak256(BRIDGE),
            Some(account_leaf.clone()),
        );
        let storage_root = TrieAccount::decode(&mut account_leaf.as_slice())
            .unwrap()
            .storage_root;
        assert_eq!(storage_root, fixture.storage_root(BRIDGE));

        for (slot, value) in slots.iter().zip(&values) {
            assert_proven(
                &nodes,
                storage_root,
                keccak256(slot),
                Some(alloy_rlp::encode(U256::from_be_bytes(value.0))),
            );
        }
        assert_eq!(slot_to_u64(values[0]), DELAYED_ACCS.len() as u64);
        assert_eq!(slot_to_u64(values[1]), SEQUENCER_ACCS.len() as u64);
        for (value, acc) in values[2..].iter().zip(&SEQUENCER_ACCS) {
            assert_eq!(slot_to_u64(*value), *acc);
        }
    }

    #[test]
    fn absent_slots_and_accounts_record_their_exclusion_proofs() {
        let fixture = bridge_fixture();
        let unset = [slot(99)];
        let resp = fixture.eip1186_response(BRIDGE, &unset);

        let mut preimages = Preimages::new();
        let values =
            record_trie_storage_proof(&mut preimages, &pinned(&fixture), BRIDGE, &unset, &resp)
                .unwrap();
        assert_eq!(values, vec![B256::ZERO]);
        assert_proven(
            &keccak_bucket(&preimages),
            fixture.storage_root(BRIDGE),
            keccak256(unset[0]),
            None,
        );

        let resp = fixture.eip1186_response(MISSING, &[]);
        let mut preimages = Preimages::new();
        record_trie_storage_proof(&mut preimages, &pinned(&fixture), MISSING, &[], &resp).unwrap();
        assert_proven(
            &keccak_bucket(&preimages),
            fixture.state_root(),
            keccak256(MISSING),
            None,
        );
    }

    /// Settled by the account proof, not the balance and hashes the node
    /// reports beside it.
    #[test]
    fn slots_of_an_absent_account_are_zero_whatever_the_node_reports() {
        let fixture = bridge_fixture();
        let slots = [slot(BRIDGE_SEQUENCER_INBOX_ACCS_LEN_SLOT)];
        let mut resp = fixture.eip1186_response(MISSING, &slots);
        // None of these are read.
        resp.nonce = 42;
        resp.balance = U256::from(1_000);
        resp.storage_hash = B256::repeat_byte(0x77);
        resp.code_hash = B256::repeat_byte(0x88);

        let mut preimages = Preimages::new();
        let values =
            record_trie_storage_proof(&mut preimages, &pinned(&fixture), MISSING, &slots, &resp)
                .unwrap();

        assert_eq!(values, vec![B256::ZERO]);
    }

    /// A stale or invented `storage_hash` must not steer which trie the storage
    /// proofs are checked against.
    #[test]
    fn the_storage_root_comes_from_the_account_leaf_not_the_reported_field() {
        let fixture = bridge_fixture();
        let slots = [slot(BRIDGE_SEQUENCER_INBOX_ACCS_LEN_SLOT)];
        let mut resp = fixture.eip1186_response(BRIDGE, &slots);
        assert_eq!(resp.storage_hash, fixture.storage_root(BRIDGE));
        // The account exists, so the leaf decides; the reported field is a lie.
        resp.storage_hash = B256::repeat_byte(0x77);

        let mut preimages = Preimages::new();
        let values =
            record_trie_storage_proof(&mut preimages, &pinned(&fixture), BRIDGE, &slots, &resp)
                .unwrap();

        assert_eq!(slot_to_u64(values[0]), SEQUENCER_ACCS.len() as u64);
    }

    /// `verify_proof` accepts exactly this, which is why we do not use it.
    #[test]
    fn a_truncated_proof_is_not_read_as_an_empty_slot() {
        let fixture = bridge_fixture();
        let slots = [slot(BRIDGE_SEQUENCER_INBOX_ACCS_LEN_SLOT)];
        let mut resp = fixture.eip1186_response(BRIDGE, &slots);

        let honest = resp.storage_proof[0].proof.clone();
        assert!(honest.len() > 1, "need a node below the root to drop");
        resp.storage_proof[0].value = U256::ZERO;
        resp.storage_proof[0].proof = honest[..honest.len() - 1].to_vec();

        // alloy-trie is satisfied: stopping early looks like absence to it.
        verify_proof(
            fixture.storage_root(BRIDGE),
            Nibbles::unpack(keccak256(slots[0])),
            None,
            resp.storage_proof[0].proof.iter(),
        )
        .expect("verify_proof accepts the truncated proof, which is why we do not use it");

        let mut preimages = Preimages::new();
        let err =
            record_trie_storage_proof(&mut preimages, &pinned(&fixture), BRIDGE, &slots, &resp)
                .unwrap_err();

        let dropped = keccak256(&honest[honest.len() - 1]);
        assert!(
            matches!(
                &err,
                ProofError::Read(StorageReadError::SlotUnresolved { source, .. })
                    if **source == TrieWalkError::MissingNode { hash: dropped }
            ),
            "the dropped node should be what stopped the read, got {err}"
        );
        assert!(preimages.is_empty());
    }

    #[test]
    fn a_truncated_account_proof_is_not_read_as_a_missing_account() {
        let fixture = bridge_fixture();
        let mut resp = fixture.eip1186_response(BRIDGE, &[]);
        let honest = resp.account_proof.clone();
        assert!(honest.len() > 1, "need a node below the root to drop");
        resp.account_proof = honest[..honest.len() - 1].to_vec();

        let mut preimages = Preimages::new();
        let err = record_trie_storage_proof(&mut preimages, &pinned(&fixture), BRIDGE, &[], &resp)
            .unwrap_err();

        let dropped = keccak256(&honest[honest.len() - 1]);
        assert!(
            matches!(
                &err,
                ProofError::Read(StorageReadError::AccountUnresolved { source, .. })
                    if **source == TrieWalkError::MissingNode { hash: dropped }
            ),
            "the dropped node should be what stopped the read, got {err}"
        );
        assert!(preimages.is_empty());
    }

    /// The proof is genuine, so only the address binding catches it.
    #[test]
    fn a_proof_for_another_account_is_refused() {
        let fixture = bridge_fixture();
        let slots = [slot(BRIDGE_SEQUENCER_INBOX_ACCS_LEN_SLOT)];
        let impostor = fixture.eip1186_response(OTHER, &slots);

        let mut preimages = Preimages::new();
        let err =
            record_trie_storage_proof(&mut preimages, &pinned(&fixture), BRIDGE, &slots, &impostor)
                .unwrap_err();

        assert!(matches!(
            err,
            ProofError::AccountMismatch {
                requested: BRIDGE,
                returned: OTHER
            }
        ));
        assert!(preimages.is_empty());
    }

    #[test]
    fn a_tampered_proof_node_is_rejected_and_records_nothing() {
        let fixture = bridge_fixture();
        let slots = [slot(BRIDGE_SEQUENCER_INBOX_ACCS_LEN_SLOT)];
        let mut resp = fixture.eip1186_response(BRIDGE, &slots);
        let mut root_node = resp.account_proof[0].to_vec();
        let last = root_node.len() - 1;
        root_node[last] ^= 0xff;
        resp.account_proof[0] = root_node.into();

        let mut preimages = Preimages::new();
        let err =
            record_trie_storage_proof(&mut preimages, &pinned(&fixture), BRIDGE, &slots, &resp)
                .unwrap_err();

        // Content addressing makes forgery indistinguishable from omission:
        // the tampered node no longer hashes to the root the walk asks for.
        assert!(
            matches!(
                &err,
                ProofError::Read(StorageReadError::AccountUnresolved { source, .. })
                    if **source == TrieWalkError::MissingNode { hash: fixture.state_root() }
            ),
            "the state root should be what goes missing, got {err}"
        );
        assert!(preimages.is_empty(), "a rejected proof must record nothing");
    }

    #[test]
    fn a_claimed_value_the_proof_does_not_support_is_rejected() {
        let fixture = bridge_fixture();
        let slots = [slot(BRIDGE_SEQUENCER_INBOX_ACCS_LEN_SLOT)];
        let mut resp = fixture.eip1186_response(BRIDGE, &slots);
        resp.storage_proof[0].value = U256::from(999);

        let mut preimages = Preimages::new();
        let err =
            record_trie_storage_proof(&mut preimages, &pinned(&fixture), BRIDGE, &slots, &resp)
                .unwrap_err();

        assert!(matches!(
            err,
            ProofError::StorageValueMismatch {
                reported,
                proven,
                ..
            } if reported == U256::from(999) && proven == U256::from(SEQUENCER_ACCS.len())
        ));
        assert!(preimages.is_empty());
    }

    #[test]
    fn header_is_recorded_under_the_hash_of_its_own_encoding() {
        let fixture = bridge_fixture();
        let header = header_at(42, fixture.state_root());

        let mut preimages = Preimages::new();
        let hash = record_header(&mut preimages, &header).unwrap();

        // Exactly one entry, under the hash the chain knows the header by.
        let recorded = keccak_bucket(&preimages);
        assert_eq!(recorded.len(), 1);
        let bytes = &recorded[&header.hash];
        assert_eq!(hash, header.hash);
        assert_eq!(keccak256(bytes), header.hash);
        assert_eq!(
            alloy_consensus::Header::decode(&mut bytes.as_slice()).unwrap(),
            header.inner
        );
    }

    #[test]
    fn a_header_whose_reported_hash_is_wrong_is_rejected() {
        let mut header = header_at(42, B256::repeat_byte(0x33));
        header.hash = B256::repeat_byte(0x66);

        let mut preimages = Preimages::new();
        let err = record_header(&mut preimages, &header).unwrap_err();

        assert!(matches!(
            err,
            ProofError::HeaderHashMismatch { number: 42, .. }
        ));
        assert!(preimages.is_empty());
    }

    #[test]
    fn storage_proofs_must_line_up_with_the_request() {
        let fixture = bridge_fixture();
        let slots = [
            slot(BRIDGE_DELAYED_INBOX_ACCS_LEN_SLOT),
            slot(BRIDGE_SEQUENCER_INBOX_ACCS_LEN_SLOT),
        ];
        let resp = fixture.eip1186_response(BRIDGE, &slots);
        let header = pinned(&fixture);

        let mut preimages = Preimages::new();
        let err = record_trie_storage_proof(&mut preimages, &header, BRIDGE, &slots[..1], &resp)
            .unwrap_err();
        assert!(matches!(
            err,
            ProofError::StorageProofCountMismatch {
                expected: 1,
                got: 2,
                ..
            }
        ));
        assert!(preimages.is_empty());

        let swapped = [
            slot(BRIDGE_SEQUENCER_INBOX_ACCS_LEN_SLOT),
            slot(BRIDGE_DELAYED_INBOX_ACCS_LEN_SLOT),
        ];
        let err = record_trie_storage_proof(&mut preimages, &header, BRIDGE, &swapped, &resp)
            .unwrap_err();
        assert!(matches!(
            err,
            ProofError::StorageProofKeyMismatch { index: 0, expected, got, .. }
                if expected == swapped[0] && got == slots[0]
        ));
        assert!(preimages.is_empty());
    }

    /// Every other rejection test fails on the first or only slot, so
    /// recording slot by slot would still pass them. Here the first two slots
    /// prove fine and the third is truncated.
    #[test]
    fn a_rejection_on_the_last_slot_still_records_nothing() {
        let fixture = bridge_fixture();
        let slots = [
            slot(BRIDGE_DELAYED_INBOX_ACCS_LEN_SLOT),
            slot(BRIDGE_SEQUENCER_INBOX_ACCS_LEN_SLOT),
            array_element_slot(BRIDGE_SEQUENCER_INBOX_ACCS_LEN_SLOT, 0),
        ];
        let mut resp = fixture.eip1186_response(BRIDGE, &slots);
        let last = resp.storage_proof.len() - 1;
        let honest = resp.storage_proof[last].proof.clone();
        assert!(honest.len() > 1, "need a node below the root to drop");
        resp.storage_proof[last].value = U256::ZERO;
        resp.storage_proof[last].proof = honest[..honest.len() - 1].to_vec();

        let mut preimages = Preimages::new();
        let err =
            record_trie_storage_proof(&mut preimages, &pinned(&fixture), BRIDGE, &slots, &resp)
                .unwrap_err();

        assert!(matches!(
            err,
            ProofError::Read(StorageReadError::SlotUnresolved { slot, .. }) if slot == slots[last]
        ));
        assert!(
            preimages.is_empty(),
            "the two slots that checked out must not be left behind"
        );
    }

    /// An undecodable account leaf must not read as empty storage, which would
    /// make every slot of the account read as zero.
    #[test]
    fn an_account_leaf_that_is_not_an_account_is_rejected() {
        // A leaf at the Bridge's path holding something that is not an account.
        let (state_root, account_leaf) = leaf_trie(keccak256(BRIDGE), vec![0x01]);
        let resp = EIP1186AccountProofResponse {
            address: BRIDGE,
            account_proof: vec![account_leaf.into()],
            ..Default::default()
        };

        let mut preimages = Preimages::new();
        let err = record_trie_storage_proof(
            &mut preimages,
            &header_at(42, state_root),
            BRIDGE,
            &[],
            &resp,
        )
        .unwrap_err();

        assert!(matches!(
            err,
            ProofError::Read(StorageReadError::MalformedAccountLeaf { address, .. })
                if address == BRIDGE
        ));
        assert!(preimages.is_empty());
    }

    #[test]
    fn a_storage_leaf_that_is_not_a_word_is_rejected() {
        let length_slot = slot(BRIDGE_SEQUENCER_INBOX_ACCS_LEN_SLOT);
        // 33 bytes: one more than a word, so `U256::decode` refuses it.
        let (storage_root, storage_leaf) =
            leaf_trie(keccak256(length_slot), alloy_rlp::encode(&[0xffu8; 33][..]));
        let account = alloy_trie::TrieAccount {
            nonce: 1,
            balance: U256::ZERO,
            storage_root,
            code_hash: alloy_trie::KECCAK_EMPTY,
        };
        let (state_root, account_leaf) = leaf_trie(keccak256(BRIDGE), alloy_rlp::encode(account));

        let resp = EIP1186AccountProofResponse {
            address: BRIDGE,
            storage_hash: storage_root,
            account_proof: vec![account_leaf.into()],
            storage_proof: vec![alloy_rpc_types_eth::EIP1186StorageProof {
                key: length_slot.into(),
                value: U256::ZERO,
                proof: vec![storage_leaf.into()],
            }],
            ..Default::default()
        };

        let mut preimages = Preimages::new();
        let err = record_trie_storage_proof(
            &mut preimages,
            &header_at(42, state_root),
            BRIDGE,
            &[length_slot],
            &resp,
        )
        .unwrap_err();

        assert!(matches!(
            err,
            ProofError::Read(StorageReadError::MalformedStorageLeaf { address, slot, .. })
                if address == BRIDGE && slot == length_slot
        ));
        assert!(preimages.is_empty());
    }
}
