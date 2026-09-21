// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
//! Turning a node's answers — a header, and an `eth_getProof` response — into
//! oracle contents a replay can use.
//!
//! Verification walks the very nodes being recorded, using
//! [`mel0_chain_storage::read_trie_value`]: the same walker the replay will run.

use std::collections::HashMap;

use alloy_primitives::{Address, B256, Bytes, U256, keccak256};
use alloy_rlp::Decodable;
use alloy_rpc_types_eth::{EIP1186AccountProofResponse, Header};
use alloy_trie::{EMPTY_ROOT_HASH, TrieAccount};
use mel0_chain_storage::{
    PreimageType, Preimages, TrieWalkError, read_trie_value, record_preimage,
};

/// A proof or header that does not check out, and so cannot be recorded.
///
/// The header is included because it is what proves the state root the proof is
/// checked against.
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

    #[error("proof of account {address} against state root {state_root} is incomplete: {source}")]
    IncompleteAccountProof {
        address: Address,
        state_root: B256,
        source: Box<TrieWalkError>,
    },

    #[error(
        "proof of {address} slot {slot} against storage root {storage_root} is incomplete: {source}"
    )]
    IncompleteStorageProof {
        address: Address,
        slot: B256,
        storage_root: B256,
        source: Box<TrieWalkError>,
    },

    #[error("account leaf for {address} is not a valid account: {message}")]
    MalformedAccountLeaf { address: Address, message: String },

    #[error("storage leaf for {address} slot {slot} is not a valid word: {message}")]
    MalformedStorageLeaf {
        address: Address,
        slot: B256,
        message: String,
    },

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
/// The key is recomputed from the encoding rather than taken from the RPC: a
/// replay resolves preimages by hashing what it is given, so an entry filed
/// under an unverified hash would simply never be found.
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

/// Records the trie nodes of an `eth_getProof` response for `account` and
/// `slots`, and returns the value of each slot, in the order requested.
///
/// The returned values are read *out of the proof*, not taken from the fields
/// the node reported alongside it — those are checked against the proof and a
/// disagreement is an error. The check is a walk over the very nodes being
/// recorded, using only hash lookups, so it establishes exactly the property a
/// replay depends on: these nodes are enough to reach these values. A response
/// whose proof is truncated is rejected rather than being read as a proof that
/// the slot is empty.
///
/// Nothing is recorded unless all of it checks out.
pub fn record_trie_storage_proof(
    preimages: &mut Preimages,
    state_root: B256,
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

    // Check against a scratch copy, so a response that turns out to be bad
    // leaves the caller's preimages untouched.
    let mut nodes = HashMap::new();
    collect(&mut nodes, &proof.account_proof);
    for sp in &proof.storage_proof {
        collect(&mut nodes, &sp.proof);
    }

    let storage_root =
        match read_trie_value(&nodes, state_root, keccak256(account)).map_err(|source| {
            ProofError::IncompleteAccountProof {
                address: account,
                state_root,
                source: Box::new(source),
            }
        })? {
            Some(leaf) => {
                TrieAccount::decode(&mut leaf.as_slice())
                    .map_err(|err| ProofError::MalformedAccountLeaf {
                        address: account,
                        message: err.to_string(),
                    })?
                    .storage_root
            }
            // The account does not exist, so it has no storage; every slot of it
            // reads as zero, which the loop below confirms against the proofs.
            None => EMPTY_ROOT_HASH,
        };

    let mut values = Vec::with_capacity(proof.storage_proof.len());
    for sp in &proof.storage_proof {
        let slot = sp.key.as_b256();
        let leaf = read_trie_value(&nodes, storage_root, keccak256(slot)).map_err(|source| {
            ProofError::IncompleteStorageProof {
                address: account,
                slot,
                storage_root,
                source: Box::new(source),
            }
        })?;

        // A storage leaf holds the word RLP-encoded with leading zeros trimmed,
        // which is how `U256` encodes. An absent key is a zero word.
        let proven = match leaf {
            Some(bytes) => U256::decode(&mut bytes.as_slice()).map_err(|err| {
                ProofError::MalformedStorageLeaf {
                    address: account,
                    slot,
                    message: err.to_string(),
                }
            })?,
            None => U256::ZERO,
        };
        if proven != sp.value {
            return Err(ProofError::StorageValueMismatch {
                address: account,
                slot,
                reported: sp.value,
                proven,
            });
        }
        values.push(B256::from(proven.to_be_bytes::<32>()));
    }

    for (hash, node) in nodes {
        record_preimage(preimages, PreimageType::Keccak256, hash, node);
    }
    Ok(values)
}

