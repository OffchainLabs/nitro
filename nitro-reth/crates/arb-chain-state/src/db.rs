// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
//! The database itself: a pinned state root, and every read a walk from it.

use std::collections::HashMap;

use alloy_primitives::{Address, B256, Bytes, U256};
use mel0_chain_storage::{
    PreimageResolver, PreimageType, resolve_header, storage_root_of, storage_word, trie_account_of,
};
use revm::{
    Database,
    primitives::KECCAK_EMPTY,
    state::{AccountInfo, Bytecode},
};

use crate::error::BlockStateError;

/// A revm `Database` over the preimages of one block's state.
///
/// Opened on the last executed block's hash, it serves that block's state:
/// the execution of the next block reads from here and writes into revm's
/// cache above. Nothing is written back; the database is discarded with the
/// block.
#[derive(Debug)]
pub struct BlockStateDb<R> {
    resolver: R,
    state_root: B256,
    last_number: u64,
    /// Block hashes walking back from the last block: `ancestors[i]` is the
    /// hash of block `last_number - i`. Grown on demand by `block_hash`.
    ancestors: Vec<B256>,
    /// Storage roots already walked to, so a second slot of the same account
    /// skips the state-trie walk. Sound for the life of the database because
    /// the state root never changes.
    storage_roots: HashMap<Address, B256>,
}

impl<R: PreimageResolver> BlockStateDb<R> {
    /// Resolves the last block's header and pins its state root.
    pub fn open(resolver: R, last_block_hash: B256) -> Result<Self, BlockStateError> {
        let last = resolve_header(&resolver, last_block_hash)?;
        Ok(Self {
            resolver,
            state_root: last.state_root,
            last_number: last.number,
            ancestors: vec![last_block_hash],
            storage_roots: HashMap::new(),
        })
    }

    /// The state root every read is walked from.
    pub fn state_root(&self) -> B256 {
        self.state_root
    }

    /// The number of the block whose state this is.
    pub fn last_block_number(&self) -> u64 {
        self.last_number
    }

    pub fn resolver(&self) -> &R {
        &self.resolver
    }

    /// `address`'s storage root, walked once and remembered.
    fn storage_root(&mut self, address: Address) -> Result<B256, BlockStateError> {
        if let Some(root) = self.storage_roots.get(&address) {
            return Ok(*root);
        }
        let root = storage_root_of(&self.resolver, self.state_root, address)?;
        self.storage_roots.insert(address, root);
        Ok(root)
    }
}

impl<R: PreimageResolver> Database for BlockStateDb<R> {
    type Error = BlockStateError;

    /// The account leaf, without its code: revm asks for that by hash.
    fn basic(&mut self, address: Address) -> Result<Option<AccountInfo>, Self::Error> {
        let leaf = trie_account_of(&self.resolver, self.state_root, address)?;
        Ok(leaf.map(|account| AccountInfo {
            balance: account.balance,
            nonce: account.nonce,
            code_hash: account.code_hash,
            code: None,
            account_id: None,
        }))
    }

    /// Code is stored by its keccak, so this is a single oracle lookup. Empty
    /// code is never recorded: every account without code shares the hash.
    fn code_by_hash(&mut self, code_hash: B256) -> Result<Bytecode, Self::Error> {
        if code_hash == KECCAK_EMPTY {
            return Ok(Bytecode::new());
        }
        let code = self
            .resolver
            .resolve_typed_preimage(PreimageType::Keccak256, code_hash)
            .map_err(|source| BlockStateError::CodeUnresolved { code_hash, source })?;
        Ok(Bytecode::new_raw(Bytes::from(code)))
    }

    /// The word at `index`, zero when the slot or the whole account is proven
    /// absent.
    fn storage(&mut self, address: Address, index: U256) -> Result<U256, Self::Error> {
        let storage_root = self.storage_root(address)?;
        Ok(storage_word(
            &self.resolver,
            address,
            storage_root,
            B256::from(index),
        )?)
    }

    fn block_hash(&mut self, _number: u64) -> Result<B256, Self::Error> {
        todo!("Task 6")
    }
}

#[cfg(test)]
mod tests {
    use alloy_primitives::{B256, Bytes, U256, keccak256};
    use mel0_chain_storage::{
        PreimageError, PreimageType, Preimages, StorageReadError, record_preimage,
    };
    use revm::{Database, primitives::KECCAK_EMPTY};

    use super::*;
    use crate::test_support::*;

    #[test]
    fn open_pins_the_last_headers_state_root_and_number() {
        let (preimages, last) = recorded(9);
        let db = BlockStateDb::open(preimages, last).expect("last header is recorded");
        assert_eq!(db.state_root(), fixture().state_root());
        assert_eq!(db.last_block_number(), 9);
    }

    #[test]
    fn open_fails_when_the_last_header_is_not_recorded() {
        let missing = B256::repeat_byte(0x11);
        let err = BlockStateDb::open(Preimages::default(), missing).unwrap_err();
        assert_eq!(
            err,
            BlockStateError::Read(StorageReadError::HeaderUnresolved {
                block_hash: missing,
                source: PreimageError::NotFound {
                    preimage_type: PreimageType::Keccak256,
                    hash: missing,
                },
            })
        );
    }

