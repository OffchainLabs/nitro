// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
//! Reading the inbox accumulators back out of recorded preimages.
//!
//! The replay side of the walk recording exists for: block hash → header →
//! state root → Bridge account leaf → storage root → accumulator words, via
//! hash lookups into a [`PreimageResolver`] alone (Go `cmd/replay`'s
//! `getBlockHeaderByHash` followed by the storage reads).
//!
//! The header is the one preimage whose hash comes from outside the walk, so
//! its bytes are hashed before they are decoded. Everything below it is
//! content-addressed by construction.

use alloy_consensus::Header;
use alloy_primitives::{Address, B256, U256, keccak256};
use alloy_rlp::Decodable;
use alloy_trie::{EMPTY_ROOT_HASH, TrieAccount};
use arb_da_provider::PreimageType;

use crate::{
    preimage::{PreimageError, PreimageResolver},
    slots::{
        BRIDGE_DELAYED_INBOX_ACCS_LEN_SLOT, BRIDGE_SEQUENCER_INBOX_ACCS_LEN_SLOT,
        array_element_slot, slot_key, slot_value_to_u64,
    },
    trie::{TrieWalkError, resolve},
};

/// The preimages do not settle a read: an incomplete or malformed proof when
/// recording, an unreachable value in replay.
#[derive(Debug, PartialEq, Eq, thiserror::Error)]
pub enum StorageReadError {
    #[error("no header preimage for block {block_hash}: {source}")]
    HeaderUnresolved {
        block_hash: B256,
        source: PreimageError,
    },

    #[error("the bytes served for block {block_hash} hash to {computed}")]
    HeaderPreimageMismatch { block_hash: B256, computed: B256 },

    #[error("the header preimage for block {block_hash} is not a valid header: {message}")]
    MalformedHeader { block_hash: B256, message: String },

    #[error("cannot resolve account {address} under state root {state_root}: {source}")]
    AccountUnresolved {
        address: Address,
        state_root: B256,
        source: Box<TrieWalkError>,
    },

    #[error("cannot resolve {address} slot {slot} under storage root {storage_root}: {source}")]
    SlotUnresolved {
        address: Address,
        slot: B256,
        storage_root: B256,
        source: Box<TrieWalkError>,
    },

    #[error("account leaf for {address} is not a valid account: {message}")]
    MalformedAccountLeaf { address: Address, message: String },

    #[error("storage leaf for {address} slot {slot} is not a valid word: {message}")]
    MalformedStorageLeaf {
        address: Address,
        slot: B256,
        message: String,
    },
}

/// The storage root of `account` under `state_root`; the empty trie's root if
/// the account is proven absent.
pub fn storage_root_of<R: PreimageResolver + ?Sized>(
    resolver: &R,
    state_root: B256,
    account: Address,
) -> Result<B256, StorageReadError> {
    let leaf = resolve(resolver, state_root, keccak256(account)).map_err(|source| {
        StorageReadError::AccountUnresolved {
            address: account,
            state_root,
            source: Box::new(source),
        }
    })?;
    match leaf {
        Some(bytes) => Ok(TrieAccount::decode(&mut bytes.as_slice())
            .map_err(|err| StorageReadError::MalformedAccountLeaf {
                address: account,
                message: err.to_string(),
            })?
            .storage_root),
        None => Ok(EMPTY_ROOT_HASH),
    }
}

/// The word at `slot` under `storage_root`: `RLP(U256)` in the leaf, zero if
/// proven absent.
pub fn storage_word<R: PreimageResolver + ?Sized>(
    resolver: &R,
    account: Address,
    storage_root: B256,
    slot: B256,
) -> Result<U256, StorageReadError> {
    let leaf = resolve(resolver, storage_root, keccak256(slot)).map_err(|source| {
        StorageReadError::SlotUnresolved {
            address: account,
            slot,
            storage_root,
            source: Box::new(source),
        }
    })?;
    match leaf {
        Some(bytes) => U256::decode(&mut bytes.as_slice()).map_err(|err| {
            StorageReadError::MalformedStorageLeaf {
                address: account,
                slot,
                message: err.to_string(),
            }
        }),
        None => Ok(U256::ZERO),
    }
}

