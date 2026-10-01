// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
//! Filing preimages the way a correct recording leaves them, for tests that
//! build their own oracle.

use std::collections::HashMap;

use alloy_consensus::Header;
use alloy_primitives::{B256, U256, keccak256};
use alloy_rpc_types_eth::EIP1186AccountProofResponse;
use alloy_trie::Nibbles;
use arb_da_provider::{PreimageType, Preimages, record_preimage};

/// The keccak preimages of `preimages` — the only bucket a storage walk reads.
pub fn keccak_bucket(preimages: &Preimages) -> HashMap<B256, Vec<u8>> {
    preimages
        .get(&PreimageType::Keccak256)
        .cloned()
        .unwrap_or_default()
}

/// Records `header`'s RLP under the hash of that encoding, and returns it.
///
/// Unlike `mel0_recording`'s `record_header`, nothing is checked: this is just
/// what a correct recording leaves behind.
pub fn record_header_preimage(preimages: &mut Preimages, header: &Header) -> B256 {
    let encoded = alloy_rlp::encode(header);
    let hash = keccak256(&encoded);
    record_preimage(preimages, PreimageType::Keccak256, hash, encoded);
    hash
}

/// Records a header for block `number` on `parent_hash`, pinned to
/// `state_root`, and returns its hash.
pub fn file_header(
    preimages: &mut Preimages,
    number: u64,
    parent_hash: B256,
    state_root: B256,
) -> B256 {
    record_header_preimage(
        preimages,
        &Header {
            number,
            parent_hash,
            state_root,
            ..Default::default()
        },
    )
}

/// Records every trie node of `resp` under its own hash.
///
/// The read tests build their oracle with this, since the real recorder lives
/// in a crate that depends on this one.
pub fn record_proof_node_preimages(preimages: &mut Preimages, resp: &EIP1186AccountProofResponse) {
    for node in resp
        .account_proof
        .iter()
        .chain(resp.storage_proof.iter().flat_map(|sp| sp.proof.iter()))
    {
        record_preimage(
            preimages,
            PreimageType::Keccak256,
            keccak256(node),
            node.to_vec(),
        );
    }
}

/// The storage word `value` as the reader returns it.
pub fn word(value: u64) -> B256 {
    B256::from(U256::from(value))
}

/// A one-leaf trie: its root hash, and the leaf node that is that root.
pub fn leaf_trie(hashed_key: B256, value: Vec<u8>) -> (B256, Vec<u8>) {
    let node = alloy_rlp::encode(alloy_trie::nodes::LeafNode::new(
        Nibbles::unpack(hashed_key),
        value,
    ));
    (keccak256(&node), node)
}
