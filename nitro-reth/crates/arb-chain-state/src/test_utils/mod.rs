// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
//! Trie builders and assertions for both halves of a storage read.
//!
//! [`StateFixture`] builds a real secure state and serves the `eth_getProof`
//! responses a node would; [`assert_proven`] checks the other direction.
//!
//! [`walk_recorded`] duplicates [`crate::read_trie_value`] on purpose: checking
//! a recording with the code that produced it would let one bug hide another.

#[cfg(test)]
mod bundle_tests;
#[cfg(test)]
mod counting;
mod proof;
mod record;

use std::collections::{BTreeMap, HashMap};

use alloy_primitives::{Address, B256, Bytes, U256, keccak256};
use alloy_rpc_types_eth::{EIP1186AccountProofResponse, EIP1186StorageProof, Header};
use alloy_trie::{
    EMPTY_ROOT_HASH, HashBuilder, KECCAK_EMPTY, Nibbles, TrieAccount,
    proof::{ProofNodes, ProofRetainer},
};
#[cfg(test)]
pub(crate) use counting::CountingResolver;
pub use proof::{assert_proven, assert_slot_proven, walk_recorded};
pub use record::{
    file_header, keccak_bucket, leaf_trie, record_header_preimage, record_proof_node_preimages,
};
use revm::{
    database::{BundleAccount, BundleState},
    state::{AccountInfo, Bytecode},
};

use crate::{PreimageType, Preimages, record_preimage};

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
    pub code: Option<Bytes>,
}

impl AccountFixture {
    /// An account with the given storage, and a nonce so it is non-empty.
    pub fn with_storage(address: Address, storage: impl IntoIterator<Item = (B256, U256)>) -> Self {
        Self {
            address,
            nonce: 1,
            balance: U256::ZERO,
            storage: storage.into_iter().collect(),
            code: None,
        }
    }

    /// The account with `code` deployed, as a contract has.
    pub fn with_code(self, code: Bytes) -> Self {
        Self {
            code: Some(code),
            ..self
        }
    }

    pub fn code_hash(&self) -> B256 {
        self.code.as_ref().map_or(KECCAK_EMPTY, keccak256)
    }

    fn trie_account(&self, storage_root: B256) -> TrieAccount {
        TrieAccount {
            nonce: self.nonce,
            balance: self.balance,
            storage_root,
            code_hash: self.code_hash(),
        }
    }

    fn from_bundle_account(
        address: Address,
        account: &BundleAccount,
        bundle: &BundleState,
    ) -> Option<Self> {
        let info = account.info.as_ref()?;
        if info.is_empty() {
            return None;
        }
        Some(Self {
            code: code_for(address, info, bundle),
            address,
            nonce: info.nonce,
            balance: info.balance,
            storage: account
                .storage
                .iter()
                .filter(|(_, slot)| !slot.present_value.is_zero())
                .map(|(key, slot)| (B256::from(*key), slot.present_value))
                .collect(),
        })
    }
}

fn code_for(address: Address, info: &AccountInfo, bundle: &BundleState) -> Option<Bytes> {
    if info.code_hash == KECCAK_EMPTY {
        return None;
    }
    let committed = |bytecode: &Bytecode| {
        let bytes = bytecode.original_bytes();
        (keccak256(&bytes) == info.code_hash).then_some(bytes)
    };
    Some(
        info.code
            .as_ref()
            .and_then(committed)
            .or_else(|| bundle.contracts.get(&info.code_hash).and_then(committed))
            .unwrap_or_else(|| {
                panic!(
                    "{address} commits code {} that the bundle does not carry",
                    info.code_hash
                )
            }),
    )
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

/// The accounts of `bundle`, for a fixture that holds more than the bundle does
/// — bootstrapped ArbOS state plus a funded EOA, say.
pub fn accounts_from_bundle(bundle: &BundleState) -> Vec<AccountFixture> {
    bundle
        .state
        .iter()
        .filter_map(|(address, account)| {
            AccountFixture::from_bundle_account(*address, account, bundle)
        })
        .collect()
}

impl StateFixture {
    pub fn from_bundle(bundle: &BundleState) -> Self {
        Self::build(accounts_from_bundle(bundle))
    }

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
            code_hash: account.map_or(KECCAK_EMPTY, AccountFixture::code_hash),
            nonce: account.map_or(0, |a| a.nonce),
            storage_hash: self.storage_root(address),
            account_proof: self.state.proof_for(keccak256(address)),
            storage_proof,
        }
    }

    pub fn record_all(&self, preimages: &mut Preimages) {
        for account in &self.accounts {
            let slots: Vec<B256> = account.storage.keys().copied().collect();
            record_proof_node_preimages(preimages, &self.eip1186_response(account.address, &slots));
            if let Some(code) = &account.code {
                record_preimage(
                    preimages,
                    PreimageType::Keccak256,
                    account.code_hash(),
                    code.to_vec(),
                );
            }
        }
    }

    fn account(&self, address: Address) -> Option<&AccountFixture> {
        self.accounts.iter().find(|a| a.address == address)
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    const CONTRACT: Address = Address::repeat_byte(0xcc);
    const EOA: Address = Address::repeat_byte(0xee);

    /// The leaf and the `eth_getProof` response a node would serve agree on
    /// the code hash, set or not.
    #[test]
    fn with_code_commits_its_hash_to_the_leaf_and_the_proof_response() {
        let code = Bytes::from_static(b"contract code");
        let code_hash = keccak256(&code);
        let fixture = StateFixture::build([
            AccountFixture::with_storage(CONTRACT, []).with_code(code),
            AccountFixture::with_storage(EOA, []),
        ]);

        assert_eq!(fixture.trie_account(CONTRACT).unwrap().code_hash, code_hash);
        assert_eq!(fixture.eip1186_response(CONTRACT, &[]).code_hash, code_hash);
        assert_eq!(fixture.trie_account(EOA).unwrap().code_hash, KECCAK_EMPTY);
        assert_eq!(fixture.eip1186_response(EOA, &[]).code_hash, KECCAK_EMPTY);
    }
}