/// One accumulator access off the Bridge, as recorded and as read back.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct AccumulatorReads {
    /// `delayedInboxAccs.length` — how many delayed messages the bridge holds.
    pub delayed_count: u64,
    /// `sequencerInboxAccs.length` — how many batches have been posted.
    pub batch_count: u64,
    /// The delayed accumulators asked for, in the order they were requested.
    pub delayed_accs: Vec<B256>,
    /// The sequencer accumulators asked for, in the order they were requested.
    pub sequencer_accs: Vec<B256>,
}

/// Reads the Bridge's accumulators as of one block from preimages alone.
///
/// Open over `&preimages` natively, or a host-io resolver by value in the machine.
#[derive(Debug)]
pub struct AccumulatorReader<R> {
    resolver: R,
    header: Header,
    bridge: Address,
    storage_root: B256,
}

impl<R: PreimageResolver> AccumulatorReader<R> {
    /// Resolves the block's header and the Bridge's storage root, ready to read.
    pub fn open(resolver: R, block_hash: B256, bridge: Address) -> Result<Self, StorageReadError> {
        let bytes = resolver
            .resolve_typed_preimage(PreimageType::Keccak256, block_hash)
            .map_err(|source| StorageReadError::HeaderUnresolved { block_hash, source })?;
        // Hash what was served, before decoding it.
        let computed = keccak256(&bytes);
        if computed != block_hash {
            return Err(StorageReadError::HeaderPreimageMismatch {
                block_hash,
                computed,
            });
        }
        let header = Header::decode(&mut bytes.as_slice()).map_err(|err| {
            StorageReadError::MalformedHeader {
                block_hash,
                message: err.to_string(),
            }
        })?;
        let storage_root = storage_root_of(&resolver, header.state_root, bridge)?;
        Ok(Self {
            resolver,
            header,
            bridge,
            storage_root,
        })
    }

    /// The pinned block's header, as decoded from its preimage.
    pub fn header(&self) -> &Header {
        &self.header
    }

    pub fn state_root(&self) -> B256 {
        self.header.state_root
    }

    pub fn bridge(&self) -> Address {
        self.bridge
    }

    /// The Bridge's storage root, taken from its account leaf.
    pub fn storage_root(&self) -> B256 {
        self.storage_root
    }

    /// `delayedInboxAccs.length`.
    pub fn delayed_count(&self) -> Result<u64, StorageReadError> {
        self.word(slot_key(BRIDGE_DELAYED_INBOX_ACCS_LEN_SLOT))
            .map(slot_value_to_u64)
    }

    /// `sequencerInboxAccs.length`.
    pub fn batch_count(&self) -> Result<u64, StorageReadError> {
        self.word(slot_key(BRIDGE_SEQUENCER_INBOX_ACCS_LEN_SLOT))
            .map(slot_value_to_u64)
    }

    /// `delayedInboxAccs[index]`; zero past the end, if that exclusion was recorded.
    pub fn delayed_acc(&self, index: u64) -> Result<B256, StorageReadError> {
        self.word(array_element_slot(
            BRIDGE_DELAYED_INBOX_ACCS_LEN_SLOT,
            index,
        ))
    }

    /// `sequencerInboxAccs[index]`; zero past the end, if that exclusion was recorded.
    pub fn sequencer_acc(&self, index: u64) -> Result<B256, StorageReadError> {
        self.word(array_element_slot(
            BRIDGE_SEQUENCER_INBOX_ACCS_LEN_SLOT,
            index,
        ))
    }

