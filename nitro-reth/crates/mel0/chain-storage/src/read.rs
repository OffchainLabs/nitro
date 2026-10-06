// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
//! Reading the inbox accumulators back out of recorded preimages.
//!
//! Block hash → header → state root → Bridge account leaf → storage root →
//! accumulator words, by hash lookups into a [`PreimageResolver`] alone.
//! Mirrors Go `cmd/replay`'s `getBlockHeaderByHash` and the reads after it.
//!
//! The header's hash is the one that comes from outside the walk, so its bytes
//! are hashed before decoding; everything below is content-addressed.

use std::collections::BTreeMap;

use alloy_consensus::Header;
use alloy_primitives::{Address, B256, U256, keccak256};
use alloy_trie::{EMPTY_ROOT_HASH, TrieAccount};
use arb_da_provider::PreimageType;

use crate::{
    messages::{self, MessageReadError},
    preimage::{PreimageError, PreimageResolver},
    slots::{
        BRIDGE_DELAYED_INBOX_ACCS_LEN_SLOT, BRIDGE_SEQUENCER_INBOX_ACCS_LEN_SLOT,
        array_element_slot, slot, slot_to_u64,
    },
    trie::{TrieWalkError, read_trie_value},
};

/// The preimages do not settle a read: an incomplete or malformed proof.
#[derive(Debug, PartialEq, Eq, thiserror::Error)]
pub enum StorageReadError {
    #[error("no header preimage for block {block_hash}: {source}")]
    HeaderUnresolved {
        block_hash: B256,
        source: PreimageError,
    },

    #[error("the bytes served for block {block_hash} hash to {computed}")]
    HeaderPreimageMismatch { block_hash: B256, computed: B256 },

    #[error("the header preimage for block {block_hash} is not a valid header: {source}")]
    MalformedHeader {
        block_hash: B256,
        #[source]
        source: alloy_rlp::Error,
    },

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

    #[error("account leaf for {address} is not a valid account: {source}")]
    MalformedAccountLeaf {
        address: Address,
        #[source]
        source: alloy_rlp::Error,
    },

    #[error("storage leaf for {address} slot {slot} is not a valid word: {source}")]
    MalformedStorageLeaf {
        address: Address,
        slot: B256,
        #[source]
        source: alloy_rlp::Error,
    },
}

/// The header whose hash is `block_hash`, hashed before it is decoded.
pub fn resolve_header<R: PreimageResolver>(
    resolver: &R,
    block_hash: B256,
) -> Result<Header, StorageReadError> {
    let bytes = resolver
        .resolve_typed_preimage(PreimageType::Keccak256, block_hash)
        .map_err(|source| StorageReadError::HeaderUnresolved { block_hash, source })?;
    let computed = keccak256(&bytes);
    if computed != block_hash {
        return Err(StorageReadError::HeaderPreimageMismatch {
            block_hash,
            computed,
        });
    }
    alloy_rlp::decode_exact::<Header>(&bytes).map_err(|err| StorageReadError::MalformedHeader {
        block_hash,
        source: err,
    })
}

/// `account`'s leaf under `state_root`; `None` if proven absent.
pub fn trie_account_of<R: PreimageResolver>(
    resolver: &R,
    state_root: B256,
    account: Address,
) -> Result<Option<TrieAccount>, StorageReadError> {
    let leaf = read_trie_value(resolver, state_root, keccak256(account)).map_err(|source| {
        StorageReadError::AccountUnresolved {
            address: account,
            state_root,
            source: Box::new(source),
        }
    })?;
    leaf.map(|bytes| {
        alloy_rlp::decode_exact::<TrieAccount>(&bytes).map_err(|err| {
            StorageReadError::MalformedAccountLeaf {
                address: account,
                source: err,
            }
        })
    })
    .transpose()
}

