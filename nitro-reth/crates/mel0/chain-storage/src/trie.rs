// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
//! Resolving a Merkle-Patricia key against content-addressed nodes.
//!
//! Nodes are looked up only by hash, so an unrecorded or tampered node simply
//! isn't found — content addressing is the hash-chain check.
//!
//! Absence is distinguished from ignorance: a branch missing our child, or a
//! leaf/extension whose key diverges, *proves* the key absent; running out of
//! nodes proves nothing and is an error. `alloy_trie::proof::verify_proof`
//! treats a walk that stops early as an exclusion, so a truncated proof would
//! let a node report any slot as zero. Recording must not inherit that.
//!
//! Node bytes come from an untrusted RPC, and `alloy_trie`/`Nibbles` assert on
//! over-long paths, so paths are length-screened before decoding.

use alloy_primitives::B256;
use alloy_rlp::Decodable;
use alloy_trie::{
    EMPTY_ROOT_HASH, Nibbles,
    nodes::{ExtensionNode, LeafNode, TrieNode},
};
use arb_da_provider::PreimageType;

use crate::preimage::PreimageResolver;

/// How many nibbles a key has: 32 bytes, two nibbles each.
const PATH_NIBBLES: usize = 64;

/// The recorded nodes are not enough to settle a lookup, or are not nodes.
#[derive(Debug, thiserror::Error, PartialEq, Eq)]
pub enum TrieWalkError {
    #[error("trie node {hash} is missing, so the key cannot be resolved")]
    MissingNode { hash: B256 },

    #[error("trie node {hash} is not valid RLP: {message}")]
    UndecodableNode { hash: B256, message: String },

    /// A path longer than a key; rejected before the decoder would assert on it.
    #[error("trie node {hash} has a path longer than the {PATH_NIBBLES}-nibble key")]
    OversizedPath { hash: B256 },
}

/// Resolves `hashed_key` under `root` from nodes `resolver` serves by hash.
///
/// `Some(rlp value)` if present, `None` if the trie proves it absent, an error
/// if the nodes are too incomplete or malformed to tell.
pub fn resolve<R: PreimageResolver>(
    resolver: &R,
    root: B256,
    hashed_key: B256,
) -> Result<Option<Vec<u8>>, TrieWalkError> {
    if root == EMPTY_ROOT_HASH {
        return Ok(None);
    }

    let key = Nibbles::unpack(hashed_key);
    let mut walked = Nibbles::new();
    // Children are referenced by hash or inlined in their parent; `source_hash`
    // names the recorded node the bytes came from, for errors.
    let mut next = Child::Hash(root);

    loop {
        let (node, source_hash) = match next {
            Child::Hash(hash) => {
                // Either way the walk cannot fetch this node.
                let raw = resolver
                    .resolve_typed_preimage(PreimageType::Keccak256, hash)
                    .map_err(|_| TrieWalkError::MissingNode { hash })?;
                (decode_node(&raw, hash)?, hash)
            }
            Child::Inline { bytes, source_hash } => {
                (decode_node(&bytes, source_hash)?, source_hash)
            }
        };

        match node {
            // Only the root of an empty trie may be empty, and `root` ruled that out.
            TrieNode::EmptyRoot => {
                return Err(TrieWalkError::UndecodableNode {
                    hash: source_hash,
                    message: "empty-root node reached mid-walk".into(),
                });
            }

            TrieNode::Leaf(leaf) => {
                extend(&mut walked, &leaf.key, source_hash)?;
                // A different leaf here proves absence: it occupies the only
                // place ours could be.
                return Ok((walked == key).then_some(leaf.value));
            }

            TrieNode::Extension(extension) => {
                extend(&mut walked, &extension.key, source_hash)?;
                if !key.starts_with(&walked) {
                    return Ok(None); // diverges: absent
                }
                next = child_of(extension.child, source_hash);
            }

            TrieNode::Branch(branch) => {
                let Some(nibble) = key.get(walked.len()) else {
                    // Path exhausted at a branch: not a value, not a proof of absence.
                    return Err(TrieWalkError::OversizedPath { hash: source_hash });
                };
                if !branch.state_mask.is_bit_set(nibble) {
                    return Ok(None); // no child that way: absent
                }
                // `stack` holds only the children that exist, in nibble order.
                let index = (branch.state_mask.get() & ((1u16 << nibble) - 1)).count_ones();
                let Some(child) = branch.stack.get(index as usize) else {
                    return Err(TrieWalkError::UndecodableNode {
                        hash: source_hash,
                        message: "branch mask names more children than it carries".into(),
                    });
                };
                walked.push(nibble);
                next = child_of(child.clone(), source_hash);
            }
        }
    }
}