    /// Both lengths and the requested elements, in the shape the recorder returns.
    pub fn read(
        &self,
        sequencer_indices: &[u64],
        delayed_indices: &[u64],
    ) -> Result<AccumulatorReads, StorageReadError> {
        Ok(AccumulatorReads {
            delayed_count: self.delayed_count()?,
            batch_count: self.batch_count()?,
            delayed_accs: delayed_indices
                .iter()
                .map(|i| self.delayed_acc(*i))
                .collect::<Result<_, _>>()?,
            sequencer_accs: sequencer_indices
                .iter()
                .map(|n| self.sequencer_acc(*n))
                .collect::<Result<_, _>>()?,
        })
    }

    fn word(&self, slot: B256) -> Result<B256, StorageReadError> {
        storage_word(&self.resolver, self.bridge, self.storage_root, slot).map(B256::from)
    }
}

#[cfg(test)]
mod tests {
    use alloy_trie::{KECCAK_EMPTY, Nibbles, nodes::LeafNode};
    use arb_da_provider::{Preimages, record_preimage};

    use super::*;
    use crate::{
        record::{record_header_preimage, verify_and_record_proof},
        test_utils::{
            BRIDGE, DELAYED_ACCS, MISSING, SEQUENCER_ACCS, StateFixture, assert_proven,
            bridge_fixture, header_at, keccak_bucket,
        },
    };

    /// Records the header and proofs for `slots` of `account` the honest way;
    /// returns the preimages and the block hash.
    fn record_slots(fixture: &StateFixture, account: Address, slots: &[B256]) -> (Preimages, B256) {
        let header = header_at(42, fixture.state_root());
        let mut preimages = Preimages::new();
        let block_hash = record_header_preimage(&mut preimages, &header).unwrap();
        let resp = fixture.eip1186_response(account, slots);
        verify_and_record_proof(&mut preimages, fixture.state_root(), account, slots, &resp)
            .unwrap();
        (preimages, block_hash)
    }

    /// The recorder's slot order.
    fn bridge_slots(sequencer: &[u64], delayed: &[u64]) -> Vec<B256> {
        let mut slots = vec![
            slot_key(BRIDGE_DELAYED_INBOX_ACCS_LEN_SLOT),
            slot_key(BRIDGE_SEQUENCER_INBOX_ACCS_LEN_SLOT),
        ];
        slots.extend(
            delayed
                .iter()
                .map(|i| array_element_slot(BRIDGE_DELAYED_INBOX_ACCS_LEN_SLOT, *i)),
        );
        slots.extend(
            sequencer
                .iter()
                .map(|n| array_element_slot(BRIDGE_SEQUENCER_INBOX_ACCS_LEN_SLOT, *n)),
        );
        slots
    }

    /// A one-leaf trie: the node is the root.
    fn leaf_node(hashed_key: B256, value: Vec<u8>) -> Vec<u8> {
        alloy_rlp::encode(LeafNode::new(Nibbles::unpack(hashed_key), value))
    }

    fn word(value: u64) -> B256 {
        B256::from(U256::from(value))
    }

    fn assert_word_proven(preimages: &Preimages, storage_root: B256, slot: B256, value: B256) {
        assert_proven(
            &keccak_bucket(preimages),
            storage_root,
            keccak256(slot),
            Some(alloy_rlp::encode(U256::from_be_bytes(value.0))),
        );
    }