/// `account`'s storage root under `state_root`; the empty root if absent.
pub fn storage_root_of<R: PreimageResolver>(
    resolver: &R,
    state_root: B256,
    account: Address,
) -> Result<B256, StorageReadError> {
    let leaf = read_trie_value(resolver, state_root, keccak256(account)).map_err(|source| {
        StorageReadError::AccountUnresolved {
            address: account,
            state_root,
            source: Box::new(source),
        }
    })?;
    match leaf {
        Some(bytes) => Ok(alloy_rlp::decode_exact::<TrieAccount>(&bytes)
            .map_err(|err| StorageReadError::MalformedAccountLeaf {
                address: account,
                source: err,
            })?
            .storage_root),
        None => Ok(EMPTY_ROOT_HASH),
    }
}

/// The word at `slot` under `storage_root`; zero if proven absent.
pub fn storage_word<R: PreimageResolver>(
    resolver: &R,
    account: Address,
    storage_root: B256,
    slot: B256,
) -> Result<U256, StorageReadError> {
    let leaf = read_trie_value(resolver, storage_root, keccak256(slot)).map_err(|source| {
        StorageReadError::SlotUnresolved {
            address: account,
            slot,
            storage_root,
            source: Box::new(source),
        }
    })?;
    match leaf {
        Some(bytes) => alloy_rlp::decode_exact::<U256>(&bytes).map_err(|err| {
            StorageReadError::MalformedStorageLeaf {
                address: account,
                slot,
                source: err,
            }
        }),
        None => Ok(U256::ZERO),
    }
}

/// The accumulator elements to read, by array index. Both lengths are always
/// read, so an empty request still reads them.
#[derive(Debug, Clone, Copy, Default, PartialEq, Eq)]
pub struct AccumulatorRequest<'a> {
    /// Indices into `delayedInboxAccs`.
    pub delayed: &'a [u64],
    /// Indices into `sequencerInboxAccs`.
    pub sequencer: &'a [u64],
}

impl AccumulatorRequest<'_> {
    /// Every Bridge slot the request touches: both lengths, then the delayed
    /// elements, then the sequencer elements. A recording of exactly these is
    /// what [`AccumulatorReader::read`] needs to answer the same request.
    pub fn slots(&self) -> Vec<B256> {
        let mut slots = Vec::with_capacity(2 + self.delayed.len() + self.sequencer.len());
        slots.push(slot(BRIDGE_DELAYED_INBOX_ACCS_LEN_SLOT));
        slots.push(slot(BRIDGE_SEQUENCER_INBOX_ACCS_LEN_SLOT));
        slots.extend(
            self.delayed
                .iter()
                .map(|i| array_element_slot(BRIDGE_DELAYED_INBOX_ACCS_LEN_SLOT, *i)),
        );
        slots.extend(
            self.sequencer
                .iter()
                .map(|i| array_element_slot(BRIDGE_SEQUENCER_INBOX_ACCS_LEN_SLOT, *i)),
        );
        slots
    }
}

/// One accumulator access off the Bridge, as recorded and as read back.
///
/// The accumulators are keyed by array index, so a consumer looks up the index
/// it wants rather than tracking where it sat in the request. A duplicated
/// index collapses, and the order the request happened to use is not carried.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct AccumulatorReads {
    /// `delayedInboxAccs.length`.
    pub delayed_count: u64,
    /// `sequencerInboxAccs.length`.
    pub batch_count: u64,
    /// `delayedInboxAccs[index]` for each index asked for.
    pub delayed_accs: BTreeMap<u64, B256>,
    /// `sequencerInboxAccs[index]` for each index asked for.
    pub sequencer_accs: BTreeMap<u64, B256>,
}

/// Reads the Bridge's accumulators as of one block, from preimages alone.
///
/// Open over `&preimages` natively, or a host-io resolver in the machine.
#[derive(Debug)]
pub struct AccumulatorReader<R> {
    resolver: R,
    header: Header,
    bridge: Address,
    storage_root: B256,
}

