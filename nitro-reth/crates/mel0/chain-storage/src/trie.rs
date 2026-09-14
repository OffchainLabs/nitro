// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
//! Resolving a Merkle-Patricia key against content-addressed nodes.
//!
//! This is the replay machine's view of the world: nodes are looked up only by
//! their hash, so a node that was never recorded simply cannot be followed, and
//! a node whose bytes were tampered with is never found in the first place. The
//! hash chain therefore needs no separate check — content addressing *is* the
//! check.
//!
//! Absence is distinguished from ignorance, which is the whole point. Reaching
//! a branch with no child on our path, or a leaf or extension whose key
//! diverges, *proves* the key is absent. Running out of recorded nodes proves
//! nothing, and is an error. `alloy_trie::proof::verify_proof` does not draw
//! that distinction — it treats a walk that stopped early as an exclusion — so
//! a truncated inclusion proof passes there as a proof of absence. Recording
//! must not inherit that, or a node could report any slot as zero by chopping
//! the last entry off the proof.
//!
//! Node bytes arrive from an untrusted RPC, so nothing here may panic on them.
//! That takes care: `alloy_trie`'s decoder and `Nibbles` report an over-long
//! path by asserting rather than erroring, so paths are screened for length
//! before either is handed the bytes.

use std::collections::HashMap;

use alloy_primitives::B256;
use alloy_rlp::Decodable;
use alloy_trie::{
    EMPTY_ROOT_HASH, Nibbles,
    nodes::{ExtensionNode, LeafNode, TrieNode},
};

/// How many nibbles a key has: 32 bytes, two nibbles each.
const PATH_NIBBLES: usize = 64;

/// The recorded nodes are not enough to settle a lookup, or are not nodes.
#[derive(Debug, thiserror::Error, PartialEq, Eq)]
pub enum TrieWalkError {
    #[error("trie node {hash} is missing, so the key cannot be resolved")]
    MissingNode { hash: B256 },

    #[error("trie node {hash} is not valid RLP: {message}")]
    UndecodableNode { hash: B256, message: String },

    /// A node claims a path longer than a key, so it cannot belong to this
    /// trie. Rejected explicitly because the decoder would otherwise abort.
    #[error("trie node {hash} has a path longer than the {PATH_NIBBLES}-nibble key")]
    OversizedPath { hash: B256 },
}

