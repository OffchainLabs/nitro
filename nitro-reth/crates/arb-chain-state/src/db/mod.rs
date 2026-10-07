// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
//! The database itself: a pinned state root, and every read a walk from it.

mod error;
#[cfg(test)]
pub(crate) mod fixture;

use alloy_consensus::Header;
use alloy_primitives::{Address, B256, Bytes, U256};
use alloy_trie::{EMPTY_ROOT_HASH, TrieAccount};
pub use error::BlockStateError;
use revm::{
    Database,
    primitives::{AddressMap, BLOCK_HASH_HISTORY, KECCAK_EMPTY, StorageKey, StorageValue},
    state::{AccountInfo, Bytecode},
};

use crate::{
    PreimageResolver, PreimageType, StorageReadError, resolve_header, storage_root_of,
    storage_word, trie_account_of,
};

/// A revm `Database` over one block's state, walked from preimages.
///
/// Opened on the last executed block's hash. The next block reads from here
/// and writes into revm's cache above; nothing is written back.
#[derive(Debug)]
pub struct BlockStateDb<R> {
    resolver: R,
    /// The last block's header, whose state root every read walks from.
    last_header: Header,
    /// Block hashes walking back from the last block: `ancestors[i]` is the
    /// hash of block `last_header.number - i`. Grown on demand by `block_hash`.
    ancestors: Vec<B256>,
    /// Storage roots already walked to, so a second slot of the same account
    /// skips the state-trie walk. The state root never changes, so nothing
    /// invalidates.
    storage_roots: AddressMap<B256>,
}

impl<R: PreimageResolver> BlockStateDb<R> {
    /// Resolves the last block's header and pins its state root.
    ///
    /// Only the header is resolved: an account missing from the preimages
    /// fails the first read that needs it, not the open.
    pub fn open(mut resolver: R, last_block_hash: B256) -> Result<Self, StorageReadError> {
        let last_header = resolve_header(&mut resolver, last_block_hash)?;
        Ok(Self {
            resolver,
            last_header,
            ancestors: vec![last_block_hash],
            storage_roots: AddressMap::default(),
        })
    }

    /// The header of the block whose state this is.
    pub fn header(&self) -> &Header {
        &self.last_header
    }

    /// The state root every read is walked from.
    pub fn state_root(&self) -> B256 {
        self.last_header.state_root
    }

    /// The number of the block whose state this is.
    pub fn last_block_number(&self) -> u64 {
        self.last_header.number
    }

    /// The oracle every read goes through.
    pub fn resolver(&self) -> &R {
        &self.resolver
    }

    /// The oracle, for a caller that drives it between reads.
    pub fn resolver_mut(&mut self) -> &mut R {
        &mut self.resolver
    }

    /// Gives the oracle back, so a stateful one outlives the block.
    pub fn into_resolver(self) -> R {
        self.resolver
    }

    /// `address`'s account leaf; `None` if the state proves it absent.
    ///
    /// The plain-types twin of [`Database::basic`], for readers that are not
    /// revm. Remembers the storage root the leaf names.
    pub fn account(&mut self, address: Address) -> Result<Option<TrieAccount>, StorageReadError> {
        let leaf = trie_account_of(&mut self.resolver, self.last_header.state_root, address)?;
        self.storage_roots.insert(
            address,
            leaf.as_ref()
                .map_or(EMPTY_ROOT_HASH, |account| account.storage_root),
        );
        Ok(leaf)
    }

    /// `address`'s storage root, walked once and remembered; the empty root
    /// if the account is absent.
    pub fn storage_root(&mut self, address: Address) -> Result<B256, StorageReadError> {
        if let Some(root) = self.storage_roots.get(&address) {
            return Ok(*root);
        }
        let root = storage_root_of(&mut self.resolver, self.last_header.state_root, address)?;
        self.storage_roots.insert(address, root);
        Ok(root)
    }

    /// The word at `slot`, zero when the slot or the whole account is proven
    /// absent. The plain-types twin of [`Database::storage`].
    pub fn storage_at(&mut self, address: Address, slot: B256) -> Result<U256, StorageReadError> {
        let storage_root = self.storage_root(address)?;
        storage_word(&mut self.resolver, address, storage_root, slot)
    }
}

impl<R: PreimageResolver> Database for BlockStateDb<R> {
    type Error = BlockStateError;