enum Child {
    Hash(B256),
    Inline { bytes: Vec<u8>, source_hash: B256 },
}

fn child_of(node: alloy_trie::nodes::RlpNode, source_hash: B256) -> Child {
    match node.as_hash() {
        Some(hash) => Child::Hash(hash),
        None => Child::Inline {
            bytes: node.to_vec(),
            source_hash,
        },
    }
}

/// Extends the walked path, refusing an overrun (`Nibbles::extend` asserts).
fn extend(walked: &mut Nibbles, key: &Nibbles, source_hash: B256) -> Result<(), TrieWalkError> {
    if walked.len() + key.len() > PATH_NIBBLES {
        return Err(TrieWalkError::OversizedPath { hash: source_hash });
    }
    walked.extend(key);
    Ok(())
}

fn decode_node(raw: &[u8], hash: B256) -> Result<TrieNode, TrieWalkError> {
    if has_oversized_path(raw) {
        return Err(TrieWalkError::OversizedPath { hash });
    }
    TrieNode::decode(&mut &raw[..]).map_err(|err| TrieWalkError::UndecodableNode {
        hash,
        message: err.to_string(),
    })
}

/// Whether a node's packed path is too long for the decoder to unpack safely.
///
/// `TrieNode::decode` unpacks leaf/extension keys via `Nibbles::unpack` and
/// `join`, which assert on over-long input. Anything unparseable here is
/// `false`, leaving the decoder to reject it properly.
fn has_oversized_path(raw: &[u8]) -> bool {
    // A node is an RLP list; anything else is the decoder's problem.
    let mut buf = raw;
    let Ok(header) = alloy_rlp::Header::decode(&mut buf) else {
        return false;
    };
    if !header.list {
        return false;
    }

    // Only a two-item (leaf/extension) node's first item — the packed path — is
    // dangerous; a branch's first item is a child reference.
    let Ok(item) = alloy_rlp::Header::decode(&mut buf) else {
        return false;
    };
    if item.list || item.payload_length == 0 || item.payload_length > buf.len() {
        return false;
    }
    let packed = &buf[..item.payload_length];

    // Compact encoding: a flag byte (odd flags carry the first nibble), then two
    // nibbles per byte.
    let packed_nibble_bytes = packed.len() - 1;
    let odd = matches!(
        packed[0] & 0xf0,
        ExtensionNode::ODD_FLAG | LeafNode::ODD_FLAG
    );
    let path_nibbles = packed_nibble_bytes * 2 + usize::from(odd);

    // `Nibbles::unpack` asserts at 32 packed bytes; `join` at 64 nibbles.
    packed_nibble_bytes > B256::len_bytes() || path_nibbles > PATH_NIBBLES
}

#[cfg(test)]
mod tests {
    use std::collections::HashMap;

    use alloy_primitives::{Bytes, hex, keccak256};
    use alloy_trie::{HashBuilder, proof::ProofRetainer};

    use super::*;

    /// A trie over hashed keys: its root, plus every node keyed by hash.
    fn trie_of(leaves: &[(B256, Vec<u8>)]) -> (B256, HashMap<B256, Vec<u8>>) {
        let mut sorted = leaves.to_vec();
        sorted.sort();
        let retainer = ProofRetainer::from_iter(sorted.iter().map(|(k, _)| Nibbles::unpack(k)));
        let mut builder = HashBuilder::default().with_proof_retainer(retainer);
        for (key, value) in &sorted {
            builder.add_leaf(Nibbles::unpack(key), value);
        }
        let root = builder.root();
        let nodes = builder
            .take_proof_nodes()
            .nodes_sorted()
            .into_iter()
            .map(|(_, node): (Nibbles, Bytes)| (keccak256(&node), node.to_vec()))
            .collect();
        (root, nodes)
    }

