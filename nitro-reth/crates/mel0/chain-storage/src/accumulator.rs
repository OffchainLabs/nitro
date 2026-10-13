// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
//! Reading the inbox accumulators back out of recorded preimages.
//!
//! Block hash → header → state root → Bridge account leaf → storage root →
//! accumulator words, every step a hash lookup through `arb-chain-state`'s
//! [`BlockStateDb`].

use std::collections::BTreeMap;

use alloy_consensus::Header;
use alloy_primitives::{Address, B256};
use arb_chain_state::{BlockStateDb, PreimageResolver, StorageReadError};

use crate::{
    messages::{self, MessageReadError},
    slots::{
        BRIDGE_DELAYED_INBOX_ACCS_LEN_SLOT, BRIDGE_SEQUENCER_INBOX_ACCS_LEN_SLOT,
        array_element_slot, slot, slot_to_u64,
    },
};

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
/// Open over `&mut preimages` natively, or a host-io resolver in the machine.
#[derive(Debug)]
pub struct AccumulatorReader<R> {
    db: BlockStateDb<R>,
    bridge: Address,
    storage_root: B256,
}

impl<R: PreimageResolver> AccumulatorReader<R> {
    /// Resolves the header and the Bridge's storage root, ready to read.
    pub fn open(resolver: R, block_hash: B256, bridge: Address) -> Result<Self, StorageReadError> {
        Self::from_db(BlockStateDb::open(resolver, block_hash)?, bridge)
    }

    /// Reads the Bridge out of a database already open on the block, so
    /// other reads of that block share its oracle and walked roots.
    ///
    /// The Bridge's account is walked here rather than on the first read, so
    /// a recording without its account proof fails to open.
    pub fn from_db(mut db: BlockStateDb<R>, bridge: Address) -> Result<Self, StorageReadError> {
        let storage_root = db.storage_root(bridge)?;
        Ok(Self {
            db,
            bridge,
            storage_root,
        })
    }

    /// Gives the database back, the inverse of [`from_db`](Self::from_db),
    /// so its oracle and walked roots outlive the accumulator reads.
    pub fn into_db(self) -> BlockStateDb<R> {
        self.db
    }

    /// The pinned block's header.
    pub fn header(&self) -> &Header {
        self.db.header()
    }

    pub fn state_root(&self) -> B256 {
        self.db.state_root()
    }

    pub fn bridge(&self) -> Address {
        self.bridge
    }

    /// The Bridge's storage root, taken from its account leaf.
    pub fn storage_root(&self) -> B256 {
        self.storage_root
    }

    /// `delayedInboxAccs.length`.
    pub fn delayed_count(&mut self) -> Result<u64, StorageReadError> {
        self.word(slot(BRIDGE_DELAYED_INBOX_ACCS_LEN_SLOT))
            .map(slot_to_u64)
    }

    /// `sequencerInboxAccs.length`.
    pub fn batch_count(&mut self) -> Result<u64, StorageReadError> {
        self.word(slot(BRIDGE_SEQUENCER_INBOX_ACCS_LEN_SLOT))
            .map(slot_to_u64)
    }

    /// `delayedInboxAccs[index]`; zero past the end, given its exclusion proof.
    pub fn delayed_acc(&mut self, index: u64) -> Result<B256, StorageReadError> {
        self.word(array_element_slot(
            BRIDGE_DELAYED_INBOX_ACCS_LEN_SLOT,
            index,
        ))
    }

    /// `sequencerInboxAccs[index]`; zero past the end, given its exclusion proof.
    pub fn sequencer_acc(&mut self, index: u64) -> Result<B256, StorageReadError> {
        self.word(array_element_slot(
            BRIDGE_SEQUENCER_INBOX_ACCS_LEN_SLOT,
            index,
        ))
    }

    /// Batch `index`'s posted bytes, as `wavmio.ReadInboxMessage` serves them.
    pub fn sequencer_message(&mut self, index: u64) -> Result<Vec<u8>, MessageReadError> {
        let acc = self.sequencer_acc(index)?;
        messages::sequencer_message(self.db.resolver_mut(), index, acc)
    }