impl<R: PreimageResolver> AccumulatorReader<R> {
    /// Resolves the header and the Bridge's storage root, ready to read.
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
        let header = alloy_rlp::decode_exact::<Header>(&bytes).map_err(|err| {
            StorageReadError::MalformedHeader {
                block_hash,
                source: err,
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

    /// The pinned block's header.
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
        self.word(slot(BRIDGE_DELAYED_INBOX_ACCS_LEN_SLOT))
            .map(slot_to_u64)
    }

    /// `sequencerInboxAccs.length`.
    pub fn batch_count(&self) -> Result<u64, StorageReadError> {
        self.word(slot(BRIDGE_SEQUENCER_INBOX_ACCS_LEN_SLOT))
            .map(slot_to_u64)
    }

    /// `delayedInboxAccs[index]`; zero past the end, given its exclusion proof.
    pub fn delayed_acc(&self, index: u64) -> Result<B256, StorageReadError> {
        self.word(array_element_slot(
            BRIDGE_DELAYED_INBOX_ACCS_LEN_SLOT,
            index,
        ))
    }

    /// `sequencerInboxAccs[index]`; zero past the end, given its exclusion proof.
    pub fn sequencer_acc(&self, index: u64) -> Result<B256, StorageReadError> {
        self.word(array_element_slot(
            BRIDGE_SEQUENCER_INBOX_ACCS_LEN_SLOT,
            index,
        ))
    }

    /// Batch `index`'s posted bytes, as `readInboxMessage` serves them.
    pub fn sequencer_message(&self, index: u64) -> Result<Vec<u8>, MessageReadError> {
        messages::sequencer_message(&self.resolver, index, self.sequencer_acc(index)?)
    }

    /// Delayed message `index`'s bytes, as `readDelayedInboxMessage` serves them.
    pub fn delayed_message(&self, index: u64) -> Result<Vec<u8>, MessageReadError> {
        messages::delayed_message(&self.resolver, index, self.delayed_acc(index)?)
    }

    /// Both lengths and the requested elements, as the recorder returns them.
    pub fn read(
        &self,
        request: AccumulatorRequest<'_>,
    ) -> Result<AccumulatorReads, StorageReadError> {
        Ok(AccumulatorReads {
            delayed_count: self.delayed_count()?,
            batch_count: self.batch_count()?,
            delayed_accs: request
                .delayed
                .iter()
                .map(|i| Ok((*i, self.delayed_acc(*i)?)))
                .collect::<Result<_, _>>()?,
            sequencer_accs: request
                .sequencer
                .iter()
                .map(|n| Ok((*n, self.sequencer_acc(*n)?)))
                .collect::<Result<_, _>>()?,
        })
    }

    fn word(&self, slot: B256) -> Result<B256, StorageReadError> {
        storage_word(&self.resolver, self.bridge, self.storage_root, slot).map(B256::from)
    }
}

#[cfg(test)]
mod tests {
    use alloy_trie::KECCAK_EMPTY;
    use arb_da_provider::{Preimages, record_preimage};

    use super::*;
    use crate::{
        TrieWalkError,
        test_utils::{
            BRIDGE, DELAYED_ACCS, MISSING, SEQUENCER_ACCS, StateFixture, assert_proven,
            assert_slot_proven, bridge_fixture, header_at, keccak_bucket, leaf_trie,
            record_header_preimage, record_proof_node_preimages, word,
        },
    };

    /// The oracle a recording of `slots` leaves behind, and its block hash.
    fn record_slots(fixture: &StateFixture, account: Address, slots: &[B256]) -> (Preimages, B256) {
        let mut preimages = Preimages::new();
        let block_hash =
            record_header_preimage(&mut preimages, &header_at(42, fixture.state_root()));
        record_proof_node_preimages(&mut preimages, &fixture.eip1186_response(account, slots));
        (preimages, block_hash)
    }

    #[test]
    fn reads_the_counts_and_accumulators_the_fixture_holds() {
        let fixture = bridge_fixture();
        // Derived, so growing either fixture array is covered rather than
        // silently adding entries nothing reads back.
        let delayed: Vec<u64> = (0..DELAYED_ACCS.len() as u64).collect();
        let sequencer: Vec<u64> = (0..SEQUENCER_ACCS.len() as u64).collect();
        let request = AccumulatorRequest {
            delayed: &delayed,
            sequencer: &sequencer,
        };
        let (preimages, block_hash) = record_slots(&fixture, BRIDGE, &request.slots());

        let reader = AccumulatorReader::open(&preimages, block_hash, BRIDGE).unwrap();

        assert_eq!(reader.batch_count().unwrap(), SEQUENCER_ACCS.len() as u64);
        assert_eq!(reader.delayed_count().unwrap(), DELAYED_ACCS.len() as u64);
        for (i, acc) in SEQUENCER_ACCS.iter().enumerate() {
            assert_eq!(reader.sequencer_acc(i as u64).unwrap(), word(*acc));
        }
        for (i, acc) in DELAYED_ACCS.iter().enumerate() {
            assert_eq!(reader.delayed_acc(i as u64).unwrap(), word(*acc));
        }

        // Independent oracle, against the fixture's root not the reader's.
        let nodes = keccak_bucket(&preimages);
        let storage_root = fixture.storage_root(BRIDGE);
        assert_slot_proven(
            &nodes,
            storage_root,
            slot(BRIDGE_SEQUENCER_INBOX_ACCS_LEN_SLOT),
            Some(U256::from(SEQUENCER_ACCS.len())),
        );
        assert_slot_proven(
            &nodes,
            storage_root,
            slot(BRIDGE_DELAYED_INBOX_ACCS_LEN_SLOT),
            Some(U256::from(DELAYED_ACCS.len())),
        );
        for (i, acc) in SEQUENCER_ACCS.iter().enumerate() {
            let element = array_element_slot(BRIDGE_SEQUENCER_INBOX_ACCS_LEN_SLOT, i as u64);
            assert_slot_proven(&nodes, storage_root, element, Some(U256::from(*acc)));
        }
        for (i, acc) in DELAYED_ACCS.iter().enumerate() {
            let element = array_element_slot(BRIDGE_DELAYED_INBOX_ACCS_LEN_SLOT, i as u64);
            assert_slot_proven(&nodes, storage_root, element, Some(U256::from(*acc)));
        }
    }

    #[test]
    fn request_slots_are_the_lengths_then_delayed_then_sequencer_elements() {
        let request = AccumulatorRequest {
            delayed: &[3],
            sequencer: &[5, 4],
        };

        assert_eq!(
            request.slots(),
            vec![
                slot(BRIDGE_DELAYED_INBOX_ACCS_LEN_SLOT),
                slot(BRIDGE_SEQUENCER_INBOX_ACCS_LEN_SLOT),
                array_element_slot(BRIDGE_DELAYED_INBOX_ACCS_LEN_SLOT, 3),
                array_element_slot(BRIDGE_SEQUENCER_INBOX_ACCS_LEN_SLOT, 5),
                array_element_slot(BRIDGE_SEQUENCER_INBOX_ACCS_LEN_SLOT, 4),
            ]
        );
    }

    /// Requested back to front, so the map is keyed by index rather than
    /// carrying wherever an index happened to sit in the request.
    #[test]
    fn read_keys_by_index_whatever_order_was_requested() {
        let fixture = bridge_fixture();
        let delayed: Vec<u64> = (0..DELAYED_ACCS.len() as u64).rev().collect();
        let sequencer: Vec<u64> = (0..SEQUENCER_ACCS.len() as u64).rev().collect();
        let request = AccumulatorRequest {
            delayed: &delayed,
            sequencer: &sequencer,
        };
        let (preimages, block_hash) = record_slots(&fixture, BRIDGE, &request.slots());

        let reads = AccumulatorReader::open(&preimages, block_hash, BRIDGE)
            .unwrap()
            .read(request)
            .unwrap();

        assert_eq!(
            reads,
            AccumulatorReads {
                delayed_count: DELAYED_ACCS.len() as u64,
                batch_count: SEQUENCER_ACCS.len() as u64,
                delayed_accs: DELAYED_ACCS
                    .iter()
                    .enumerate()
                    .map(|(i, a)| (i as u64, word(*a)))
                    .collect(),
                sequencer_accs: SEQUENCER_ACCS
                    .iter()
                    .enumerate()
                    .map(|(i, a)| (i as u64, word(*a)))
                    .collect(),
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
            &AccumulatorRequest {
                delayed: &[past_delayed],
                sequencer: &[past_seq],
            }
            .slots(),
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
        let (preimages, block_hash) = record_slots(
            &fixture,
            MISSING,
            &AccumulatorRequest {
                delayed: &[0],
                sequencer: &[0],
            }
            .slots(),
        );

        let reader = AccumulatorReader::open(&preimages, block_hash, MISSING).unwrap();

        assert_eq!(reader.storage_root(), EMPTY_ROOT_HASH);
        assert_eq!(reader.batch_count().unwrap(), 0);
        assert_eq!(reader.delayed_count().unwrap(), 0);
        assert_eq!(reader.sequencer_acc(0).unwrap(), B256::ZERO);
        assert_eq!(reader.delayed_acc(0).unwrap(), B256::ZERO);
    }

    #[test]
    fn the_reader_accepts_a_flat_keccak_map() {
        let fixture = bridge_fixture();
        let (preimages, block_hash) =
            record_slots(&fixture, BRIDGE, &AccumulatorRequest::default().slots());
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
        let (mut preimages, block_hash) =
            record_slots(&fixture, BRIDGE, &AccumulatorRequest::default().slots());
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

    #[test]
    fn a_missing_storage_node_is_an_error_not_a_zero() {
        let fixture = bridge_fixture();
        let (mut preimages, block_hash) = record_slots(
            &fixture,
            BRIDGE,
            &AccumulatorRequest {
                delayed: &[],
                sequencer: &[0],
            }
            .slots(),
        );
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
                &result,
                Err(StorageReadError::SlotUnresolved { storage_root: r, source, .. })
                    if *r == storage_root
                        && **source == TrieWalkError::MissingNode { hash: storage_root }
            ));
        }
    }

    #[test]
    fn a_missing_account_node_is_an_error_not_a_missing_account() {
        let fixture = bridge_fixture();
        let (mut preimages, block_hash) =
            record_slots(&fixture, BRIDGE, &AccumulatorRequest::default().slots());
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
            &err,
            StorageReadError::AccountUnresolved { address, state_root, source }
                if *address == BRIDGE
                    && *state_root == fixture.state_root()
                    && **source == TrieWalkError::MissingNode { hash: fixture.state_root() }
        ));
    }

