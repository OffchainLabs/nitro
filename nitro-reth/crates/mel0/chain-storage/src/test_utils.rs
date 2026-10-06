// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
//! Trie builders and assertions for both halves of a storage read.
//!
//! [`StateFixture`] builds a real secure state and serves the `eth_getProof`
//! responses a node would; [`assert_proven`] checks the other direction.
//! [`InboxFixture`] adds the messages the accumulators commit to.
//!
//! [`walk_recorded`] duplicates [`crate::read_trie_value`] on purpose: checking
//! a recording with the code that produced it would let one bug hide another.

use std::collections::{BTreeMap, HashMap};

use alloy_primitives::{Address, B256, Bytes, U256, keccak256};
use alloy_rlp::Decodable;
use alloy_rpc_types_eth::{EIP1186AccountProofResponse, EIP1186StorageProof, Header};
use alloy_trie::{
    EMPTY_ROOT_HASH, HashBuilder, KECCAK_EMPTY, Nibbles, TrieAccount,
    nodes::TrieNode,
    proof::{ProofNodes, ProofRetainer, verify_proof},
};
use arb_da_provider::{PreimageType, Preimages, record_preimage};

use crate::{
    read::AccumulatorRequest,
    slots::{
        BRIDGE_DELAYED_INBOX_ACCS_LEN_SLOT, BRIDGE_SEQUENCER_INBOX_ACCS_LEN_SLOT,
        array_element_slot, slot,
    },
};

/// The Bridge in [`bridge_fixture`].
pub const BRIDGE: Address = Address::repeat_byte(0xb0);
/// A second account in [`bridge_fixture`], so its state trie branches.
pub const OTHER: Address = Address::repeat_byte(0xc0);
/// An address [`bridge_fixture`] does not hold, for absent-account cases.
pub const MISSING: Address = Address::repeat_byte(0xde);

/// The accumulators the fixture bridge holds.
pub const SEQUENCER_ACCS: [u64; 2] = [0xa1, 0xa2];
pub const DELAYED_ACCS: [u64; 1] = [0xd1];

/// A bridge-shaped account: both array lengths, and entries of each array.
pub fn bridge_fixture() -> StateFixture {
    bridge_with_accs(&DELAYED_ACCS.map(word), &SEQUENCER_ACCS.map(word))
}

/// [`bridge_fixture`] with the given arrays.
pub fn bridge_with_accs(delayed_accs: &[B256], sequencer_accs: &[B256]) -> StateFixture {
    let mut storage = vec![
        (
            slot(BRIDGE_DELAYED_INBOX_ACCS_LEN_SLOT),
            U256::from(delayed_accs.len()),
        ),
        (
            slot(BRIDGE_SEQUENCER_INBOX_ACCS_LEN_SLOT),
            U256::from(sequencer_accs.len()),
        ),
    ];
    for (i, acc) in sequencer_accs.iter().enumerate() {
        storage.push((
            array_element_slot(BRIDGE_SEQUENCER_INBOX_ACCS_LEN_SLOT, i as u64),
            U256::from_be_bytes(acc.0),
        ));
    }
    for (i, acc) in delayed_accs.iter().enumerate() {
        storage.push((
            array_element_slot(BRIDGE_DELAYED_INBOX_ACCS_LEN_SLOT, i as u64),
            U256::from_be_bytes(acc.0),
        ));
    }
    StateFixture::build([
        AccountFixture::with_storage(BRIDGE, storage),
        // So the state trie branches rather than holding a lone leaf.
        AccountFixture::with_storage(OTHER, [(B256::repeat_byte(0x01), U256::from(5))]),
    ])
}

/// How many entries [`deep_bridge_fixture`] puts in each accumulator array.
pub const DEEP_ACCS: u64 = 256;

/// The sequencer accumulator [`deep_bridge_fixture`] holds at `index`.
pub fn deep_sequencer_acc(index: u64) -> U256 {
    U256::from(0x5e00_0000u64 + index)
}

/// The delayed accumulator [`deep_bridge_fixture`] holds at `index`.
pub fn deep_delayed_acc(index: u64) -> U256 {
    U256::from(0xde00_0000u64 + index)
}

/// A Bridge with [`DEEP_ACCS`] entries in each array.
///
/// [`bridge_fixture`]'s five slots all sit near the storage root, so proofs
/// over it never cross a branch or an extension. This one is deep enough that
/// they do, and that an absent index ends at a diverging leaf.
pub fn deep_bridge_fixture() -> StateFixture {
    let mut storage = vec![
        (
            slot(BRIDGE_DELAYED_INBOX_ACCS_LEN_SLOT),
            U256::from(DEEP_ACCS),
        ),
        (
            slot(BRIDGE_SEQUENCER_INBOX_ACCS_LEN_SLOT),
            U256::from(DEEP_ACCS),
        ),
    ];
    for index in 0..DEEP_ACCS {
        storage.push((
            array_element_slot(BRIDGE_SEQUENCER_INBOX_ACCS_LEN_SLOT, index),
            deep_sequencer_acc(index),
        ));
        storage.push((
            array_element_slot(BRIDGE_DELAYED_INBOX_ACCS_LEN_SLOT, index),
            deep_delayed_acc(index),
        ));
    }
    StateFixture::build([
        AccountFixture::with_storage(BRIDGE, storage),
        AccountFixture::with_storage(OTHER, [(B256::repeat_byte(0x01), U256::from(5))]),
    ])
}

