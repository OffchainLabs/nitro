// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
//! Resolving a Merkle-Patricia key against content-addressed nodes.
//!
//! Nodes are looked up only by hash, so content addressing is the hash-chain
//! check: an unrecorded or tampered node simply isn't found.
//!
//! Absence is distinguished from ignorance. A branch missing our child, or a
//! diverging leaf/extension key, *proves* the key absent; running out of nodes
//! proves nothing and is an error. `alloy_trie::proof::verify_proof` conflates
//! the two, so a truncated proof would let a node report any slot as zero.
//!
//! Node bytes come from an untrusted RPC, and `alloy_trie`/`Nibbles` assert on
//! over-long paths, so paths are length-screened before decoding.

use alloy_primitives::{B256, Bytes};
use alloy_rlp::{Decodable, EMPTY_STRING_CODE};
use alloy_trie::{
    EMPTY_ROOT_HASH, Nibbles,
    nodes::{ExtensionNode, LeafNode, TrieNode},
    proof::ProofNodes,
};
use arb_da_provider::PreimageType;

use crate::resolver::{PreimageError, PreimageResolver};

/// How many nibbles a key has: 32 bytes, two nibbles each.
const PATH_NIBBLES: usize = 64;

/// The recorded nodes are not enough to settle a lookup, or are not nodes.
#[derive(Debug, thiserror::Error, PartialEq, Eq)]
pub enum TrieWalkError {
    #[error("trie node {hash} is missing, so the key cannot be resolved")]
    MissingNode { hash: B256 },

    /// The resolver refused for a reason other than not holding the node.
    #[error("cannot fetch trie node {hash}: {source}")]
    Unresolved { hash: B256, source: PreimageError },

    #[error("trie node {hash} is not valid RLP: {message}")]
    UndecodableNode { hash: B256, message: String },

    /// A path longer than a key; rejected before the decoder would assert on it.
    #[error("trie node {hash} has a path longer than the {PATH_NIBBLES}-nibble key")]
    OversizedPath { hash: B256 },