    /// The node half of a one-leaf trie; the wrappers below hash it again.
    fn leaf_trie_node_of(hashed_key: B256, value: Vec<u8>) -> Vec<u8> {
        leaf_trie(hashed_key, value).1
    }

    /// One-leaf tries: the answer can only come from the decoded leaf.
    fn preimages_with_state_leaf(state_leaf: Vec<u8>) -> (Preimages, B256) {
        let state_root = keccak256(&state_leaf);
        let mut preimages = Preimages::new();
        let block_hash = record_header_preimage(&mut preimages, &header_at(42, state_root));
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
            preimages_with_state_leaf(leaf_trie_node_of(keccak256(BRIDGE), vec![0xc0]));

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
        let (mut preimages, block_hash) = preimages_with_state_leaf(leaf_trie_node_of(
            keccak256(BRIDGE),
            alloy_rlp::encode(account),
        ));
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
        let length_slot = slot(BRIDGE_SEQUENCER_INBOX_ACCS_LEN_SLOT);
        // A list is not a word.
        let (preimages, block_hash) =
            preimages_with_storage_leaf(leaf_trie_node_of(keccak256(length_slot), vec![0xc0]));

        let reader = AccumulatorReader::open(&preimages, block_hash, BRIDGE).unwrap();
        let err = reader.batch_count().unwrap_err();

        assert!(matches!(
            err,
            StorageReadError::MalformedStorageLeaf { slot, .. } if slot == length_slot
        ));
    }

