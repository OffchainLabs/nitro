// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
//! Reading the inbox accumulators back out of recorded preimages.
//!
//! Block hash → header → state root → MEL config → Bridge address → Bridge
//! account leaf → storage root → accumulator words, every step a hash lookup
//! through `arb-chain-state`'s [`BlockStateDb`].

use std::collections::BTreeMap;

use alloy_consensus::Header;
use alloy_primitives::{Address, B256, KECCAK256_EMPTY};
use arb_chain_state::{BlockStateDb, PreimageResolver};

use crate::{
    config::bridge_address,
    error::ReadError,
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
    /// what [`ParentChainState::read`] needs to answer the same request.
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

/// One parent-chain block's state, read from preimages alone.
///
/// Open over `&mut preimages` natively, or a host-io resolver in the machine.
#[derive(Debug)]
pub struct ParentChainState<R> {
    db: BlockStateDb<R>,
    bridge: Address,
    storage_root: B256,
}

impl<R: PreimageResolver> ParentChainState<R> {
    /// Opens on `block_hash` with the Bridge proven out of the MEL config
    /// contract at `config`: the header, the config's Bridge slot, then the
    /// Bridge's storage root, ready to read. The block hash and config address
    /// are all a replay is given.
    ///
    /// The Bridge must be a contract: a config naming an address with no
    /// account, or one without code, would otherwise read as an empty inbox.
    pub fn open(resolver: R, block_hash: B256, config: Address) -> Result<Self, ReadError> {
        let mut db = BlockStateDb::open(resolver, block_hash)?;
        let bridge = bridge_address(&mut db, config)?;
        // Walks the Bridge's account once; `from_db` reuses its storage root.
        let is_contract = db
            .account(bridge)?
            .is_some_and(|account| account.code_hash != KECCAK256_EMPTY);
        if !is_contract {
            return Err(ReadError::BridgeNotAContract { config, bridge });
        }
        Self::from_db(db, bridge)
    }

    /// Walks the Bridge's account now rather than on the first read, so a
    /// recording without its account proof fails to open.
    fn from_db(mut db: BlockStateDb<R>, bridge: Address) -> Result<Self, ReadError> {
        let storage_root = db.storage_root(bridge)?;
        Ok(Self {
            db,
            bridge,
            storage_root,
        })
    }

    /// Gives the database back, so its oracle and walked roots outlive the
    /// accumulator reads.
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
    pub fn delayed_count(&mut self) -> Result<u64, ReadError> {
        self.word(slot(BRIDGE_DELAYED_INBOX_ACCS_LEN_SLOT))
            .map(slot_to_u64)
    }

    /// `sequencerInboxAccs.length`.
    pub fn batch_count(&mut self) -> Result<u64, ReadError> {
        self.word(slot(BRIDGE_SEQUENCER_INBOX_ACCS_LEN_SLOT))
            .map(slot_to_u64)
    }

    /// `delayedInboxAccs[index]`; zero past the end, given its exclusion proof.
    pub fn delayed_acc(&mut self, index: u64) -> Result<B256, ReadError> {
        self.word(array_element_slot(
            BRIDGE_DELAYED_INBOX_ACCS_LEN_SLOT,
            index,
        ))
    }

    /// `sequencerInboxAccs[index]`; zero past the end, given its exclusion proof.
    pub fn sequencer_acc(&mut self, index: u64) -> Result<B256, ReadError> {
        self.word(array_element_slot(
            BRIDGE_SEQUENCER_INBOX_ACCS_LEN_SLOT,
            index,
        ))
    }

    /// Both lengths and the requested elements, as the recorder returns them.
    pub fn read(&mut self, request: AccumulatorRequest<'_>) -> Result<AccumulatorReads, ReadError> {
        Ok(AccumulatorReads {
            delayed_count: self.delayed_count()?,
            batch_count: self.batch_count()?,
            delayed_accs: request
                .delayed
                .iter()
                .map(|i| Ok((*i, self.delayed_acc(*i)?)))
                .collect::<Result<_, ReadError>>()?,
            sequencer_accs: request
                .sequencer
                .iter()
                .map(|n| Ok((*n, self.sequencer_acc(*n)?)))
                .collect::<Result<_, ReadError>>()?,
        })
    }

    fn word(&mut self, slot: B256) -> Result<B256, ReadError> {
        Ok(B256::from(self.db.storage_at(self.bridge, slot)?))
    }
}

#[cfg(test)]
mod tests {
    use arb_chain_state::{PreimageType, Preimages, StorageReadError, TrieWalkError};

    use super::*;
    use crate::{
        slots::MEL_CONFIG_BRIDGE_SLOT,
        test_utils::{
            BRIDGE, DELAYED_ACCS, MEL_CONFIG, SEQUENCER_ACCS, StateFixture, bridge_fixture,
            header_at, record_header_preimage, record_proof_node_preimages, word,
        },
    };

    /// The oracle a recording of the config's Bridge slot and the Bridge's
    /// `slots` leaves behind, and its block hash.
    fn record_slots(fixture: &StateFixture, slots: &[B256]) -> (Preimages, B256) {
        let mut preimages = Preimages::new();
        let block_hash =
            record_header_preimage(&mut preimages, &header_at(42, fixture.state_root()));
        record_proof_node_preimages(
            &mut preimages,
            &fixture.eip1186_response(MEL_CONFIG, &[slot(MEL_CONFIG_BRIDGE_SLOT)]),
        );
        record_proof_node_preimages(&mut preimages, &fixture.eip1186_response(BRIDGE, slots));
        (preimages, block_hash)
    }

    /// From the config address alone to every count and accumulator the
    /// fixture Bridge holds, its storage root taken from its account leaf.
    #[test]
    fn reads_the_counts_and_accumulators_of_the_bridge_the_config_names() {
        let fixture = bridge_fixture();
        // Derived, so growing either fixture array is covered rather than
        // silently adding entries nothing reads back.
        let delayed: Vec<u64> = (0..DELAYED_ACCS.len() as u64).collect();
        let sequencer: Vec<u64> = (0..SEQUENCER_ACCS.len() as u64).collect();
        let request = AccumulatorRequest {
            delayed: &delayed,
            sequencer: &sequencer,
        };
        let (mut preimages, block_hash) = record_slots(&fixture, &request.slots());

        let mut state = ParentChainState::open(&mut preimages, block_hash, MEL_CONFIG).unwrap();

        assert_eq!(state.bridge(), BRIDGE);
        assert_eq!(state.storage_root(), fixture.storage_root(BRIDGE));
        assert_eq!(state.batch_count().unwrap(), SEQUENCER_ACCS.len() as u64);
        assert_eq!(state.delayed_count().unwrap(), DELAYED_ACCS.len() as u64);
        for (i, acc) in SEQUENCER_ACCS.iter().enumerate() {
            assert_eq!(state.sequencer_acc(i as u64).unwrap(), word(*acc));
        }
        for (i, acc) in DELAYED_ACCS.iter().enumerate() {
            assert_eq!(state.delayed_acc(i as u64).unwrap(), word(*acc));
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
        let (mut preimages, block_hash) = record_slots(&fixture, &request.slots());

        let reads = ParentChainState::open(&mut preimages, block_hash, MEL_CONFIG)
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

    /// How a replay learns an array has ended: zero, read from a recorded
    /// exclusion proof (a missing node would be an error instead).
    #[test]
    fn an_index_past_the_end_reads_zero_from_its_exclusion_proof() {
        let fixture = bridge_fixture();
        let past_seq = SEQUENCER_ACCS.len() as u64;
        let past_delayed = DELAYED_ACCS.len() as u64;
        let (mut preimages, block_hash) = record_slots(
            &fixture,
            &AccumulatorRequest {
                delayed: &[past_delayed],
                sequencer: &[past_seq],
            }
            .slots(),
        );

        let mut state = ParentChainState::open(&mut preimages, block_hash, MEL_CONFIG).unwrap();

        assert_eq!(state.sequencer_acc(past_seq).unwrap(), B256::ZERO);
        assert_eq!(state.delayed_acc(past_delayed).unwrap(), B256::ZERO);
    }

    /// The reads' own failure surfaces as `ReadError::Storage`, never a zero.
    #[test]
    fn a_missing_storage_node_is_an_error_not_a_zero() {
        let fixture = bridge_fixture();
        let (mut preimages, block_hash) = record_slots(
            &fixture,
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

        // The account proof is intact, so the state opens ...
        let mut state = ParentChainState::open(&mut preimages, block_hash, MEL_CONFIG).unwrap();
        // ... but nothing under the storage root can be settled.
        for result in [
            state.batch_count().map(|_| ()),
            state.sequencer_acc(0).map(|_| ()),
        ] {
            assert!(matches!(
                &result,
                Err(ReadError::Storage(StorageReadError::SlotUnresolved {
                    storage_root: r,
                    source,
                    ..
                })) if *r == storage_root
                        && **source == TrieWalkError::MissingNode { hash: storage_root }
            ));
        }
    }
}