    /// Delayed message `index`'s bytes, as `wavmio.ReadDelayedInboxMessage` serves them.
    pub fn delayed_message(&mut self, index: u64) -> Result<Vec<u8>, MessageReadError> {
        let acc = self.delayed_acc(index)?;
        messages::delayed_message(self.db.resolver_mut(), index, acc)
    }

    /// Both lengths and the requested elements, as the recorder returns them.
    pub fn read(
        &mut self,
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

    fn word(&mut self, slot: B256) -> Result<B256, StorageReadError> {
        self.db.storage_at(self.bridge, slot).map(B256::from)
    }
}

#[cfg(test)]
mod tests {
    use alloy_primitives::{U256, keccak256};
    use alloy_trie::{EMPTY_ROOT_HASH, KECCAK_EMPTY, TrieAccount};
    use arb_chain_state::{PreimageType, Preimages, TrieWalkError, record_preimage};

    use super::*;
    use crate::{
        slots::MEL_CONFIG_BRIDGE_SLOT,
        test_utils::{
            BRIDGE, DELAYED_ACCS, MEL_CONFIG, MISSING, SEQUENCER_ACCS, StateFixture, assert_proven,
            assert_slot_proven, bridge_fixture, config_fixture, header_at, keccak_bucket,
            leaf_trie, record_header_preimage, record_proof_node_preimages, sample_inbox, word,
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
        let (mut preimages, block_hash) = record_slots(&fixture, BRIDGE, &request.slots());

        let mut reader = AccumulatorReader::open(&mut preimages, block_hash, BRIDGE).unwrap();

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

    /// Starting from the config address alone lands on the same Bridge, and
    /// reads the same accumulators, as being handed the Bridge directly.
    #[test]
    fn opening_via_the_config_reads_the_bridge_it_names() {
        let fixture = config_fixture();
        let request = AccumulatorRequest {
            delayed: &[0],
            sequencer: &[0, 1],
        };
        let (mut preimages, block_hash) = record_slots(&fixture, BRIDGE, &request.slots());
        record_proof_node_preimages(
            &mut preimages,
            &fixture.eip1186_response(MEL_CONFIG, &[slot(MEL_CONFIG_BRIDGE_SLOT)]),
        );

        let mut via_config =
            AccumulatorReader::open_via_config(&mut preimages, block_hash, MEL_CONFIG).unwrap();
        let (bridge, storage_root) = (via_config.bridge(), via_config.storage_root());
        let reads = via_config.read(request).unwrap();
        let mut direct = AccumulatorReader::open(&mut preimages, block_hash, BRIDGE).unwrap();

        assert_eq!(bridge, BRIDGE);
        assert_eq!(storage_root, direct.storage_root());
        assert_eq!(reads, direct.read(request).unwrap());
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
        let (mut preimages, block_hash) = record_slots(&fixture, BRIDGE, &request.slots());

        let reads = AccumulatorReader::open(&mut preimages, block_hash, BRIDGE)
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
        let (mut preimages, block_hash) = record_slots(
            &fixture,
            BRIDGE,
            &AccumulatorRequest {
                delayed: &[past_delayed],
                sequencer: &[past_seq],
            }
            .slots(),
        );

        let mut reader = AccumulatorReader::open(&mut preimages, block_hash, BRIDGE).unwrap();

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
        let (mut preimages, block_hash) = record_slots(
            &fixture,
            MISSING,
            &AccumulatorRequest {
                delayed: &[0],
                sequencer: &[0],
            }
            .slots(),
        );

        let mut reader = AccumulatorReader::open(&mut preimages, block_hash, MISSING).unwrap();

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
        let mut bucket = keccak_bucket(&preimages);

        let mut reader = AccumulatorReader::open(&mut bucket, block_hash, BRIDGE).unwrap();

        assert_eq!(reader.batch_count().unwrap(), SEQUENCER_ACCS.len() as u64);
        assert_eq!(reader.state_root(), fixture.state_root());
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
        let mut reader = AccumulatorReader::open(&mut preimages, block_hash, BRIDGE).unwrap();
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

        let err = AccumulatorReader::open(&mut preimages, block_hash, BRIDGE).unwrap_err();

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
        let (mut preimages, block_hash) =
            preimages_with_state_leaf(leaf_trie_node_of(keccak256(BRIDGE), vec![0xc0]));

        let err = AccumulatorReader::open(&mut preimages, block_hash, BRIDGE).unwrap_err();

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
        let (mut preimages, block_hash) =
            preimages_with_storage_leaf(leaf_trie_node_of(keccak256(length_slot), vec![0xc0]));

        let mut reader = AccumulatorReader::open(&mut preimages, block_hash, BRIDGE).unwrap();
        let err = reader.batch_count().unwrap_err();

        assert!(matches!(
            err,
            StorageReadError::MalformedStorageLeaf { slot, .. } if slot == length_slot
        ));
    }

    /// Trailing bytes after a valid word are a place two replay implementations
    /// could disagree, so the decode consumes the leaf exactly.
    #[test]
    fn a_storage_leaf_with_trailing_bytes_is_rejected() {
        let length_slot = slot(BRIDGE_SEQUENCER_INBOX_ACCS_LEN_SLOT);
        let mut value = alloy_rlp::encode(U256::from(5));
        value.push(0xff);
        let (mut preimages, block_hash) =
            preimages_with_storage_leaf(leaf_trie_node_of(keccak256(length_slot), value));

        let mut reader = AccumulatorReader::open(&mut preimages, block_hash, BRIDGE).unwrap();

        assert!(matches!(
            reader.batch_count().unwrap_err(),
            StorageReadError::MalformedStorageLeaf { slot, .. } if slot == length_slot
        ));
    }

    /// No fixture root in play: 9 is reachable only via the account leaf.
    #[test]
    fn the_storage_root_is_the_one_in_the_account_leaf() {
        let length_slot = slot(BRIDGE_SEQUENCER_INBOX_ACCS_LEN_SLOT);
        let (mut preimages, block_hash) = preimages_with_storage_leaf(leaf_trie_node_of(
            keccak256(length_slot),
            alloy_rlp::encode(U256::from(9)),
        ));

        let mut reader = AccumulatorReader::open(&mut preimages, block_hash, BRIDGE).unwrap();

        assert_eq!(reader.batch_count().unwrap(), 9);
    }

    #[test]
    fn reads_every_batch_and_delayed_message_back() {
        let inbox = sample_inbox();
        let (mut preimages, block_hash) = inbox.record();
        let mut reader = AccumulatorReader::open(&mut preimages, block_hash, BRIDGE).unwrap();

        for (n, batch) in inbox.batches.iter().enumerate() {
            assert_eq!(&reader.sequencer_message(n as u64).unwrap(), batch);
        }
        for (i, msg) in inbox.delayed_messages.iter().enumerate() {
            assert_eq!(&reader.delayed_message(i as u64).unwrap(), msg);
        }
    }

    /// Past the end, the exclusion proof reads zero, and no message is there.
    #[test]
    fn a_message_past_the_end_is_not_found() {
        let inbox = sample_inbox();
        let (mut preimages, block_hash) = inbox.record();
        let mut reader = AccumulatorReader::open(&mut preimages, block_hash, BRIDGE).unwrap();
        let batches = inbox.batches.len() as u64;
        let delayed = inbox.delayed_messages.len() as u64;

        assert_eq!(
            reader.sequencer_message(batches).unwrap_err(),
            MessageReadError::BatchNotFound { index: batches }
        );
        assert_eq!(
            reader.delayed_message(delayed).unwrap_err(),
            MessageReadError::DelayedMessageNotFound { index: delayed }
        );
    }

    /// Only a proven absence is a missing message.
    #[test]
    fn a_message_under_an_unprovable_accumulator_is_a_storage_error() {
        let (mut preimages, block_hash) = sample_inbox().record();
        let storage_root = AccumulatorReader::open(&mut preimages, block_hash, BRIDGE)
            .unwrap()
            .storage_root();
        let bucket = preimages.get_mut(&PreimageType::Keccak256).unwrap();
        assert!(bucket.remove(&storage_root).is_some());
        let mut reader = AccumulatorReader::open(&mut preimages, block_hash, BRIDGE).unwrap();

        assert!(matches!(
            reader.sequencer_message(0),
            Err(MessageReadError::Storage(
                StorageReadError::SlotUnresolved { .. }
            ))
        ));
        assert!(matches!(
            reader.delayed_message(0),
            Err(MessageReadError::Storage(
                StorageReadError::SlotUnresolved { .. }
            ))
        ));
    }
}
