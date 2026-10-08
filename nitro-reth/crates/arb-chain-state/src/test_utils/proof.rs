// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
//! Checking that a recorded preimage set proves what it should, by walking it
//! the way the replay will: by hash alone.

use std::collections::HashMap;

use alloy_primitives::{B256, Bytes, U256, keccak256};
use alloy_rlp::Decodable;
use alloy_trie::{EMPTY_ROOT_HASH, Nibbles, nodes::TrieNode, proof::verify_proof};

/// Asserts `nodes` proves `slot` under `storage_root` holds `value`
/// (`None`: absent), in the `RLP(U256)` a storage leaf carries.
pub fn assert_slot_proven(
    nodes: &HashMap<B256, Vec<u8>>,
    storage_root: B256,
    slot_key: B256,
    value: Option<U256>,
) {
    assert_proven(
        nodes,
        storage_root,
        keccak256(slot_key),
        value.map(alloy_rlp::encode),
    );
}

/// Walks towards `hashed_key` by hash alone, returning the nodes visited
/// root-first, or `Err(hash)` for the first one missing. Stopping early is
/// fine: an exclusion proof ends where absence is proven.
pub fn walk_recorded(
    nodes: &HashMap<B256, Vec<u8>>,
    root: B256,
    hashed_key: B256,
) -> Result<Vec<Bytes>, B256> {
    if root == EMPTY_ROOT_HASH {
        return Ok(Vec::new());
    }

    let path = Nibbles::unpack(hashed_key);
    let mut walked = Nibbles::new();
    let mut visited = Vec::new();
    let mut next = Some(root);

    while let Some(hash) = next.take() {
        let raw = nodes.get(&hash).ok_or(hash)?;
        assert_eq!(
            keccak256(raw),
            hash,
            "preimage is filed under a hash that is not its own"
        );
        visited.push(Bytes::copy_from_slice(raw));

        match TrieNode::decode(&mut raw.as_slice()).expect("recorded node should decode") {
            TrieNode::Branch(branch) => {
                let Some(nibble) = path.get(walked.len()) else {
                    break;
                };
                if !branch.state_mask.is_bit_set(nibble) {
                    break; // no child that way: the key is absent
                }
                // `stack` holds only the children that exist, in nibble order.
                let index = (branch.state_mask.get() & ((1u16 << nibble) - 1)).count_ones();
                walked.push(nibble);
                next = branch.stack[index as usize].as_hash();
            }
            TrieNode::Extension(extension) => {
                walked.extend(&extension.key);
                if !path.starts_with(&walked) {
                    break; // the extension diverges: the key is absent
                }
                next = extension.child.as_hash();
            }
            // `verify_proof` judges what the leaf holds.
            TrieNode::Leaf(_) | TrieNode::EmptyRoot => break,
        }
        // An inlined child lives in the node just visited; nothing to fetch.
    }

    Ok(visited)
}

/// Asserts `nodes` proves `hashed_key` holds `expected` (`None`: absent),
/// reachable by hash alone.
pub fn assert_proven(
    nodes: &HashMap<B256, Vec<u8>>,
    root: B256,
    hashed_key: B256,
    expected: Option<Vec<u8>>,
) {
    let proof = walk_recorded(nodes, root, hashed_key)
        .unwrap_or_else(|missing| panic!("recorded preimages are missing node {missing}"));
    verify_proof(root, Nibbles::unpack(hashed_key), expected, proof.iter())
        .expect("recorded preimages do not prove the expected value");
}

#[cfg(test)]
mod tests {
    use alloy_primitives::Address;
    use alloy_rpc_types_eth::EIP1186AccountProofResponse;
    use arb_da_provider::Preimages;

    use super::*;
    use crate::test_utils::{
        AccountFixture, StateFixture, keccak_bucket, record_proof_node_preimages,
    };

    fn addr(byte: u8) -> Address {
        Address::repeat_byte(byte)
    }

    fn slot(byte: u8) -> B256 {
        B256::repeat_byte(byte)
    }

    fn fixture() -> StateFixture {
        StateFixture::build([
            AccountFixture::with_storage(
                addr(0xbb),
                [
                    (slot(0x11), U256::from(7)),
                    (slot(0x22), U256::from(1 << 20)),
                ],
            ),
            AccountFixture::with_storage(addr(0xcc), [(slot(0x33), U256::from(9))]),
        ])
    }

    fn record_all(resp: &EIP1186AccountProofResponse) -> HashMap<B256, Vec<u8>> {
        let mut preimages = Preimages::new();
        record_proof_node_preimages(&mut preimages, resp);
        keccak_bucket(&preimages)
    }

    #[test]
    fn generated_proofs_verify_for_every_leaf() {
        let fixture = fixture();
        for account in [addr(0xbb), addr(0xcc)] {
            let expected = alloy_rlp::encode(fixture.trie_account(account).unwrap());
            verify_proof(
                fixture.state_root(),
                Nibbles::unpack(keccak256(account)),
                Some(expected),
                fixture.state.proof_for(keccak256(account)).iter(),
            )
            .expect("account leaf verifies");
        }
    }

    #[test]
    fn walk_reaches_a_present_value() {
        let fixture = fixture();
        let resp = fixture.eip1186_response(addr(0xbb), &[slot(0x11)]);
        let nodes = record_all(&resp);

        assert_proven(
            &nodes,
            fixture.storage_root(addr(0xbb)),
            keccak256(slot(0x11)),
            Some(alloy_rlp::encode(U256::from(7))),
        );
    }

    #[test]
    fn walk_proves_an_absent_slot_and_an_absent_account() {
        let fixture = fixture();
        let absent_slot = fixture.eip1186_response(addr(0xbb), &[slot(0x44)]);
        assert_proven(
            &record_all(&absent_slot),
            fixture.storage_root(addr(0xbb)),
            keccak256(slot(0x44)),
            None,
        );

        let absent_account = fixture.eip1186_response(addr(0xde), &[]);
        assert_proven(
            &record_all(&absent_account),
            fixture.state_root(),
            keccak256(addr(0xde)),
            None,
        );
    }

    #[test]
    fn walk_needs_no_nodes_for_an_empty_storage_trie() {
        let fixture = StateFixture::build([AccountFixture::with_storage(addr(0xbb), [])]);
        assert_eq!(fixture.storage_root(addr(0xbb)), EMPTY_ROOT_HASH);

        assert_proven(
            &HashMap::new(),
            fixture.storage_root(addr(0xbb)),
            keccak256(slot(0x11)),
            None,
        );
    }

    /// Without this, every test built on `assert_proven` could pass vacuously.
    #[test]
    fn walk_reports_a_missing_node() {
        let fixture = fixture();
        let resp = fixture.eip1186_response(addr(0xbb), &[slot(0x11)]);
        let mut nodes = record_all(&resp);

        let root = fixture.storage_root(addr(0xbb));
        assert!(nodes.remove(&root).is_some(), "the root node was recorded");

        assert_eq!(
            walk_recorded(&nodes, root, keccak256(slot(0x11))),
            Err(root)
        );
    }
}