    /// Valid RLP, but not a node this trie can hold.
    #[error("trie node {hash} is not a valid trie node: {message}")]
    MalformedNode { hash: B256, message: &'static str },

    /// Ethereum tries hold no value at a branch, so this is neither an
    /// inclusion nor a proof of absence.
    #[error("trie node {hash} is a branch reached with the whole key walked")]
    PathExhaustedAtBranch { hash: B256 },

    /// A node whose key steps past the requested path without landing on it.
    #[error("trie node {hash} steps past the requested path, reaching {path:?}")]
    PathOvershot { hash: B256, path: Nibbles },
}

/// Reads `hashed_key` under `trie_root` from nodes `resolver` serves by hash.
///
/// `Some(rlp value)` if present, `None` if the trie proves it absent, an error
/// if the nodes are too incomplete or malformed to tell.
///
/// Crate-private: the key must already be hashed, and a raw slot walks the
/// wrong path and reads as a proven zero. [`crate::storage_root_of`] and
/// [`crate::storage_word`] hash it for you.
pub(crate) fn read_trie_value<R: PreimageResolver>(
    resolver: &R,
    trie_root: B256,
    hashed_key: B256,
) -> Result<Option<Vec<u8>>, TrieWalkError> {
    if trie_root == EMPTY_ROOT_HASH {
        return Ok(None);
    }

    let key = Nibbles::unpack(hashed_key);
    let mut walked = Nibbles::new();
    let mut next = TrieNodeRef::Hash(trie_root);

    loop {
        // An inlined node lives in its parent's bytes, so there is nothing to
        // look up; `source_hash` names the recorded node it came from.
        let (node, source_hash) = match next {
            TrieNodeRef::Hash(hash) => {
                // An unrecorded node is the ordinary case and stays
                // MissingNode; anything else keeps its cause.
                let node_rlp = resolver
                    .resolve_typed_preimage(PreimageType::Keccak256, hash)
                    .map_err(|source| match source {
                        PreimageError::NotFound { .. } => TrieWalkError::MissingNode { hash },
                        source => TrieWalkError::Unresolved { hash, source },
                    })?;
                (decode_node(&node_rlp, hash)?, hash)
            }
            TrieNodeRef::Inline {
                node_rlp,
                source_hash,
            } => (decode_node(&node_rlp, source_hash)?, source_hash),
        };

        match node {
            // Only a root may be empty, and `trie_root` ruled that out.
            TrieNode::EmptyRoot => {
                return Err(TrieWalkError::MalformedNode {
                    hash: source_hash,
                    message: "empty-root node reached mid-walk",
                });
            }

            TrieNode::Leaf(leaf) => {
                extend(&mut walked, &leaf.key, source_hash)?;
                // A different leaf here occupies the only place ours could be.
                return Ok((walked == key).then_some(leaf.value));
            }

            TrieNode::Extension(extension) => {
                extend(&mut walked, &extension.key, source_hash)?;
                if !key.starts_with(&walked) {
                    return Ok(None); // diverges: absent
                }
                next = to_trie_node_ref(extension.child, source_hash);
            }

            TrieNode::Branch(branch) => {
                let Some(nibble) = key.get(walked.len()) else {
                    return Err(TrieWalkError::PathExhaustedAtBranch { hash: source_hash });
                };
                if !branch.state_mask.is_bit_set(nibble) {
                    return Ok(None); // no child that way: absent
                }
                // `stack` holds only the children that exist, in nibble order.
                let index = (branch.state_mask.get() & ((1u16 << nibble) - 1)).count_ones();
                let Some(child) = branch.stack.get(index as usize) else {
                    return Err(TrieWalkError::MalformedNode {
                        hash: source_hash,
                        message: "branch mask names more children than it carries",
                    });
                };
                walked.push(nibble);
                next = to_trie_node_ref(child.clone(), source_hash);
            }
        }
    }
}

/// Reads the nodes from `root` towards `path`
pub fn read_proof_nodes<R: PreimageResolver>(
    resolver: &R,
    root: B256,
    path: &Nibbles,
) -> Result<ProofNodes, TrieWalkError> {
    if root == EMPTY_ROOT_HASH {
        return Ok(ProofNodes::from_iter([(
            Nibbles::new(),
            Bytes::from([EMPTY_STRING_CODE]),
        )]));
    }

    let mut nodes = Vec::new();
    let mut walked = Nibbles::new();
    let mut next = TrieNodeRef::Hash(root);

    loop {
        let (node, source_hash) = match next {
            TrieNodeRef::Hash(hash) => {
                let node_rlp = resolver
                    .resolve_typed_preimage(PreimageType::Keccak256, hash)
                    .map_err(|source| match source {
                        PreimageError::NotFound { .. } => TrieWalkError::MissingNode { hash },
                        source => TrieWalkError::Unresolved { hash, source },
                    })?;
                let decoded = decode_node(&node_rlp, hash)?;
                nodes.push((walked, Bytes::from(node_rlp)));
                (decoded, hash)
            }
            TrieNodeRef::Inline {
                node_rlp,
                source_hash,
            } => (decode_node(&node_rlp, source_hash)?, source_hash),
        };

        if walked.len() >= path.len() && !matches!(node, TrieNode::Extension(_)) {
            return Ok(nodes.into_iter().collect());
        }

        match node {
            TrieNode::EmptyRoot => {
                return Err(TrieWalkError::MalformedNode {
                    hash: source_hash,
                    message: "empty-root node reached mid-walk",
                });
            }

            TrieNode::Leaf(_) => return Ok(nodes.into_iter().collect()),

            TrieNode::Extension(extension) => {
                let at_path = walked == *path;
                extend(&mut walked, &extension.key, source_hash)?;
                if !at_path && !path.starts_with(&walked) {
                    return if walked.starts_with(path) {
                        Err(TrieWalkError::PathOvershot {
                            hash: source_hash,
                            path: walked,
                        })
                    } else {
                        Ok(nodes.into_iter().collect())
                    };
                }
                next = to_trie_node_ref(extension.child, source_hash);
            }

            TrieNode::Branch(branch) => {
                let nibble = path
                    .get(walked.len())
                    .expect("a branch is only descended while short of the path");
                if !branch.state_mask.is_bit_set(nibble) {
                    return Ok(nodes.into_iter().collect()); // no child: absent
                }
                let index = (branch.state_mask.get() & ((1u16 << nibble) - 1)).count_ones();
                let Some(child) = branch.stack.get(index as usize) else {
                    return Err(TrieWalkError::MalformedNode {
                        hash: source_hash,
                        message: "branch mask names more children than it carries",
                    });
                };
                walked.push(nibble);
                next = to_trie_node_ref(child.clone(), source_hash);
            }
        }
    }
}

enum TrieNodeRef {
    Hash(B256),
    Inline {
        node_rlp: Vec<u8>,
        source_hash: B256,
    },
}

fn to_trie_node_ref(node: alloy_trie::nodes::RlpNode, source_hash: B256) -> TrieNodeRef {
    match node.as_hash() {
        Some(hash) => TrieNodeRef::Hash(hash),
        None => TrieNodeRef::Inline {
            node_rlp: node.to_vec(),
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

/// Whether a node's packed path would make the decoder assert.
///
/// `TrieNode::decode` unpacks keys via `Nibbles::unpack`/`join`, which panic on
/// over-long input. Anything unparseable is `false`, left to the decoder.
fn has_oversized_path(raw: &[u8]) -> bool {
    let Some(packed) = extract_packed_path(raw) else {
        return false;
    };

    // Compact encoding: a flag byte (odd flags carry the first nibble), then
    // two nibbles per byte.
    let packed_nibble_bytes = packed.len() - 1;
    let odd = matches!(
        packed[0] & 0xf0,
        ExtensionNode::ODD_FLAG | LeafNode::ODD_FLAG
    );
    let path_nibbles = packed_nibble_bytes * 2 + usize::from(odd);

    // `Nibbles::unpack` asserts past 32 packed bytes; `join` past 64 nibbles.
    packed_nibble_bytes > B256::len_bytes() || path_nibbles > PATH_NIBBLES
}

/// The first item of a node's RLP, which for a leaf or extension is its packed
/// path. `None` for any shape that cannot be one, leaving the bytes to the
/// decoder to reject with an accurate error.
fn extract_packed_path(raw: &[u8]) -> Option<&[u8]> {
    // A node is always a list.
    let mut buf = raw;
    let header = alloy_rlp::Header::decode(&mut buf).ok()?;
    if !header.list {
        return None;
    }

    // A branch's nibble-0 child sits where a path would: a list when inlined,
    // the empty string when absent, and otherwise a hash, which is short
    // enough never to measure as over-long.
    let item = alloy_rlp::Header::decode(&mut buf).ok()?;
    if item.list || item.payload_length == 0 {
        return None;
    }

    buf.get(..item.payload_length)
}

#[cfg(test)]
mod tests {
    use std::collections::HashMap;

    use alloy_primitives::{Bytes, hex, keccak256};
    use alloy_trie::{
        HashBuilder,
        proof::{ProofRetainer, verify_proof},
    };
    use arb_da_provider::Preimages;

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

    /// A long shared prefix (extension node) and tiny values (inlined leaves).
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
            read_trie_value(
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
            read_trie_value(&HashMap::<B256, Vec<u8>>::new(), root, B256::repeat_byte(1)),
            Err(TrieWalkError::MissingNode { hash: root })
        );
    }

    #[test]
    fn a_branch_without_our_child_proves_absence() {
        let (root, nodes) = trie_of(&[
            (B256::repeat_byte(0x11), vec![1]),
            (B256::repeat_byte(0x22), vec![2]),
        ]);
        assert_eq!(
            read_trie_value(&nodes, root, B256::repeat_byte(0x99)),
            Ok(None)
        );
    }

    /// Decides whether a neighbour's value can be returned as ours.
    #[test]
    fn a_leaf_with_a_different_key_proves_absence_rather_than_yielding_its_value() {
        // One leaf only, so the root *is* that leaf and any key reaches it.
        let present = B256::repeat_byte(0x11);
        let (root, nodes) = trie_of(&[(present, vec![0xaa])]);
        assert_eq!(read_trie_value(&nodes, root, present), Ok(Some(vec![0xaa])));

        let absent = B256::repeat_byte(0x22);
        assert_eq!(
            read_trie_value(&nodes, root, absent),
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
        assert_eq!(read_trie_value(&nodes, root, near), Ok(None));
    }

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
                read_trie_value(&trie.nodes, trie.root, *key),
                Ok(Some(value.clone()))
            );
        }
    }

    #[test]
    fn a_diverging_extension_proves_absence() {
        let trie = deep_trie();
        let mut elsewhere = [0xab; 32];
        elsewhere[0] = 0xcd; // leaves the shared prefix immediately
        assert_eq!(
            read_trie_value(&trie.nodes, trie.root, B256::from(elsewhere)),
            Ok(None)
        );
    }

    /// Inlined children live in their parent's bytes, never as entries.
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
                read_trie_value(&without_leaves, trie.root, *key),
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
        assert_eq!(
            read_trie_value(&nodes, root, *target),
            Ok(Some(expected.clone()))
        );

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
            read_trie_value(&pruned, root, *target),
            Err(TrieWalkError::MissingNode { hash: leaf_hash })
        );
    }

    /// Wraps already-encoded `items` in an RLP list header.
    fn rlp_list(items: &[&[u8]]) -> Vec<u8> {
        let payload = items.concat();
        let mut out = Vec::new();
        alloy_rlp::Header {
            list: true,
            payload_length: payload.len(),
        }
        .encode(&mut out);
        out.extend_from_slice(&payload);
        out
    }

    /// Encodes `bytes` as an RLP string.
    fn rlp_string(bytes: &[u8]) -> Vec<u8> {
        alloy_rlp::encode(bytes)
    }

    /// A two-item `[packed_path, value]` list — the shape of a leaf or extension.
    fn two_item_node(packed_path: &[u8], value: &[u8]) -> Vec<u8> {
        rlp_list(&[&rlp_string(packed_path), &rlp_string(value)])
    }

    /// Compact path: a flag byte (odd flags carry the first nibble), then packed
    /// nibbles.
    fn packed_path(flag_byte: u8, packed_nibbles: &[u8]) -> Vec<u8> {
        let mut out = vec![flag_byte];
        out.extend_from_slice(packed_nibbles);
        out
    }

    /// The per-node screen passes both of these, and the branch check never
    /// fires; only the cumulative guard in `extend` stops the walk, where
    /// `Nibbles::extend` would otherwise panic.
    #[test]
    fn a_path_that_overruns_only_once_accumulated_is_an_error() {
        let target = B256::repeat_byte(0xab);
        // A leaf holding a single nibble, legal on its own.
        let leaf = two_item_node(&packed_path(LeafNode::ODD_FLAG | 0x0c, &[]), &[0x01]);
        let leaf_hash = keccak256(&leaf);
        // An extension carrying all 64, also legal on its own.
        let extension = two_item_node(
            &packed_path(ExtensionNode::EVEN_FLAG, target.as_slice()),
            leaf_hash.as_slice(),
        );
        let extension_hash = keccak256(&extension);

        let nodes = HashMap::from([(extension_hash, extension), (leaf_hash, leaf)]);
        assert_eq!(
            read_trie_value(&nodes, extension_hash, target),
            Err(TrieWalkError::OversizedPath { hash: leaf_hash })
        );
    }

    /// The recorded map and a bare keccak bucket fail a walk the same way.
    #[test]
    fn a_preimage_map_reports_a_missing_node_the_same_way() {
        let root = B256::repeat_byte(0xaa);
        assert_eq!(
            read_trie_value(&Preimages::new(), root, B256::repeat_byte(0x11)),
            Err(TrieWalkError::MissingNode { hash: root })
        );
    }

    /// A resolver that refuses for a reason other than not holding the node
    /// keeps its cause, rather than reading as an incomplete proof.
    #[test]
    fn a_resolver_that_refuses_is_distinct_from_a_missing_node() {
        struct WrongScheme;
        impl PreimageResolver for WrongScheme {
            fn resolve_typed_preimage(
                &self,
                preimage_type: PreimageType,
                _hash: B256,
            ) -> Result<Vec<u8>, PreimageError> {
                Err(PreimageError::UnsupportedType {
                    preimage_type,
                    want: PreimageType::Sha2_256,
                })
            }
        }

        let root = B256::repeat_byte(0xaa);
        assert_eq!(
            read_trie_value(&WrongScheme, root, B256::repeat_byte(1)),
            Err(TrieWalkError::Unresolved {
                hash: root,
                source: PreimageError::UnsupportedType {
                    preimage_type: PreimageType::Keccak256,
                    want: PreimageType::Sha2_256,
                },
            })
        );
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
            read_trie_value(&nodes, hash, B256::repeat_byte(0xaa)),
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
            read_trie_value(&nodes, hash, B256::repeat_byte(0xbb)),
            Err(TrieWalkError::OversizedPath { hash })
        );
    }

    #[test]
    fn bytes_that_are_not_a_node_are_an_error() {
        let raw = hex!("c0").to_vec(); // an empty list
        let hash = keccak256(&raw);
        let nodes = HashMap::from([(hash, raw)]);

        assert!(matches!(
            read_trie_value(&nodes, hash, B256::repeat_byte(1)),
            Err(TrieWalkError::UndecodableNode { .. })
        ));
    }

    #[test]
    fn a_legitimate_full_length_path_still_resolves() {
        // A root leaf carries the full 64-nibble key: the longest legitimate path.
        let key = keccak256(B256::repeat_byte(7));
        let (root, nodes) = trie_of(&[(key, vec![0x42])]);
        assert_eq!(read_trie_value(&nodes, root, key), Ok(Some(vec![0x42])));
    }

    /// A 17-item branch whose only child sits at nibble 0, referenced by hash.
    fn branch_with_first_child(child: B256) -> Vec<u8> {
        let mut items = vec![rlp_string(child.as_slice())];
        // The 15 remaining children and the value slot, all empty.
        items.extend(std::iter::repeat_n(rlp_string(&[]), 16));
        rlp_list(&items.iter().map(Vec::as_slice).collect::<Vec<_>>())
    }

    /// No nibble left to pick a child by; descending anyway reads another
    /// subtree and reports our key missing.
    #[test]
    fn a_branch_reached_with_the_path_exhausted_is_an_error() {
        let target = B256::repeat_byte(0xab);
        let branch = branch_with_first_child(B256::repeat_byte(0x11));
        let branch_hash = keccak256(&branch);
        // An extension carrying all 64 nibbles spends the path.
        let extension = two_item_node(
            &packed_path(ExtensionNode::EVEN_FLAG, target.as_slice()),
            branch_hash.as_slice(),
        );
        let extension_hash = keccak256(&extension);

        let nodes = HashMap::from([(extension_hash, extension), (branch_hash, branch)]);
        assert_eq!(
            read_trie_value(&nodes, extension_hash, target),
            Err(TrieWalkError::PathExhaustedAtBranch { hash: branch_hash })
        );
    }

    /// A child can point at `EMPTY_ROOT_HASH`, whose preimage is one byte.
    /// Reading that as absence turns a malformed proof into a zero slot.
    #[test]
    fn an_empty_root_reached_mid_walk_is_an_error_not_an_absence() {
        let target = B256::repeat_byte(0xab);
        let extension = two_item_node(
            &packed_path(ExtensionNode::EVEN_FLAG, &[0xab]),
            EMPTY_ROOT_HASH.as_slice(),
        );
        let extension_hash = keccak256(&extension);

        let nodes = HashMap::from([(extension_hash, extension), (EMPTY_ROOT_HASH, vec![0x80])]);
        assert_eq!(
            read_trie_value(&nodes, extension_hash, target),
            Err(TrieWalkError::MalformedNode {
                hash: EMPTY_ROOT_HASH,
                message: "empty-root node reached mid-walk",
            })
        );
    }

    /// A child's `stack` position is a popcount of the mask bits below our
    /// nibble, so only a branch with children either side of ours tests it.
    /// All sixteen covers every nibble and index.
    #[test]
    fn every_nibble_of_a_full_branch_reaches_its_own_child() {
        let leaves: Vec<(B256, Vec<u8>)> = (0u8..16)
            .map(|nibble| {
                let mut key = [0xcc; 32];
                key[0] = (nibble << 4) | 0x0b;
                (B256::from(key), vec![nibble + 1])
            })
            .collect();
        let (root, nodes) = trie_of(&leaves);

        for (key, value) in &leaves {
            assert_eq!(
                read_trie_value(&nodes, root, *key),
                Ok(Some(value.clone())),
                "the child at nibble {} was not reached",
                key[0] >> 4
            );
        }
    }

    /// Stopping at a diverging extension only differs from following it when
    /// the child is a hash. This one names a hash nothing recorded.
    #[test]
    fn a_diverging_extension_proves_absence_without_following_its_child() {
        let target = B256::repeat_byte(0xab);
        let extension = two_item_node(
            &packed_path(ExtensionNode::EVEN_FLAG, &[0xcd]),
            B256::repeat_byte(0x11).as_slice(),
        );
        let extension_hash = keccak256(&extension);

        let nodes = HashMap::from([(extension_hash, extension)]);
        assert_eq!(read_trie_value(&nodes, extension_hash, target), Ok(None));
    }

    /// Bytes that fail even the first RLP header, which an RPC can serve.
    #[test]
    fn empty_node_bytes_are_an_error_not_a_panic() {
        let raw = Vec::new();
        let hash = keccak256(&raw);
        let nodes = HashMap::from([(hash, raw)]);

        assert!(matches!(
            read_trie_value(&nodes, hash, B256::repeat_byte(1)),
            Err(TrieWalkError::UndecodableNode { .. })
        ));
    }

    /// A branch's nibble-0 child sits where a path would, and is a list when
    /// inlined, so a long first item must not be measured as a path.
    #[test]
    fn a_node_whose_first_item_is_a_long_list_is_undecodable_not_oversized() {
        // Long enough to measure as an over-long path, if mistaken for one.
        let long_list = rlp_list(&[&[0x11u8; 40][..]]);
        let raw = rlp_list(&[&long_list, &[0x02][..]]);
        let hash = keccak256(&raw);
        let nodes = HashMap::from([(hash, raw)]);

        assert!(matches!(
            read_trie_value(&nodes, hash, B256::repeat_byte(1)),
            Err(TrieWalkError::UndecodableNode { .. })
        ));
    }

    /// A node is always a list, so a string's contents must not be read as one.
    #[test]
    fn a_string_whose_contents_resemble_a_long_path_is_undecodable_not_oversized() {
        // A string whose contents, read as a node's would be, parse as a
        // 33-byte odd-flagged path: 65 nibbles.
        let path = rlp_string(&packed_path(ExtensionNode::ODD_FLAG, &[0x00; 32]));
        let raw = rlp_string(&[&path[..], &[0x00; 6][..]].concat());
        let hash = keccak256(&raw);
        let nodes = HashMap::from([(hash, raw)]);

        assert!(matches!(
            read_trie_value(&nodes, hash, B256::repeat_byte(1)),
            Err(TrieWalkError::UndecodableNode { .. })
        ));
    }

    /// A key under [`fanned_trie`], whose first nibble is `nibble`.
    fn fanned_key(nibble: u8) -> B256 {
        let mut key = [0xcc; 32];
        key[0] = (nibble << 4) | 0x0b;
        B256::from(key)
    }

    /// A root branch with a child at every nibble, each a node of its own.
    fn fanned_trie() -> (B256, HashMap<B256, Vec<u8>>) {
        let leaves: Vec<(B256, Vec<u8>)> =
            (0u8..16).map(|n| (fanned_key(n), vec![n + 1])).collect();
        trie_of(&leaves)
    }

    /// alloy's verifier is an independent implementation, so it grades the walk.
    #[test]
    fn the_nodes_for_a_full_key_verify_as_an_inclusion_proof() {
        let (root, nodes) = fanned_trie();

        for nibble in 0u8..16 {
            let path = Nibbles::unpack(fanned_key(nibble));
            let proof: Vec<Bytes> = read_proof_nodes(&nodes, root, &path)
                .unwrap()
                .nodes_sorted()
                .into_iter()
                .map(|(_, node)| node)
                .collect();

            verify_proof(root, path, Some(vec![nibble + 1]), proof.iter())
                .expect("the walked nodes prove the leaf");
        }
    }

    /// What a collapsing branch asks for: a node partway down, where no key lives.
    #[test]
    fn an_interior_path_stops_at_the_node_it_names() {
        let (root, nodes) = fanned_trie();
        let child = Nibbles::from_nibbles([0x5]);

        let proof = read_proof_nodes(&nodes, root, &child).unwrap();

        assert_eq!(
            proof
                .nodes_sorted()
                .into_iter()
                .map(|(path, _)| path)
                .collect::<Vec<_>>(),
            vec![Nibbles::new(), child],
            "the root branch and the child it names, and nothing below"
        );
    }

    /// Without this, the tests above could pass on a walk returning fewer nodes
    /// than it reached.
    #[test]
    fn a_missing_node_is_an_error_not_a_short_proof() {
        let (root, mut nodes) = fanned_trie();
        let path = Nibbles::unpack(fanned_key(5));

        let leaf_rlp = read_proof_nodes(&nodes, root, &path)
            .unwrap()
            .get(&Nibbles::from_nibbles([0x5]))
            .cloned()
            .expect("the child at nibble 5 is a node of its own");
        assert!(nodes.remove(&keccak256(&leaf_rlp)).is_some());

        assert_eq!(
            read_proof_nodes(&nodes, root, &path),
            Err(TrieWalkError::MissingNode {
                hash: keccak256(&leaf_rlp)
            })
        );
    }

    #[test]
    fn the_empty_root_yields_its_own_node() {
        let proof = read_proof_nodes(
            &HashMap::<B256, Vec<u8>>::new(),
            EMPTY_ROOT_HASH,
            &Nibbles::new(),
        )
        .unwrap();

        let node = Bytes::from([EMPTY_STRING_CODE]);
        assert_eq!(keccak256(&node), EMPTY_ROOT_HASH);
        assert_eq!(proof.nodes_sorted(), vec![(Nibbles::new(), node)]);
    }

    #[test]
    fn an_extension_stepping_past_the_path_is_an_error() {
        let leaf = two_item_node(&packed_path(LeafNode::EVEN_FLAG, &[0x11; 30]), &[0x01]);
        let leaf_hash = keccak256(&leaf);
        // An extension at the root carrying the four nibbles a, b, c, d.
        let extension = two_item_node(
            &packed_path(ExtensionNode::EVEN_FLAG, &[0xab, 0xcd]),
            leaf_hash.as_slice(),
        );
        let extension_hash = keccak256(&extension);
        let nodes = HashMap::from([(extension_hash, extension), (leaf_hash, leaf)]);

        assert_eq!(
            read_proof_nodes(
                &nodes,
                extension_hash,
                &Nibbles::from_nibbles([0x0a, 0x0b, 0x0c])
            ),
            Err(TrieWalkError::PathOvershot {
                hash: extension_hash,
                path: Nibbles::from_nibbles([0x0a, 0x0b, 0x0c, 0x0d]),
            })
        );
    }
}