    /// The account leaf, without its code: revm asks for that by hash.
    fn basic(&mut self, address: Address) -> Result<Option<AccountInfo>, Self::Error> {
        // `account` keeps the storage root the leaf names, so `storage` skips
        // the state-trie walk revm would otherwise trigger right after `basic`.
        Ok(self.account(address)?.map(|account| AccountInfo {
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
        Bytecode::new_raw_checked(Bytes::from(code)).map_err(|err| BlockStateError::MalformedCode {
            code_hash,
            message: err.to_string(),
        })
    }

    /// The word at `index`, zero when the slot or the whole account is proven
    /// absent.
    fn storage(
        &mut self,
        address: Address,
        index: StorageKey,
    ) -> Result<StorageValue, Self::Error> {
        Ok(self.storage_at(address, B256::from(index))?)
    }

    /// Ancestor hashes, by following `parentHash` back from the last block.
    ///
    /// Lazy and remembered: `number` costs `last_number - number` header
    /// preimages the first time and none after. The executor's pre-execution
    /// step asks for the whole 255-block window, and the wasm host traps on a
    /// missing header, so a recording must hold every header in that window.
    fn block_hash(&mut self, number: u64) -> Result<B256, Self::Error> {
        let last_number = self.last_header.number;
        let Some(steps) = last_number.checked_sub(number) else {
            return Err(BlockStateError::NotAnAncestor {
                number,
                last_number,
            });
        };
        if steps >= BLOCK_HASH_HISTORY {
            return Err(BlockStateError::BeyondHistory {
                number,
                last_number,
            });
        }
        let steps = steps as usize;
        while self.ancestors.len() <= steps {
            let oldest_known = *self
                .ancestors
                .last()
                .expect("open seeds the last block's hash");
            let header = resolve_header(&mut self.resolver, oldest_known)?;
            self.ancestors.push(header.parent_hash);
        }
        Ok(self.ancestors[steps])
    }
}

#[cfg(test)]
mod tests {
    use alloy_primitives::{B256, Bytes, U256, keccak256};
    use revm::{
        Database,
        primitives::{KECCAK_EMPTY, StorageValue},
    };

    use super::*;
    use crate::{
        PreimageType, Preimages, StorageReadError,
        db::fixture::*,
        record_preimage,
        test_utils::{CountingResolver, file_header},
    };

    /// MEL reads more than the state root off the pinned header, so the
    /// database keeps the whole of it.
    #[test]
    fn open_keeps_the_header_it_pinned() {
        let (preimages, last) = recorded(9);
        let db = BlockStateDb::open(preimages, last).unwrap();
        assert_eq!(db.header().hash_slow(), last);
        assert_eq!(db.header().number, 9);
        assert_eq!(db.header().state_root, db.state_root());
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
            StorageValue::from(SLOT_1_VALUE)
        );
        assert_eq!(
            db.storage(ALICE, SLOT_2.into()).unwrap(),
            StorageValue::from(SLOT_2_VALUE)
        );
    }

    #[test]
    fn storage_returns_zero_for_a_proven_absent_slot() {
        let (preimages, last) = recorded(9);
        let mut db = BlockStateDb::open(preimages, last).unwrap();
        assert_eq!(db.storage(ALICE, SLOT_EMPTY.into()).unwrap(), U256::ZERO);
    }

    /// revm always asks `basic` before an account's storage, and the account
    /// leaf it walks to carries the storage root, so the first storage read
    /// must not walk the state trie a second time.
    #[test]
    fn basic_remembers_the_storage_root_so_storage_skips_the_state_trie() {
        let (preimages, last) = recorded(9);
        // The storage-trie walk alone, measured where the root is already known.
        let probe = CountingResolver::new(preimages.clone());
        let mut probe_db = BlockStateDb::open(probe, last).unwrap();
        probe_db.storage(ALICE, SLOT_1.into()).unwrap();
        let before = probe_db.resolver().calls;
        probe_db.storage(ALICE, SLOT_2.into()).unwrap();
        let storage_walk = probe_db.resolver().calls - before;

        let resolver = CountingResolver::new(preimages.clone());
        let mut db = BlockStateDb::open(resolver, last).unwrap();
        db.basic(ALICE).unwrap();
        let before = db.resolver().calls;
        db.storage(ALICE, SLOT_1.into()).unwrap();
        assert_eq!(
            db.resolver().calls - before,
            storage_walk,
            "storage after basic should walk only the storage trie"
        );
    }

    /// The inherent reads answer exactly what the `Database` ones do, in the
    /// types MEL's slot arithmetic uses.
    #[test]
    fn the_plain_reads_agree_with_the_database_reads() {
        let (preimages, last) = recorded(9);
        let fixture = fixture();
        let mut db = BlockStateDb::open(preimages, last).unwrap();

        assert_eq!(db.account(ALICE).unwrap(), fixture.trie_account(ALICE));
        assert_eq!(db.account(NOBODY).unwrap(), None);
        assert_eq!(db.storage_root(ALICE).unwrap(), fixture.storage_root(ALICE));
        assert_eq!(db.storage_root(NOBODY).unwrap(), EMPTY_ROOT_HASH);
        for slot in [SLOT_1, SLOT_2, SLOT_EMPTY] {
            assert_eq!(
                db.storage_at(ALICE, slot).unwrap(),
                db.storage(ALICE, slot.into()).unwrap()
            );
        }
        assert_eq!(
            db.storage_at(ALICE, SLOT_1).unwrap(),
            U256::from(SLOT_1_VALUE)
        );
        assert_eq!(db.storage_at(NOBODY, SLOT_1).unwrap(), U256::ZERO);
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

    /// A replay runner reads the block through the database, then keeps
    /// using the same oracle: the resolver must come back out with its state.
    #[test]
    fn the_resolver_comes_back_out_with_its_state() {
        let (preimages, last) = recorded(9);
        let mut db = BlockStateDb::open(CountingResolver::new(preimages), last).unwrap();
        db.basic(ALICE).unwrap();
        let read = db.resolver().calls;
        assert!(read > 0, "the read went through the resolver");

        // Lent out between reads, it is still the database's oracle.
        db.resolver_mut()
            .resolve_typed_preimage(PreimageType::Keccak256, last)
            .unwrap();
        assert_eq!(db.resolver().calls, read + 1);

        let mut resolver = db.into_resolver();
        assert_eq!(resolver.calls, read + 1, "taken back with its state");
        let header = resolver
            .resolve_typed_preimage(PreimageType::Keccak256, last)
            .unwrap();
        assert_eq!(keccak256(&header), last);
        assert_eq!(resolver.calls, read + 2);
    }

    #[test]
    fn code_by_hash_serves_empty_code_without_resolving() {
        let (preimages, last) = recorded(9);
        let resolver = CountingResolver::new(preimages.clone());
        let mut db = BlockStateDb::open(resolver, last).unwrap();
        let before = db.resolver().calls;
        assert_eq!(db.code_by_hash(KECCAK_EMPTY).unwrap(), Bytecode::new());
        assert_eq!(db.resolver().calls, before);
    }

    #[test]
    fn code_by_hash_rejects_code_it_cannot_decode_instead_of_panicking() {
        let (mut preimages, last) = recorded(9);
        // The EIP-7702 delegation magic with the wrong length: revm's raw
        // constructor would panic on it.
        let code = vec![0xef, 0x01, 0x00, 0xaa];
        let code_hash = keccak256(&code);
        record_preimage(&mut preimages, PreimageType::Keccak256, code_hash, code);
        let mut db = BlockStateDb::open(preimages, last).unwrap();
        assert!(matches!(
            db.code_by_hash(code_hash),
            Err(BlockStateError::MalformedCode { code_hash: hash, .. }) if hash == code_hash
        ));
    }

    /// A three-header chain: 7 <- 8 <- 9, with 9 the last block.
    fn recorded_chain() -> (Preimages, [B256; 3]) {
        let fixture = fixture();
        let mut preimages = Preimages::default();
        let root = fixture.state_root();
        let h7 = file_header(&mut preimages, 7, B256::repeat_byte(0x66), root);
        let h8 = file_header(&mut preimages, 8, h7, root);
        let h9 = file_header(&mut preimages, 9, h8, root);
        (preimages, [h7, h8, h9])
    }

    #[test]
    fn block_hash_walks_parent_hashes_back_to_the_requested_block() {
        let (preimages, [h7, h8, h9]) = recorded_chain();
        let mut db = BlockStateDb::open(preimages, h9).unwrap();
        assert_eq!(db.block_hash(7).unwrap(), h7);
        assert_eq!(db.block_hash(8).unwrap(), h8);
    }

    #[test]
    fn block_hash_resolves_each_header_at_most_once() {
        let (preimages, [_, _, h9]) = recorded_chain();
        let resolver = CountingResolver::new(preimages.clone());
        let mut db = BlockStateDb::open(resolver, h9).unwrap();
        let before = db.resolver().calls;
        db.block_hash(7).unwrap();
        assert_eq!(
            db.resolver().calls,
            before + 2,
            "headers 9 and 8 give hashes 8 and 7"
        );
        db.block_hash(8).unwrap();
        db.block_hash(7).unwrap();
        assert_eq!(
            db.resolver().calls,
            before + 2,
            "served from the walked chain"
        );
    }

    #[test]
    fn block_hash_beyond_the_recorded_chain_fails() {
        let (preimages, [_, _, h9]) = recorded_chain();
        let mut db = BlockStateDb::open(preimages, h9).unwrap();
        // Block 6's hash is header 7's parent hash, which is recorded; block
        // 5's needs header 6, which no one recorded.
        assert!(matches!(
            db.block_hash(5),
            Err(BlockStateError::Read(
                StorageReadError::HeaderUnresolved { .. }
            ))
        ));
    }

    #[test]
    fn block_hash_serves_the_whole_blockhash_window_and_nothing_older() {
        // Headers 45..=300 recorded, 300 the last block, so the executing
        // block is 301 and BLOCKHASH reaches back exactly to 45.
        let fixture = fixture();
        let mut preimages = Preimages::default();
        let root = fixture.state_root();
        let mut parent = B256::repeat_byte(0x66);
        let mut hash_of_45 = B256::ZERO;
        for number in 45..=300u64 {
            parent = file_header(&mut preimages, number, parent, root);
            if number == 45 {
                hash_of_45 = parent;
            }
        }
        let last = parent;
        let resolver = CountingResolver::new(preimages.clone());
        let mut db = BlockStateDb::open(resolver, last).unwrap();

        assert_eq!(db.block_hash(45).unwrap(), hash_of_45);
        let walked = db.resolver().calls;
        // Block 44's hash is in header 45, but it is outside the window.
        assert_eq!(
            db.block_hash(44).unwrap_err(),
            BlockStateError::BeyondHistory {
                number: 44,
                last_number: 300
            }
        );
        assert_eq!(db.resolver().calls, walked, "rejected before walking");
    }
}
