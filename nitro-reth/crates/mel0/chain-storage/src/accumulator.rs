// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
//! The Bridge's inbox accumulators: which slots a request touches, for the
//! recorder, and reading them back through a [`ParentChainState`], for the
//! replay. The Bridge's accumulator layout lives here and nowhere else.

use std::collections::BTreeMap;

use alloy_primitives::B256;
use arb_chain_state::PreimageResolver;

use crate::{
    error::ReadError,
    parent_chain::ParentChainState,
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
    /// what [`read`](Self::read) needs to answer the same request.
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

    /// Both lengths and the requested elements off `state`'s Bridge, as the
    /// recorder returns them. An index past the end reads as zero, given its
    /// exclusion proof.
    pub fn read<R: PreimageResolver>(
        &self,
        state: &mut ParentChainState<R>,
    ) -> Result<AccumulatorReads, ReadError> {
        Ok(AccumulatorReads {
            delayed_count: length(state, BRIDGE_DELAYED_INBOX_ACCS_LEN_SLOT)?,
            batch_count: length(state, BRIDGE_SEQUENCER_INBOX_ACCS_LEN_SLOT)?,
            delayed_accs: elements(state, BRIDGE_DELAYED_INBOX_ACCS_LEN_SLOT, self.delayed)?,
            sequencer_accs: elements(state, BRIDGE_SEQUENCER_INBOX_ACCS_LEN_SLOT, self.sequencer)?,
        })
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

/// The length of the Bridge array at `array_slot`.
fn length<R: PreimageResolver>(
    state: &mut ParentChainState<R>,
    array_slot: u64,
) -> Result<u64, ReadError> {
    let bridge = state.bridge();
    state.storage(bridge, slot(array_slot)).map(slot_to_u64)
}

/// The Bridge array at `array_slot`, at each of `indices`.
fn elements<R: PreimageResolver>(
    state: &mut ParentChainState<R>,
    array_slot: u64,
    indices: &[u64],
) -> Result<BTreeMap<u64, B256>, ReadError> {
    indices
        .iter()
        .map(|index| Ok((*index, element(state, array_slot, *index)?)))
        .collect()
}

/// The Bridge array at `array_slot`, at `index`; zero past the end, given its
/// exclusion proof.
fn element<R: PreimageResolver>(
    state: &mut ParentChainState<R>,
    array_slot: u64,
    index: u64,
) -> Result<B256, ReadError> {
    let bridge = state.bridge();
    state.storage(bridge, array_element_slot(array_slot, index))
}

/// `sequencerInboxAccs[index]`, for the message readers.
pub(crate) fn sequencer_acc<R: PreimageResolver>(
    state: &mut ParentChainState<R>,
    index: u64,
) -> Result<B256, ReadError> {
    element(state, BRIDGE_SEQUENCER_INBOX_ACCS_LEN_SLOT, index)
}

/// `delayedInboxAccs[index]`, for the message readers.
pub(crate) fn delayed_acc<R: PreimageResolver>(
    state: &mut ParentChainState<R>,
    index: u64,
) -> Result<B256, ReadError> {
    element(state, BRIDGE_DELAYED_INBOX_ACCS_LEN_SLOT, index)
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

    /// Every count and accumulator the fixture Bridge holds, requested back to
    /// front, so the map is keyed by index rather than carrying wherever an
    /// index happened to sit in the request.
    #[test]
    fn reads_every_count_and_accumulator_keyed_by_index() {
        let fixture = bridge_fixture();
        // Derived, so growing either fixture array is covered rather than
        // silently adding entries nothing reads back.
        let delayed: Vec<u64> = (0..DELAYED_ACCS.len() as u64).rev().collect();
        let sequencer: Vec<u64> = (0..SEQUENCER_ACCS.len() as u64).rev().collect();
        let request = AccumulatorRequest {
            delayed: &delayed,
            sequencer: &sequencer,
        };
        let (mut preimages, block_hash) = record_slots(&fixture, &request.slots());
        let mut state = ParentChainState::open(&mut preimages, block_hash, MEL_CONFIG).unwrap();

        let reads = request.read(&mut state).unwrap();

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
        let request = AccumulatorRequest {
            delayed: &[past_delayed],
            sequencer: &[past_seq],
        };
        let (mut preimages, block_hash) = record_slots(&fixture, &request.slots());
        let mut state = ParentChainState::open(&mut preimages, block_hash, MEL_CONFIG).unwrap();

        let reads = request.read(&mut state).unwrap();

        assert_eq!(reads.sequencer_accs, [(past_seq, B256::ZERO)].into());
        assert_eq!(reads.delayed_accs, [(past_delayed, B256::ZERO)].into());
    }

    /// The read's own failure surfaces as `ReadError::Storage`, never a zero.
    #[test]
    fn a_missing_storage_node_is_an_error_not_a_zero() {
        let fixture = bridge_fixture();
        let request = AccumulatorRequest {
            delayed: &[],
            sequencer: &[0],
        };
        let (mut preimages, block_hash) = record_slots(&fixture, &request.slots());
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
        // ... but nothing under the Bridge's storage root can be settled.
        let err = request.read(&mut state).unwrap_err();

        assert!(matches!(
            &err,
            ReadError::Storage(StorageReadError::SlotUnresolved {
                storage_root: r,
                source,
                ..
            }) if *r == storage_root
                && **source == TrieWalkError::MissingNode { hash: storage_root }
        ));
    }
}