    #[test]
    fn reads_the_counts_and_accumulators_the_fixture_holds() {
        let fixture = bridge_fixture();
        let (preimages, block_hash) = record_slots(&fixture, BRIDGE, &bridge_slots(&[0, 1], &[0]));

        let reader = AccumulatorReader::open(&preimages, block_hash, BRIDGE).unwrap();

        assert_eq!(reader.batch_count().unwrap(), SEQUENCER_ACCS.len() as u64);
        assert_eq!(reader.delayed_count().unwrap(), DELAYED_ACCS.len() as u64);
        assert_eq!(reader.sequencer_acc(0).unwrap(), word(SEQUENCER_ACCS[0]));
        assert_eq!(reader.sequencer_acc(1).unwrap(), word(SEQUENCER_ACCS[1]));
        assert_eq!(reader.delayed_acc(0).unwrap(), word(DELAYED_ACCS[0]));

        // Independent oracle, against the fixture's root rather than the reader's.
        let storage_root = fixture.storage_root(BRIDGE);
        for (slot, value) in [
            (
                slot_key(BRIDGE_SEQUENCER_INBOX_ACCS_LEN_SLOT),
                word(SEQUENCER_ACCS.len() as u64),
            ),
            (
                slot_key(BRIDGE_DELAYED_INBOX_ACCS_LEN_SLOT),
                word(DELAYED_ACCS.len() as u64),
            ),
            (
                array_element_slot(BRIDGE_SEQUENCER_INBOX_ACCS_LEN_SLOT, 0),
                reader.sequencer_acc(0).unwrap(),
            ),
            (
                array_element_slot(BRIDGE_DELAYED_INBOX_ACCS_LEN_SLOT, 0),
                reader.delayed_acc(0).unwrap(),
            ),
        ] {
            assert_word_proven(&preimages, storage_root, slot, value);
        }
    }

    #[test]
    fn read_returns_the_requested_indices_in_request_order() {
        let fixture = bridge_fixture();
        let (preimages, block_hash) = record_slots(&fixture, BRIDGE, &bridge_slots(&[1, 0], &[0]));

        let reads = AccumulatorReader::open(&preimages, block_hash, BRIDGE)
            .unwrap()
            .read(&[1, 0], &[0])
            .unwrap();

        assert_eq!(
            reads,
            AccumulatorReads {
                delayed_count: DELAYED_ACCS.len() as u64,
                batch_count: SEQUENCER_ACCS.len() as u64,
                delayed_accs: vec![word(DELAYED_ACCS[0])],
                sequencer_accs: vec![word(SEQUENCER_ACCS[1]), word(SEQUENCER_ACCS[0])],
            }
        );
    }

    #[test]
    fn an_index_past_the_end_reads_zero_from_its_exclusion_proof() {
        let fixture = bridge_fixture();
        let past_seq = SEQUENCER_ACCS.len() as u64;
        let past_delayed = DELAYED_ACCS.len() as u64;
        let (preimages, block_hash) = record_slots(
            &fixture,
            BRIDGE,
            &bridge_slots(&[past_seq], &[past_delayed]),
        );

        let reader = AccumulatorReader::open(&preimages, block_hash, BRIDGE).unwrap();

        assert_eq!(reader.sequencer_acc(past_seq).unwrap(), B256::ZERO);
        assert_eq!(reader.delayed_acc(past_delayed).unwrap(), B256::ZERO);
        let nodes = keccak_bucket(&preimages);
        let storage_root = fixture.storage_root(BRIDGE);
        assert_proven(
            &nodes,
            storage_root,
            keccak256(array_element_slot(
                BRIDGE_SEQUENCER_INBOX_ACCS_LEN_SLOT,
                past_seq,
            )),
            None,
        );
        assert_proven(
            &nodes,
            storage_root,
            keccak256(array_element_slot(
                BRIDGE_DELAYED_INBOX_ACCS_LEN_SLOT,
                past_delayed,
            )),
            None,
        );
    }

    #[test]
    fn an_absent_bridge_reads_as_empty_arrays() {
        let fixture = bridge_fixture();
        let (preimages, block_hash) = record_slots(&fixture, MISSING, &bridge_slots(&[0], &[0]));

        let reader = AccumulatorReader::open(&preimages, block_hash, MISSING).unwrap();

        assert_eq!(reader.storage_root(), EMPTY_ROOT_HASH);
        assert_eq!(reader.batch_count().unwrap(), 0);
        assert_eq!(reader.delayed_count().unwrap(), 0);
        assert_eq!(reader.sequencer_acc(0).unwrap(), B256::ZERO);
        assert_eq!(reader.delayed_acc(0).unwrap(), B256::ZERO);
    }