    /// These strings reach logs through `ProofError::Read`, and every other
    /// error test matches the variant only, so a garbled message would pass.
    #[test]
    fn every_storage_read_error_reads_as_intended() {
        let hash = B256::repeat_byte(0x11);
        let root = B256::repeat_byte(0x22);
        let slot_key = B256::repeat_byte(0x33);
        let missing = || TrieWalkError::MissingNode { hash };
        let missing_text = missing().to_string();

        let cases = [
            (
                StorageReadError::HeaderUnresolved {
                    block_hash: hash,
                    source: PreimageError::NotFound {
                        preimage_type: PreimageType::Keccak256,
                        hash,
                    },
                },
                format!(
                    "no header preimage for block {hash}: no Keccak256 preimage recorded for {hash}"
                ),
            ),
            (
                StorageReadError::HeaderPreimageMismatch {
                    block_hash: hash,
                    computed: root,
                },
                format!("the bytes served for block {hash} hash to {root}"),
            ),
            (
                StorageReadError::MalformedHeader {
                    block_hash: hash,
                    source: alloy_rlp::Error::InputTooShort,
                },
                format!(
                    "the header preimage for block {hash} is not a valid header: input too short"
                ),
            ),
            (
                StorageReadError::AccountUnresolved {
                    address: BRIDGE,
                    state_root: root,
                    source: Box::new(missing()),
                },
                format!("cannot resolve account {BRIDGE} under state root {root}: {missing_text}"),
            ),
            (
                StorageReadError::SlotUnresolved {
                    address: BRIDGE,
                    slot: slot_key,
                    storage_root: root,
                    source: Box::new(missing()),
                },
                format!(
                    "cannot resolve {BRIDGE} slot {slot_key} under storage root {root}: {missing_text}"
                ),
            ),
            (
                StorageReadError::MalformedAccountLeaf {
                    address: BRIDGE,
                    source: alloy_rlp::Error::UnexpectedString,
                },
                format!("account leaf for {BRIDGE} is not a valid account: unexpected string"),
            ),
            (
                StorageReadError::MalformedStorageLeaf {
                    address: BRIDGE,
                    slot: slot_key,
                    source: alloy_rlp::Error::UnexpectedList,
                },
                format!(
                    "storage leaf for {BRIDGE} slot {slot_key} is not a valid word: unexpected list"
                ),
            ),
        ];

        for (err, want) in cases {
            assert_eq!(err.to_string(), want);
        }
    }