/// Resolves `hashed_key` under `root`, using only nodes found by hash in
/// `nodes`.
///
/// Returns the RLP-encoded leaf value if the key is present, `None` if the trie
/// *proves* it absent, and an error if the node set is too incomplete, or too
/// malformed, to tell the two apart.
pub fn resolve(
    nodes: &HashMap<B256, Vec<u8>>,
    root: B256,
    hashed_key: B256,
) -> Result<Option<Vec<u8>>, TrieWalkError> {
    if root == EMPTY_ROOT_HASH {
        return Ok(None);
    }

    let key = Nibbles::unpack(hashed_key);
    let mut walked = Nibbles::new();
    // A child is either referenced by hash, or small enough that its RLP is
    // inlined in its parent, in which case there is nothing to look up. Either
    // way `source_hash` names the recorded node the bytes came from, so errors
    // can point at it (for an inlined child, that is its containing node).
    let mut next = Child::Hash(root);

    loop {
        let (node, source_hash) = match next {
            Child::Hash(hash) => {
                let raw = nodes
                    .get(&hash)
                    .ok_or(TrieWalkError::MissingNode { hash })?;
                (decode_node(raw, hash)?, hash)
            }
            Child::Inline { bytes, source_hash } => {
                (decode_node(&bytes, source_hash)?, source_hash)
            }
        };

        match node {
            // Only ever the root of an empty trie, which `root` ruled out
            // above; a node referencing one is malformed, not a proof.
            TrieNode::EmptyRoot => {
                return Err(TrieWalkError::UndecodableNode {
                    hash: source_hash,
                    message: "empty-root node reached mid-walk".into(),
                });
            }

            TrieNode::Leaf(leaf) => {
                extend(&mut walked, &leaf.key, source_hash)?;
                // A leaf on our path whose key differs proves absence: it
                // occupies the only place ours could have been.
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
                    // The path ran out at a branch. Ethereum tries hold no
                    // value there, so this cannot be an inclusion, and it is
                    // not a proof of absence either.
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

/// Appends a node's key to the walked path, refusing one that would overrun it.
///
/// `Nibbles::extend` asserts instead of erroring, and these lengths come from
/// untrusted bytes.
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
/// `TrieNode::decode` unpacks a leaf or extension key through `Nibbles::unpack`
/// and `join`, both of which *assert* on over-long input, so an oversized key
/// would abort the process instead of returning an error. This screens for
/// exactly that case; anything it cannot make sense of is `false`, passing the
/// bytes through for the decoder to reject with a proper error.
fn has_oversized_path(raw: &[u8]) -> bool {
    // A node is an RLP list; anything else is the decoder's problem.
    let mut buf = raw;
    let Ok(header) = alloy_rlp::Header::decode(&mut buf) else {
        return false;
    };
    if !header.list {
        return false;
    }

    // The dangerous input is the first item of a two-item (leaf or extension)
    // node: its packed path, which the decoder unpacks unchecked. A branch's
    // first item is a child reference, never long enough to matter. Skip
    // shapes that cannot be that packed path.
    let Ok(item) = alloy_rlp::Header::decode(&mut buf) else {
        return false;
    };
    if item.list || item.payload_length == 0 || item.payload_length > buf.len() {
        return false;
    }
    let packed = &buf[..item.payload_length];

    // Compact path encoding: a flag byte, then two nibbles per byte. An odd
    // flag carries the path's first nibble in the flag byte itself.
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
    use alloy_primitives::{Bytes, hex, keccak256};
    use alloy_trie::{HashBuilder, proof::ProofRetainer};

    use super::*;

    /// Builds a trie over already-hashed keys, returning its root and every
    /// node, keyed by hash — what a complete recording of it looks like.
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

    /// A trie whose keys share a long prefix, so it needs an extension node,
    /// and whose values are tiny, so the leaves below it are inlined into
    /// their parent rather than referenced by hash.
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
            resolve(&HashMap::new(), EMPTY_ROOT_HASH, B256::repeat_byte(1)),
            Ok(None)
        );
    }

    #[test]
    fn a_missing_root_is_an_error_not_an_absence() {
        let root = B256::repeat_byte(0xaa);
        assert_eq!(
            resolve(&HashMap::new(), root, B256::repeat_byte(1)),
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

    /// A leaf whose key differs from ours also proves absence — a distinct path
    /// from the branch case, and the one that decides whether a neighbouring
    /// slot's value can be handed back as if it were ours.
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

    /// The same, one level down: the walk descends a branch on a shared nibble
    /// and lands on a neighbour's leaf.
    #[test]
    fn a_leaf_reached_through_a_branch_still_proves_absence() {
        let mut near = [0x11; 32];
        near[31] = 0x99;
        let near = B256::from(near);
        let (root, nodes) = trie_of(&[
            (B256::repeat_byte(0x11), vec![0xaa]),
            (B256::repeat_byte(0x22), vec![0xbb]),
        ]);

        // `near` shares its leading nibbles with the 0x11 leaf, so the walk
        // reaches that leaf and must reject it on the key comparison.
        assert_eq!(resolve(&nodes, root, near), Ok(None));
    }

    /// Extension nodes are a distinct arm of the walk, only built when keys
    /// share a long prefix.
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

    /// Children small enough to be inlined live in their parent's bytes and are
    /// never entries of their own, so the walk must decode them in place rather
    /// than look for a node that will never be there.
    #[test]
    fn inlined_children_are_decoded_from_their_parent() {
        let trie = deep_trie();

        // Drop every leaf from the node set. A leaf referenced by hash would
        // now be unreachable; one inlined into its parent is unaffected,
        // because its bytes were never a separate entry to begin with.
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

    /// RLP-encodes a two-item `[packed_path, value]` list — the wire shape of
    /// a leaf or extension node — so malformed-node tests can state the path
    /// they mean instead of hand-assembling RLP headers.
    fn two_item_node(packed_path: &[u8], value: &[u8]) -> Vec<u8> {
        let mut out = Vec::new();
        alloy_rlp::encode_list::<&[u8], [u8]>(&[packed_path, value], &mut out);
        out
    }

    /// The compact path encoding: a flag byte (odd flags carry the path's
    /// first nibble), then the remaining nibbles packed two per byte.
    fn packed_path(flag_byte: u8, packed_nibbles: &[u8]) -> Vec<u8> {
        let mut out = vec![flag_byte];
        out.extend_from_slice(packed_nibbles);
        out
    }

    /// Node bytes come from an untrusted RPC, so a malformed one must be an
    /// error. The decoder asserts on an over-long path, so this would abort the
    /// process if it were not screened first.
    #[test]
    fn a_node_whose_path_overruns_the_key_is_an_error_not_a_panic() {
        // 32 packed bytes under an odd flag unpack to 65 nibbles: one more
        // than a key has.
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
        // A single leaf at the root carries the whole 64-nibble key, the
        // longest a node may legitimately hold.
        let key = keccak256(B256::repeat_byte(7));
        let (root, nodes) = trie_of(&[(key, vec![0x42])]);
        assert_eq!(resolve(&nodes, root, key), Ok(Some(vec![0x42])));
    }
}