    /// Keys share a long prefix (an extension node) and values are tiny
    /// (inlined leaves).
    struct DeepTrie {
        root: B256,
        nodes: HashMap<B256, Vec<u8>>,
        /// The key-value pairs the trie holds, for tests to reference.
        leaves: [(B256, Vec<u8>); 2],
    }

    fn deep_trie() -> DeepTrie {
        let mut a = [0xab; 32];
        let mut b = [0xab; 32];
        a[31] = 0x01;
        b[31] = 0x02;
        let leaves = [(B256::from(a), vec![0x11]), (B256::from(b), vec![0x22])];
        let (root, nodes) = trie_of(&leaves);
        DeepTrie {
            root,
            nodes,
            leaves,
        }
    }

    #[test]
    fn an_empty_root_resolves_to_absent_without_any_nodes() {
        assert_eq!(
            resolve(
                &HashMap::<B256, Vec<u8>>::new(),
                EMPTY_ROOT_HASH,
                B256::repeat_byte(1)
            ),
            Ok(None)
        );
    }

    #[test]
    fn a_missing_root_is_an_error_not_an_absence() {
        let root = B256::repeat_byte(0xaa);
        assert_eq!(
            resolve(&HashMap::<B256, Vec<u8>>::new(), root, B256::repeat_byte(1)),
            Err(TrieWalkError::MissingNode { hash: root })
        );
    }

    /// A branch with no child on our path proves absence.
    #[test]
    fn a_branch_without_our_child_proves_absence() {
        let (root, nodes) = trie_of(&[
            (B256::repeat_byte(0x11), vec![1]),
            (B256::repeat_byte(0x22), vec![2]),
        ]);
        assert_eq!(resolve(&nodes, root, B256::repeat_byte(0x99)), Ok(None));
    }

    /// Distinct from the branch case: this decides whether a neighbour's value
    /// can be returned as ours.
    #[test]
    fn a_leaf_with_a_different_key_proves_absence_rather_than_yielding_its_value() {
        // One leaf only, so the root *is* that leaf and any key reaches it.
        let present = B256::repeat_byte(0x11);
        let (root, nodes) = trie_of(&[(present, vec![0xaa])]);
        assert_eq!(resolve(&nodes, root, present), Ok(Some(vec![0xaa])));

        let absent = B256::repeat_byte(0x22);
        assert_eq!(
            resolve(&nodes, root, absent),
            Ok(None),
            "a different leaf must not be read as this key's value"
        );
    }

    /// Same, one level down: the branch is descended on a shared nibble.
    #[test]
    fn a_leaf_reached_through_a_branch_still_proves_absence() {
        let mut near = [0x11; 32];
        near[31] = 0x99;
        let near = B256::from(near);
        let (root, nodes) = trie_of(&[
            (B256::repeat_byte(0x11), vec![0xaa]),
            (B256::repeat_byte(0x22), vec![0xbb]),
        ]);

        // `near` shares its leading nibbles with the 0x11 leaf.
        assert_eq!(resolve(&nodes, root, near), Ok(None));
    }

    /// Only built when keys share a long prefix.
    #[test]
    fn keys_sharing_a_long_prefix_resolve_through_an_extension_node() {
        let trie = deep_trie();

        let kinds: Vec<_> = trie
            .nodes
            .values()
            .filter_map(|raw| TrieNode::decode(&mut &raw[..]).ok())
            .collect();
        assert!(
            kinds.iter().any(|n| matches!(n, TrieNode::Extension(_))),
            "fixture should contain an extension node, found {kinds:?}"
        );

        for (key, value) in &trie.leaves {
            assert_eq!(
                resolve(&trie.nodes, trie.root, *key),
                Ok(Some(value.clone()))
            );
        }
    }

    /// A key that leaves the extension's path proves absence.
    #[test]
    fn a_diverging_extension_proves_absence() {
        let trie = deep_trie();
        let mut elsewhere = [0xab; 32];
        elsewhere[0] = 0xcd; // leaves the shared prefix immediately
        assert_eq!(
            resolve(&trie.nodes, trie.root, B256::from(elsewhere)),
            Ok(None)
        );
    }

