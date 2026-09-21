// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
//! Trie builders and assertions for exercising both halves of a storage read.
//!
//! [`StateFixture`] builds a real secure Merkle-Patricia state and hands out
//! the `eth_getProof` responses a node would return for it. [`assert_proven`]
//! checks the other direction: that a set of recorded preimages is enough to
//! reach a value using content-addressed lookups alone, the way a replay must.
//! That round trip — build, record, walk — is the contract recording exists to
//! satisfy, so these helpers carry their own tests.
//!
//! [`walk_recorded`] deliberately repeats work [`crate::read_trie_value`]
//! already does. Checking a recording with the same code that produced it would
//! let one bug hide another, so this walk is written separately and leans on
//! `alloy_trie`'s verifier to judge what it collects.

use std::collections::{BTreeMap, HashMap};

use alloy_primitives::{Address, B256, Bytes, U256, keccak256};
use alloy_rlp::Decodable;
use alloy_rpc_types_eth::{EIP1186AccountProofResponse, EIP1186StorageProof};
use alloy_trie::{
    EMPTY_ROOT_HASH, HashBuilder, KECCAK_EMPTY, Nibbles, TrieAccount,
    nodes::TrieNode,
    proof::{ProofNodes, ProofRetainer, verify_proof},
};
use arb_da_provider::{PreimageType, Preimages};

/// One account in a [`StateFixture`], with its storage.
#[derive(Debug, Clone)]
pub struct AccountFixture {
    pub address: Address,
    pub nonce: u64,
    pub balance: U256,
    /// Slot to value. Zero values are not stored on chain, so don't put them
    /// here — query them instead, to get an exclusion proof.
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

/// Builds a secure trie over `leaves` (already-hashed key to RLP value),
/// retaining every node so a proof can be cut for any key afterwards.
fn build_trie(leaves: &BTreeMap<B256, Vec<u8>>) -> BuiltTrie {
    if leaves.is_empty() {
        return BuiltTrie {
            root: EMPTY_ROOT_HASH,
            nodes: ProofNodes::default(),
        };
    }
    // Retaining every leaf key retains every node: each internal node's path is
    // a prefix of some leaf. That lets `proof_for` serve exclusion proofs for
    // keys nobody declared up front.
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
    /// The proof nodes for `hashed_key`, root-first, as `eth_getProof` returns
    /// them. Works for absent keys too, yielding an exclusion proof.
    fn proof_for(&self, hashed_key: B256) -> Vec<Bytes> {
        self.nodes
            .matching_nodes_sorted(&Nibbles::unpack(hashed_key))
            .into_iter()
            .map(|(_, node)| node)
            .collect()
    }
}

/// A parent-chain state built from [`AccountFixture`]s, able to answer
/// `eth_getProof` for any account and slot — present or not.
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

    /// The state root to record proofs against.
    pub fn state_root(&self) -> B256 {
        self.state_root
    }

    /// The storage root of `address`, or the empty-trie root if it has none.
    pub fn storage_root(&self, address: Address) -> B256 {
        self.storage
            .get(&address)
            .map_or(EMPTY_ROOT_HASH, |trie| trie.root)
    }

    /// The account leaf as it is committed in the state trie.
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

    /// The `eth_getProof` response for `address` and `slots`, shaped exactly as
    /// a node returns it: one storage proof per slot, in request order.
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

/// Walks from `root` towards `hashed_key`, resolving each node only by its
/// hash, and returns the nodes it passed through, root-first.
///
/// This is the replay's view of a recorded set: it can follow nothing that was
/// not recorded. `Err(hash)` names the first node that is missing, meaning the
/// recorded set is insufficient. Stopping early is normal and correct — an
/// exclusion proof ends at whichever node proves the key is absent.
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
            // The leaf (or an empty root) settles it; `verify_proof` judges
            // whether it holds the expected value.
            TrieNode::Leaf(_) | TrieNode::EmptyRoot => break,
        }
        // A child small enough to be inlined has no hash of its own and lives
        // in the bytes of the node just visited, so there is nothing to fetch.
    }

    Ok(visited)
}

/// Asserts that `nodes` proves `hashed_key` holds `expected` under `root`
/// (`None` asserting the key is absent), reachable by content address alone.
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

    /// Records straight from the fixture, bypassing the production recorder, so
    /// the harness can be trusted before it is used to test that recorder.
    fn record_all(resp: &EIP1186AccountProofResponse) -> HashMap<B256, Vec<u8>> {
        let mut nodes = HashMap::new();
        for node in resp
            .account_proof
            .iter()
            .chain(resp.storage_proof.iter().flat_map(|sp| sp.proof.iter()))
        {
            nodes.insert(keccak256(node), node.to_vec());
        }
        nodes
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

    /// The sufficiency assertion must fail when a node is missing, or every
    /// test built on it would pass without proving anything.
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