/// A header pinned to `state_root`, with a hash that matches its encoding.
pub fn header_at(number: u64, state_root: B256) -> Header {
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

/// One account in a [`StateFixture`].
#[derive(Debug, Clone)]
pub struct AccountFixture {
    pub address: Address,
    pub nonce: u64,
    pub balance: U256,
    /// Slot to value. Zero is not stored on chain; query it for an exclusion
    /// proof instead.
    pub storage: BTreeMap<B256, U256>,
}

impl AccountFixture {
    /// An account with the given storage, and a nonce so it is non-empty.
    pub fn with_storage(address: Address, storage: impl IntoIterator<Item = (B256, U256)>) -> Self {
        Self {
            address,
            nonce: 1,
            balance: U256::ZERO,
            storage: storage.into_iter().collect(),
        }
    }

    fn trie_account(&self, storage_root: B256) -> TrieAccount {
        TrieAccount {
            nonce: self.nonce,
            balance: self.balance,
            storage_root,
            code_hash: KECCAK_EMPTY,
        }
    }
}

#[derive(Debug)]
struct BuiltTrie {
    root: B256,
    nodes: ProofNodes,
}

/// A secure trie over `leaves`, retaining every node so any key can be proven.
fn build_trie(leaves: &BTreeMap<B256, Vec<u8>>) -> BuiltTrie {
    if leaves.is_empty() {
        return BuiltTrie {
            root: EMPTY_ROOT_HASH,
            nodes: ProofNodes::default(),
        };
    }
    // Every internal node prefixes some leaf, so retaining all leaf keys
    // retains every node, including what an exclusion proof needs.
    let retainer = ProofRetainer::from_iter(leaves.keys().map(Nibbles::unpack));
    let mut builder = HashBuilder::default().with_proof_retainer(retainer);
    // `add_leaf` requires strictly ascending keys, which `BTreeMap` gives us.
    for (hashed_key, value) in leaves {
        builder.add_leaf(Nibbles::unpack(hashed_key), value);
    }
    let root = builder.root();
    BuiltTrie {
        root,
        nodes: builder.take_proof_nodes(),
    }
}

impl BuiltTrie {
    /// Proof nodes for `hashed_key`, root-first; exclusion if absent.
    fn proof_for(&self, hashed_key: B256) -> Vec<Bytes> {
        self.nodes
            .matching_nodes_sorted(&Nibbles::unpack(hashed_key))
            .into_iter()
            .map(|(_, node)| node)
            .collect()
    }
}

/// Answers `eth_getProof` for any account and slot, present or not.
#[derive(Debug)]
pub struct StateFixture {
    state_root: B256,
    state: BuiltTrie,
    accounts: Vec<AccountFixture>,
    storage: HashMap<Address, BuiltTrie>,
}

impl StateFixture {
    pub fn build(accounts: impl IntoIterator<Item = AccountFixture>) -> Self {
        let accounts: Vec<_> = accounts.into_iter().collect();

        let mut storage = HashMap::new();
        let mut state_leaves = BTreeMap::new();
        for account in &accounts {
            let leaves: BTreeMap<B256, Vec<u8>> = account
                .storage
                .iter()
                .map(|(slot, value)| (keccak256(slot), alloy_rlp::encode(value)))
                .collect();
            let trie = build_trie(&leaves);
            state_leaves.insert(
                keccak256(account.address),
                alloy_rlp::encode(account.trie_account(trie.root)),
            );
            storage.insert(account.address, trie);
        }

        let state = build_trie(&state_leaves);
        Self {
            state_root: state.root,
            state,
            accounts,
            storage,
        }
    }

    pub fn state_root(&self) -> B256 {
        self.state_root
    }

    /// The storage root of `address`, or the empty-trie root if it has none.
    pub fn storage_root(&self, address: Address) -> B256 {
        self.storage
            .get(&address)
            .map_or(EMPTY_ROOT_HASH, |trie| trie.root)
    }

    /// The account leaf as committed in the state trie.
    pub fn trie_account(&self, address: Address) -> Option<TrieAccount> {
        self.account(address)
            .map(|a| a.trie_account(self.storage_root(address)))
    }

    /// The value stored at `slot`, zero if unset.
    pub fn storage_value(&self, address: Address, slot: B256) -> U256 {
        self.account(address)
            .and_then(|a| a.storage.get(&slot).copied())
            .unwrap_or(U256::ZERO)
    }

    /// The `eth_getProof` response a node would return.
    pub fn eip1186_response(
        &self,
        address: Address,
        slots: &[B256],
    ) -> EIP1186AccountProofResponse {
        let account = self.account(address);
        let storage_proof = slots
            .iter()
            .map(|slot| EIP1186StorageProof {
                key: (*slot).into(),
                value: self.storage_value(address, *slot),
                proof: self
                    .storage
                    .get(&address)
                    .map(|trie| trie.proof_for(keccak256(slot)))
                    .unwrap_or_default(),
            })
            .collect();

        EIP1186AccountProofResponse {
            address,
            balance: account.map_or(U256::ZERO, |a| a.balance),
            code_hash: KECCAK_EMPTY,
            nonce: account.map_or(0, |a| a.nonce),
            storage_hash: self.storage_root(address),
            account_proof: self.state.proof_for(keccak256(address)),
            storage_proof,
        }
    }

    fn account(&self, address: Address) -> Option<&AccountFixture> {
        self.accounts.iter().find(|a| a.address == address)
    }
}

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
    let encoded = alloy_rlp::encode(&header.inner);
    let hash = keccak256(&encoded);
    record_preimage(preimages, PreimageType::Keccak256, hash, encoded);
    hash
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

/// Batches and delayed messages accumulated as `AbsBridge` accumulates them,
/// with the preimages Go's `RecordInboxPreimages` records for each.
#[derive(Debug, Default)]
pub struct InboxFixture {
    pub batches: Vec<Vec<u8>>,
    pub sequencer_accs: Vec<B256>,
    pub delayed_messages: Vec<Vec<u8>>,
    pub delayed_accs: Vec<B256>,
    pub message_preimages: Preimages,
}

impl InboxFixture {
    /// `msg` is the delayed message as `readDelayedInboxMessage` serves it.
    pub fn push_delayed_message(&mut self, msg: Vec<u8>) {
        // `Messages.messageHash`'s preimage: the sender unpadded, the body hashed.
        let (header, l2_msg) = msg.split_at(113);
        let fields = [&header[..1], &header[13..], keccak256(l2_msg).as_slice()].concat();
        let prev_acc = self.delayed_accs.last().copied().unwrap_or_default();
        let link = [prev_acc.as_slice(), keccak256(&fields).as_slice()].concat();
        self.delayed_accs.push(keccak256(&link));
        for preimage in [link, fields, l2_msg.to_vec()] {
            record_keccak_preimage(&mut self.message_preimages, preimage);
        }
        self.delayed_messages.push(msg);
    }

    /// `data` is the 40-byte header, then the payload; the header ends in the
    /// `afterDelayedMessagesRead` that picks the delayed accumulator folded in.
    pub fn push_batch(&mut self, data: Vec<u8>) {
        let after_delayed = u64::from_be_bytes(data[32..40].try_into().expect("8 bytes"));
        let delayed_acc = match after_delayed {
            0 => B256::ZERO,
            read => self.delayed_accs[read as usize - 1],
        };
        let before_acc = self.sequencer_accs.last().copied().unwrap_or_default();
        let link = [
            before_acc.as_slice(),
            keccak256(&data).as_slice(),
            delayed_acc.as_slice(),
        ]
        .concat();
        self.sequencer_accs.push(keccak256(&link));
        for preimage in [link, data.clone()] {
            record_keccak_preimage(&mut self.message_preimages, preimage);
        }
        self.batches.push(data);
    }

    /// A replay's oracle at one block holding this inbox: the header, proofs of
    /// every accumulator and of the first index past each end, and the message
    /// preimages. Returns it with the block hash.
    pub fn record(&self) -> (Preimages, B256) {
        let fixture = bridge_with_accs(&self.delayed_accs, &self.sequencer_accs);
        let delayed: Vec<u64> = (0..=self.delayed_accs.len() as u64).collect();
        let sequencer: Vec<u64> = (0..=self.sequencer_accs.len() as u64).collect();
        let slots = AccumulatorRequest {
            delayed: &delayed,
            sequencer: &sequencer,
        }
        .slots();

        let mut preimages = self.message_preimages.clone();
        let block_hash =
            record_header_preimage(&mut preimages, &header_at(42, fixture.state_root()));
        record_proof_node_preimages(&mut preimages, &fixture.eip1186_response(BRIDGE, &slots));
        (preimages, block_hash)
    }
}

fn record_keccak_preimage(preimages: &mut Preimages, value: Vec<u8>) {
    record_preimage(preimages, PreimageType::Keccak256, keccak256(&value), value);
}

/// A one-leaf trie: its root hash, and the leaf node that is that root.
pub fn leaf_trie(hashed_key: B256, value: Vec<u8>) -> (B256, Vec<u8>) {
    let node = alloy_rlp::encode(alloy_trie::nodes::LeafNode::new(
        Nibbles::unpack(hashed_key),
        value,
    ));
    (keccak256(&node), node)
}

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
    use super::*;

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