    /// Trailing bytes after a valid word are a place two replay implementations
    /// could disagree, so the decode consumes the leaf exactly.
    #[test]
    fn a_storage_leaf_with_trailing_bytes_is_rejected() {
        let length_slot = slot(BRIDGE_SEQUENCER_INBOX_ACCS_LEN_SLOT);
        let mut value = alloy_rlp::encode(U256::from(5));
        value.push(0xff);
        let (preimages, block_hash) =
            preimages_with_storage_leaf(leaf_trie_node_of(keccak256(length_slot), value));

        let reader = AccumulatorReader::open(&preimages, block_hash, BRIDGE).unwrap();

        assert!(matches!(
            reader.batch_count().unwrap_err(),
            StorageReadError::MalformedStorageLeaf { slot, .. } if slot == length_slot
        ));
    }

    /// No fixture root in play: 9 is reachable only via the account leaf.
    #[test]
    fn the_storage_root_is_the_one_in_the_account_leaf() {
        let length_slot = slot(BRIDGE_SEQUENCER_INBOX_ACCS_LEN_SLOT);
        let (preimages, block_hash) = preimages_with_storage_leaf(leaf_trie_node_of(
            keccak256(length_slot),
            alloy_rlp::encode(U256::from(9)),
        ));

        let reader = AccumulatorReader::open(&preimages, block_hash, BRIDGE).unwrap();

        assert_eq!(reader.batch_count().unwrap(), 9);
    }
}