    /// Inlined children live in their parent's bytes and are never entries of
    /// their own.
    #[test]
    fn inlined_children_are_decoded_from_their_parent() {
        let trie = deep_trie();

        // Dropping every leaf entry cannot matter if they are inlined.
        let mut without_leaves = trie.nodes.clone();
        without_leaves
            .retain(|_, raw| !matches!(TrieNode::decode(&mut &raw[..]), Ok(TrieNode::Leaf(_))));
        assert!(
            without_leaves.len() < trie.nodes.len(),
            "fixture should have leaf entries to drop"
        );

        for (key, value) in &trie.leaves {
            assert_eq!(
                resolve(&without_leaves, trie.root, *key),
                Ok(Some(value.clone()))
            );
        }
    }

    #[test]
    fn dropping_a_node_is_an_error_rather_than_a_false_absence() {
        let mut leaves: Vec<(B256, Vec<u8>)> = (0u8..16)
            .map(|i| (keccak256(B256::repeat_byte(i)), vec![i + 1]))
            .collect();
        leaves.sort();
        let (root, nodes) = trie_of(&leaves);

        let (target, expected) = &leaves[0];
        assert_eq!(resolve(&nodes, root, *target), Ok(Some(expected.clone())));

        let leaf_hash = *nodes
            .iter()
            .find(|(hash, raw)| {
                **hash != root
                    && matches!(
                        TrieNode::decode(&mut &raw[..]),
                        Ok(TrieNode::Leaf(ref leaf)) if Nibbles::unpack(target).ends_with(&leaf.key)
                    )
            })
            .map(|(hash, _)| hash)
            .expect("the leaf is a node of its own");

        let mut pruned = nodes.clone();
        pruned.remove(&leaf_hash);
        assert_eq!(
            resolve(&pruned, root, *target),
            Err(TrieWalkError::MissingNode { hash: leaf_hash })
        );
    }

    /// A two-item `[packed_path, value]` list — the shape of a leaf or extension.
    fn two_item_node(packed_path: &[u8], value: &[u8]) -> Vec<u8> {
        let mut out = Vec::new();
        alloy_rlp::encode_list::<&[u8], [u8]>(&[packed_path, value], &mut out);
        out
    }

    /// Compact path: a flag byte (odd flags carry the first nibble), then packed
    /// nibbles.
    fn packed_path(flag_byte: u8, packed_nibbles: &[u8]) -> Vec<u8> {
        let mut out = vec![flag_byte];
        out.extend_from_slice(packed_nibbles);
        out
    }

    /// The decoder would assert on this path if it were not screened first.
    #[test]
    fn a_node_whose_path_overruns_the_key_is_an_error_not_a_panic() {
        // 32 packed bytes under an odd flag: 65 nibbles.
        let node = two_item_node(
            &packed_path(ExtensionNode::ODD_FLAG | 0x0f, &[0xaa; 32]),
            &[0x64],
        );
        let hash = keccak256(&node);

        let nodes = HashMap::from([(hash, node)]);
        assert_eq!(
            resolve(&nodes, hash, B256::repeat_byte(0xaa)),
            Err(TrieWalkError::OversizedPath { hash })
        );
    }

    #[test]
    fn an_even_flagged_over_long_path_is_also_refused() {
        // 33 packed bytes: more than `Nibbles::unpack` accepts at all.
        let node = two_item_node(&packed_path(LeafNode::EVEN_FLAG, &[0xbb; 33]), &[0x64]);
        let hash = keccak256(&node);

        let nodes = HashMap::from([(hash, node)]);
        assert_eq!(
            resolve(&nodes, hash, B256::repeat_byte(0xbb)),
            Err(TrieWalkError::OversizedPath { hash })
        );
    }

    #[test]
    fn bytes_that_are_not_a_node_are_an_error() {
        let raw = hex!("c0").to_vec(); // an empty list
        let hash = keccak256(&raw);
        let nodes = HashMap::from([(hash, raw)]);

        assert!(matches!(
            resolve(&nodes, hash, B256::repeat_byte(1)),
            Err(TrieWalkError::UndecodableNode { .. })
        ));
    }

    #[test]
    fn a_legitimate_full_length_path_still_resolves() {
        // A root leaf carries the full 64-nibble key: the longest legitimate path.
        let key = keccak256(B256::repeat_byte(7));
        let (root, nodes) = trie_of(&[(key, vec![0x42])]);
        assert_eq!(resolve(&nodes, root, key), Ok(Some(vec![0x42])));
    }
}