/// Checks that a response carries exactly one storage proof per requested slot,
/// in request order — the alignment that makes the returned values meaningful.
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
    use alloy_trie::{Nibbles, proof::verify_proof};
    use mel0_chain_storage::{
        BRIDGE_DELAYED_INBOX_ACCS_LEN_SLOT, BRIDGE_SEQUENCER_INBOX_ACCS_LEN_SLOT,
        array_element_slot, slot, slot_to_u64,
        test_utils::{AccountFixture, StateFixture, assert_proven, keccak_bucket},
    };

    use super::*;

    const BRIDGE: Address = Address::repeat_byte(0xb0);
    const OTHER: Address = Address::repeat_byte(0xc0);
    const MISSING: Address = Address::repeat_byte(0xde);

    /// The accumulators the fixture bridge holds, so assertions can reference
    /// them by name instead of repeating magic values.
    const SEQUENCER_ACCS: [u64; 2] = [0xa1, 0xa2];
    const DELAYED_ACCS: [u64; 1] = [0xd1];

    /// A bridge-shaped account: both array lengths, and entries of each array.
    fn bridge_fixture() -> StateFixture {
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
        StateFixture::build([
            AccountFixture::with_storage(BRIDGE, storage),
            // A second account so the state trie branches rather than holding a
            // lone leaf.
            AccountFixture::with_storage(OTHER, [(B256::repeat_byte(0x01), U256::from(5))]),
        ])
    }

    fn header_at(number: u64, state_root: B256) -> Header {
        let inner = alloy_consensus::Header {
            number,
            state_root,
            ..Default::default()
        };
        Header {
            hash: inner.hash_slow(),
            inner,
            ..Default::default()
        }
    }

    /// The array's length and its first element live at slots one keccak apart,
    /// and so at trie paths *two* keccaks apart. Reading an element with only
    /// one hash applied would land on the length instead.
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
            record_trie_storage_proof(&mut preimages, fixture.state_root(), BRIDGE, &slots, &resp)
                .unwrap();

        assert_eq!(slot_to_u64(values[0]), SEQUENCER_ACCS.len() as u64);
        assert_eq!(slot_to_u64(values[1]), SEQUENCER_ACCS[0]);

        let nodes = keccak_bucket(&preimages);
        let storage_root = fixture.storage_root(BRIDGE);
        assert_proven(
            &nodes,
            storage_root,
            keccak256(length_slot),
            Some(alloy_rlp::encode(U256::from(SEQUENCER_ACCS.len()))),
        );
        assert_proven(
            &nodes,
            storage_root,
            keccak256(element_slot),
            Some(alloy_rlp::encode(U256::from(SEQUENCER_ACCS[0]))),
        );
    }

    #[test]
    fn recorded_nodes_are_keyed_by_their_own_hash() {
        let slots = [slot(BRIDGE_SEQUENCER_INBOX_ACCS_LEN_SLOT)];
        let fixture = bridge_fixture();
        let resp = fixture.eip1186_response(BRIDGE, &slots);
        let mut preimages = Preimages::new();
        record_trie_storage_proof(&mut preimages, fixture.state_root(), BRIDGE, &slots, &resp)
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
        record_trie_storage_proof(&mut once, fixture.state_root(), BRIDGE, &slots, &resp).unwrap();
        let mut twice = once.clone();
        record_trie_storage_proof(&mut twice, fixture.state_root(), BRIDGE, &slots, &resp).unwrap();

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
        record_trie_storage_proof(&mut preimages, fixture.state_root(), BRIDGE, &slots, &resp)
            .unwrap();

        assert_eq!(
            preimages[&PreimageType::Sha2_256],
            HashMap::from([(B256::repeat_byte(0xee), vec![1, 2, 3])])
        );
    }

    /// The contract recording exists to satisfy: from the pinned state root,
    /// content-addressed lookups alone reach the account, its storage root, and
    /// every accumulator value. Asserted with alloy-trie's own verifier, which
    /// is an implementation independent of the walk used while recording.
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
            record_trie_storage_proof(&mut preimages, fixture.state_root(), BRIDGE, &slots, &resp)
                .unwrap();
        let nodes = keccak_bucket(&preimages);

        // Reach the account leaf, then take the storage root from the leaf
        // itself rather than from the fixture.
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
        assert_eq!(slot_to_u64(values[2]), SEQUENCER_ACCS[0]);
        assert_eq!(slot_to_u64(values[3]), SEQUENCER_ACCS[1]);
    }

    #[test]
    fn absent_slots_and_accounts_record_their_exclusion_proofs() {
        let fixture = bridge_fixture();
        let unset = [slot(99)];
        let resp = fixture.eip1186_response(BRIDGE, &unset);

        let mut preimages = Preimages::new();
        let values =
            record_trie_storage_proof(&mut preimages, fixture.state_root(), BRIDGE, &unset, &resp)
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
        record_trie_storage_proof(&mut preimages, fixture.state_root(), MISSING, &[], &resp)
            .unwrap();
        assert_proven(
            &keccak_bucket(&preimages),
            fixture.state_root(),
            keccak256(MISSING),
            None,
        );
    }

    /// An account that does not exist has no storage, so its slots read as
    /// zero — and that is settled by the account proof, not by the balance and
    /// hashes the node reports next to it.
    #[test]
    fn slots_of_an_absent_account_are_zero_whatever_the_node_reports() {
        let fixture = bridge_fixture();
        let slots = [slot(BRIDGE_SEQUENCER_INBOX_ACCS_LEN_SLOT)];
        let mut resp = fixture.eip1186_response(MISSING, &slots);
        // Fields a node could get wrong, or lie about; none of them are read.
        resp.nonce = 42;
        resp.balance = U256::from(1_000);
        resp.storage_hash = B256::repeat_byte(0x77);
        resp.code_hash = B256::repeat_byte(0x88);

        let mut preimages = Preimages::new();
        let values =
            record_trie_storage_proof(&mut preimages, fixture.state_root(), MISSING, &slots, &resp)
                .unwrap();

        assert_eq!(values, vec![B256::ZERO]);
    }

    /// The storage root must come from the account leaf the proof commits to,
    /// not from the `storage_hash` field beside it. A node serving a stale or
    /// invented root there would otherwise have its storage proofs checked
    /// against the wrong trie.
    #[test]
    fn the_storage_root_comes_from_the_account_leaf_not_the_reported_field() {
        let fixture = bridge_fixture();
        let slots = [slot(BRIDGE_SEQUENCER_INBOX_ACCS_LEN_SLOT)];
        let mut resp = fixture.eip1186_response(BRIDGE, &slots);
        assert_eq!(resp.storage_hash, fixture.storage_root(BRIDGE));
        // The account exists, so the Some(leaf) arm decides the root; the
        // reported field is a lie that must not be consulted.
        resp.storage_hash = B256::repeat_byte(0x77);

        let mut preimages = Preimages::new();
        let values =
            record_trie_storage_proof(&mut preimages, fixture.state_root(), BRIDGE, &slots, &resp)
                .unwrap();

        assert_eq!(slot_to_u64(values[0]), SEQUENCER_ACCS.len() as u64);
    }

    /// A node claiming a slot is empty while supplying a proof that merely
    /// stops short must be refused. `verify_proof` accepts exactly this, so the
    /// test also pins that we no longer rely on it.
    #[test]
    fn a_truncated_proof_is_not_read_as_an_empty_slot() {
        let fixture = bridge_fixture();
        let slots = [slot(BRIDGE_SEQUENCER_INBOX_ACCS_LEN_SLOT)];
        let mut resp = fixture.eip1186_response(BRIDGE, &slots);

        let honest = resp.storage_proof[0].proof.clone();
        assert!(honest.len() > 1, "need a node below the root to drop");
        resp.storage_proof[0].value = U256::ZERO;
        resp.storage_proof[0].proof = honest[..honest.len() - 1].to_vec();

        // alloy-trie is satisfied: a walk that stops early looks like absence.
        verify_proof(
            fixture.storage_root(BRIDGE),
            Nibbles::unpack(keccak256(slots[0])),
            None,
            resp.storage_proof[0].proof.iter(),
        )
        .expect("verify_proof accepts the truncated proof, which is why we do not use it");

        let mut preimages = Preimages::new();
        let err =
            record_trie_storage_proof(&mut preimages, fixture.state_root(), BRIDGE, &slots, &resp)
                .unwrap_err();

        assert!(matches!(err, ProofError::IncompleteStorageProof { .. }));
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
        let err =
            record_trie_storage_proof(&mut preimages, fixture.state_root(), BRIDGE, &[], &resp)
                .unwrap_err();

        assert!(matches!(err, ProofError::IncompleteAccountProof { .. }));
        assert!(preimages.is_empty());
    }

    /// A node answering with a valid proof for a *different* account must not
    /// pass: the proof is genuine, so only the address binding catches it.
    #[test]
    fn a_proof_for_another_account_is_refused() {
        let fixture = bridge_fixture();
        let slots = [slot(BRIDGE_SEQUENCER_INBOX_ACCS_LEN_SLOT)];
        let impostor = fixture.eip1186_response(OTHER, &slots);

        let mut preimages = Preimages::new();
        let err = record_trie_storage_proof(
            &mut preimages,
            fixture.state_root(),
            BRIDGE,
            &slots,
            &impostor,
        )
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
            record_trie_storage_proof(&mut preimages, fixture.state_root(), BRIDGE, &slots, &resp)
                .unwrap_err();

        // The tampered node no longer hashes to the state root, so it is simply
        // not found: content addressing makes forgery indistinguishable from
        // omission.
        assert!(matches!(err, ProofError::IncompleteAccountProof { .. }));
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
            record_trie_storage_proof(&mut preimages, fixture.state_root(), BRIDGE, &slots, &resp)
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

        // Exactly one entry, and it is the header a replay asks for by the
        // hash the chain knows it by.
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
        let state_root = fixture.state_root();

        let mut preimages = Preimages::new();
        let err = record_trie_storage_proof(&mut preimages, state_root, BRIDGE, &slots[..1], &resp)
            .unwrap_err();
        assert!(matches!(
            err,
            ProofError::StorageProofCountMismatch {
                expected: 1,
                got: 2,
                ..
            }
        ));

        let swapped = [
            slot(BRIDGE_SEQUENCER_INBOX_ACCS_LEN_SLOT),
            slot(BRIDGE_DELAYED_INBOX_ACCS_LEN_SLOT),
        ];
        let err = record_trie_storage_proof(&mut preimages, state_root, BRIDGE, &swapped, &resp)
            .unwrap_err();
        assert!(matches!(
            err,
            ProofError::StorageProofKeyMismatch { index: 0, .. }
        ));
    }

    /// A one-leaf trie holding `value` at `hashed_key`; the leaf is its own
    /// root, so a malformed value is the only thing a walk can reach.
    fn leaf_trie(hashed_key: B256, value: Vec<u8>) -> (B256, Vec<u8>) {
        let node = alloy_rlp::encode(alloy_trie::nodes::LeafNode::new(
            Nibbles::unpack(hashed_key),
            value,
        ));
        (keccak256(&node), node)
    }

    /// Weakened to `.unwrap_or(EMPTY_ROOT_HASH)` this is a soundness hole, not
    /// merely an untested arm: an undecodable account leaf would mean "empty
    /// storage", and every slot would then read as zero.
    #[test]
    fn an_account_leaf_that_is_not_an_account_is_rejected() {
        // One leaf at the Bridge's path, holding something that is not a
        // `TrieAccount`, so no storage root can be taken from it.
        let (state_root, account_leaf) = leaf_trie(keccak256(BRIDGE), vec![0x01]);
        let resp = EIP1186AccountProofResponse {
            address: BRIDGE,
            account_proof: vec![account_leaf.into()],
            ..Default::default()
        };

        let mut preimages = Preimages::new();
        let err =
            record_trie_storage_proof(&mut preimages, state_root, BRIDGE, &[], &resp).unwrap_err();

        assert!(matches!(
            err,
            ProofError::MalformedAccountLeaf { address, .. } if address == BRIDGE
        ));
        assert!(preimages.is_empty());
    }

    /// The same for a storage word: weakened to `.unwrap_or(U256::ZERO)` a
    /// malformed leaf would read as an empty slot.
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
        let err =
            record_trie_storage_proof(&mut preimages, state_root, BRIDGE, &[length_slot], &resp)
                .unwrap_err();

        assert!(matches!(
            err,
            ProofError::MalformedStorageLeaf { address, slot, .. }
                if address == BRIDGE && slot == length_slot
        ));
        assert!(preimages.is_empty());
    }
}