    /// A bare keccak bucket works as well as the typed map.
    #[test]
    fn the_reader_accepts_a_flat_keccak_map() {
        let fixture = bridge_fixture();
        let (preimages, block_hash) = record_slots(&fixture, BRIDGE, &bridge_slots(&[], &[]));
        let bucket = keccak_bucket(&preimages);

        let reader = AccumulatorReader::open(&bucket, block_hash, BRIDGE).unwrap();

        assert_eq!(reader.batch_count().unwrap(), SEQUENCER_ACCS.len() as u64);
        assert_eq!(reader.state_root(), fixture.state_root());
    }

    #[test]
    fn a_missing_header_preimage_is_reported_not_guessed() {
        let block_hash = B256::repeat_byte(0x42);

        let err = AccumulatorReader::open(&Preimages::new(), block_hash, BRIDGE).unwrap_err();

        assert!(matches!(
            err,
            StorageReadError::HeaderUnresolved { block_hash: h, .. } if h == block_hash
        ));
    }

    /// A perfectly valid header — just not the block's — must be refused.
    #[test]
    fn a_header_filed_under_another_blocks_hash_is_refused() {
        let fixture = bridge_fixture();
        let (mut preimages, block_hash) = record_slots(&fixture, BRIDGE, &bridge_slots(&[], &[]));
        let other = header_at(43, B256::repeat_byte(0x33));
        preimages
            .get_mut(&PreimageType::Keccak256)
            .unwrap()
            .insert(block_hash, alloy_rlp::encode(&other.inner));

        let err = AccumulatorReader::open(&preimages, block_hash, BRIDGE).unwrap_err();

        assert!(matches!(
            err,
            StorageReadError::HeaderPreimageMismatch { block_hash: h, computed }
                if h == block_hash && computed == other.hash
        ));
    }

    /// Hash checked before decode: garbage is a mismatch, never a panic.
    #[test]
    fn garbage_under_the_block_hash_is_a_hash_mismatch_not_a_decode_error() {
        let block_hash = B256::repeat_byte(0x42);
        let mut preimages = Preimages::new();
        record_preimage(
            &mut preimages,
            PreimageType::Keccak256,
            block_hash,
            vec![0xff; 7],
        );

        let err = AccumulatorReader::open(&preimages, block_hash, BRIDGE).unwrap_err();

        assert!(matches!(
            err,
            StorageReadError::HeaderPreimageMismatch { .. }
        ));
    }

    #[test]
    fn bytes_that_hash_to_the_block_hash_but_are_not_a_header_are_malformed() {
        let garbage = vec![0xc0]; // an empty list
        let block_hash = keccak256(&garbage);
        let mut preimages = Preimages::new();
        record_preimage(&mut preimages, PreimageType::Keccak256, block_hash, garbage);

        let err = AccumulatorReader::open(&preimages, block_hash, BRIDGE).unwrap_err();

        assert!(matches!(
            err,
            StorageReadError::MalformedHeader { block_hash: h, .. } if h == block_hash
        ));
    }

    /// A node the replay cannot reach is an error, never a zero.
    #[test]
    fn a_missing_storage_node_is_an_error_not_a_zero() {
        let fixture = bridge_fixture();
        let (mut preimages, block_hash) = record_slots(&fixture, BRIDGE, &bridge_slots(&[0], &[]));
        let storage_root = fixture.storage_root(BRIDGE);
        assert!(
            preimages
                .get_mut(&PreimageType::Keccak256)
                .unwrap()
                .remove(&storage_root)
                .is_some(),
            "the storage trie's root node was recorded"
        );

        // The account proof is intact, so the reader opens ...
        let reader = AccumulatorReader::open(&preimages, block_hash, BRIDGE).unwrap();
        // ... but nothing under the storage root can be settled.
        for result in [
            reader.batch_count().map(|_| ()),
            reader.sequencer_acc(0).map(|_| ()),
        ] {
            assert!(matches!(
                result,
                Err(StorageReadError::SlotUnresolved { storage_root: r, .. }) if r == storage_root
            ));
        }
    }