    #[test]
    fn basic_returns_the_account_leaf_without_code() {
        let (preimages, last) = recorded(9);
        let mut db = BlockStateDb::open(preimages, last).unwrap();
        let alice = db.basic(ALICE).unwrap().expect("alice is in the trie");
        assert_eq!(alice.balance, U256::from(ALICE_BALANCE));
        assert_eq!(alice.nonce, ALICE_NONCE);
        assert_eq!(alice.code_hash, KECCAK_EMPTY);
        assert_eq!(alice.code, None, "code is fetched separately by hash");
        assert_eq!(alice.account_id, None);
    }

    #[test]
    fn basic_returns_none_for_a_proven_absent_account() {
        let (preimages, last) = recorded(9);
        let mut db = BlockStateDb::open(preimages, last).unwrap();
        assert_eq!(db.basic(NOBODY).unwrap(), None);
    }

    #[test]
    fn basic_fails_when_the_walk_runs_out_of_nodes() {
        let fixture = fixture();
        let mut preimages = Preimages::default();
        // Only Bob's proof is recorded; Alice's path leaves the recorded set.
        record_reads(&mut preimages, &fixture, &[(BOB, &[])]);
        let last = file_header(&mut preimages, 9, B256::ZERO, fixture.state_root());
        let mut db = BlockStateDb::open(preimages, last).unwrap();
        assert!(matches!(
            db.basic(ALICE),
            Err(BlockStateError::Read(StorageReadError::AccountUnresolved { address, .. })) if address == ALICE
        ));
    }

    #[test]
    fn storage_returns_the_recorded_word() {
        let (preimages, last) = recorded(9);
        let mut db = BlockStateDb::open(preimages, last).unwrap();
        assert_eq!(
            db.storage(ALICE, SLOT_1.into()).unwrap(),
            U256::from(SLOT_1_VALUE)
        );
        assert_eq!(
            db.storage(ALICE, SLOT_2.into()).unwrap(),
            U256::from(SLOT_2_VALUE)
        );
    }

    #[test]
    fn storage_returns_zero_for_a_proven_absent_slot() {
        let (preimages, last) = recorded(9);
        let mut db = BlockStateDb::open(preimages, last).unwrap();
        assert_eq!(db.storage(ALICE, SLOT_EMPTY.into()).unwrap(), U256::ZERO);
    }

    #[test]
    fn storage_returns_zero_for_an_account_with_no_storage() {
        let (preimages, last) = recorded(9);
        let mut db = BlockStateDb::open(preimages, last).unwrap();
        assert_eq!(db.storage(BOB, SLOT_1.into()).unwrap(), U256::ZERO);
    }

    #[test]
    fn storage_returns_zero_for_a_proven_absent_account() {
        let (preimages, last) = recorded(9);
        let mut db = BlockStateDb::open(preimages, last).unwrap();
        assert_eq!(db.storage(NOBODY, SLOT_1.into()).unwrap(), U256::ZERO);
    }

    #[test]
    fn storage_walks_the_state_trie_once_per_account() {
        let (preimages, last) = recorded(9);
        let resolver = CountingResolver::new(&preimages);
        let mut db = BlockStateDb::open(resolver, last).unwrap();

        db.storage(ALICE, SLOT_1.into()).unwrap();
        let after_first = db.resolver().calls.get();
        db.storage(ALICE, SLOT_2.into()).unwrap();
        let after_second = db.resolver().calls.get();

        // The state-trie walk is at least the root plus one leaf. The second
        // read pays only for the storage-trie walk, which for a two-leaf trie
        // is at most a root branch and a leaf.
        let second_read_cost = after_second - after_first;
        assert!(
            second_read_cost <= 2,
            "second read resolved {second_read_cost} nodes"
        );
        assert!(
            after_first > second_read_cost,
            "first read should have walked the state trie too"
        );
    }

    #[test]
    fn code_by_hash_returns_the_recorded_bytes() {
        let (mut preimages, last) = recorded(9);
        let code = vec![0x60, 0x00, 0x60, 0x00, 0xf3]; // PUSH1 0 PUSH1 0 RETURN
        let code_hash = keccak256(&code);
        record_preimage(
            &mut preimages,
            PreimageType::Keccak256,
            code_hash,
            code.clone(),
        );
        let mut db = BlockStateDb::open(preimages, last).unwrap();
        assert_eq!(
            db.code_by_hash(code_hash).unwrap().original_bytes(),
            Bytes::from(code)
        );
    }

    #[test]
    fn code_by_hash_serves_empty_code_without_resolving() {
        let (preimages, last) = recorded(9);
        let resolver = CountingResolver::new(&preimages);
        let mut db = BlockStateDb::open(resolver, last).unwrap();
        let before = db.resolver().calls.get();
        assert_eq!(db.code_by_hash(KECCAK_EMPTY).unwrap(), Bytecode::new());
        assert_eq!(db.resolver().calls.get(), before);
    }

    #[test]
    fn code_by_hash_fails_when_the_code_is_not_recorded() {
        let (preimages, last) = recorded(9);
        let mut db = BlockStateDb::open(preimages, last).unwrap();
        let unknown = B256::repeat_byte(0x42);
        assert_eq!(
            db.code_by_hash(unknown).unwrap_err(),
            BlockStateError::CodeUnresolved {
                code_hash: unknown,
                source: PreimageError::NotFound {
                    preimage_type: PreimageType::Keccak256,
                    hash: unknown,
                },
            }
        );
    }
}