    #[test]
    fn a_missing_account_node_is_an_error_not_a_missing_account() {
        let fixture = bridge_fixture();
        let (mut preimages, block_hash) = record_slots(&fixture, BRIDGE, &bridge_slots(&[], &[]));
        assert!(
            preimages
                .get_mut(&PreimageType::Keccak256)
                .unwrap()
                .remove(&fixture.state_root())
                .is_some(),
            "the state trie's root node was recorded"
        );

        let err = AccumulatorReader::open(&preimages, block_hash, BRIDGE).unwrap_err();

        assert!(matches!(
            err,
            StorageReadError::AccountUnresolved { address, state_root, .. }
                if address == BRIDGE && state_root == fixture.state_root()
        ));
    }

    /// Hand-built one-leaf tries: the answer can come only from the decoded leaf.
    fn preimages_with_state_leaf(state_leaf: Vec<u8>) -> (Preimages, B256) {
        let state_root = keccak256(&state_leaf);
        let mut preimages = Preimages::new();
        let block_hash =
            record_header_preimage(&mut preimages, &header_at(42, state_root)).unwrap();
        record_preimage(
            &mut preimages,
            PreimageType::Keccak256,
            state_root,
            state_leaf,
        );
        (preimages, block_hash)
    }

    #[test]
    fn a_malformed_account_leaf_is_an_error() {
        // An empty list is not an account.
        let (preimages, block_hash) =
            preimages_with_state_leaf(leaf_node(keccak256(BRIDGE), vec![0xc0]));

        let err = AccumulatorReader::open(&preimages, block_hash, BRIDGE).unwrap_err();

        assert!(matches!(
            err,
            StorageReadError::MalformedAccountLeaf { address, .. } if address == BRIDGE
        ));
    }

    fn preimages_with_storage_leaf(storage_leaf: Vec<u8>) -> (Preimages, B256) {
        let account = TrieAccount {
            nonce: 1,
            balance: U256::ZERO,
            storage_root: keccak256(&storage_leaf),
            code_hash: KECCAK_EMPTY,
        };
        let (mut preimages, block_hash) =
            preimages_with_state_leaf(leaf_node(keccak256(BRIDGE), alloy_rlp::encode(account)));
        record_preimage(
            &mut preimages,
            PreimageType::Keccak256,
            account.storage_root,
            storage_leaf,
        );
        (preimages, block_hash)
    }

    #[test]
    fn a_malformed_storage_leaf_is_an_error() {
        let length_slot = slot_key(BRIDGE_SEQUENCER_INBOX_ACCS_LEN_SLOT);
        // A list is not a word.
        let (preimages, block_hash) =
            preimages_with_storage_leaf(leaf_node(keccak256(length_slot), vec![0xc0]));

        let reader = AccumulatorReader::open(&preimages, block_hash, BRIDGE).unwrap();
        let err = reader.batch_count().unwrap_err();

        assert!(matches!(
            err,
            StorageReadError::MalformedStorageLeaf { slot, .. } if slot == length_slot
        ));
    }

    /// No fixture root in play: 9 is reachable only through the account leaf's
    /// storage root.
    #[test]
    fn the_storage_root_is_the_one_in_the_account_leaf() {
        let length_slot = slot_key(BRIDGE_SEQUENCER_INBOX_ACCS_LEN_SLOT);
        let (preimages, block_hash) = preimages_with_storage_leaf(leaf_node(
            keccak256(length_slot),
            alloy_rlp::encode(U256::from(9)),
        ));

        let reader = AccumulatorReader::open(&preimages, block_hash, BRIDGE).unwrap();

        assert_eq!(reader.batch_count().unwrap(), 9);
    }
}
