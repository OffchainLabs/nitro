// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
//! Recording the preimages a replay needs to read the inbox accumulators.

use alloy_primitives::{Address, B256};
use mel0_chain_storage::{
    AccumulatorReads, BRIDGE_DELAYED_INBOX_ACCS_LEN_SLOT, BRIDGE_SEQUENCER_INBOX_ACCS_LEN_SLOT,
    Preimages, array_element_slot, slot, slot_to_u64,
};

use crate::{
    RecordingError,
    parent_chain::ParentChainProofReader,
    proof::{record_header, record_trie_storage_proof},
};

/// Records everything a replay needs to read the Bridge accumulators as of
/// `block_hash`: the header, the Bridge account, both array lengths, and the
/// requested elements — in a single `eth_getProof`.
///
/// The lengths are always read, since a replay consults them on every block.
/// Indices past the end are not rejected: they record an exclusion proof and
/// read as zero, which is how a replay learns the array ended.
pub async fn read_and_record_bridge_accumulators<P: ParentChainProofReader>(
    reader: &P,
    block_hash: B256,
    bridge: Address,
    sequencer_indices: &[u64],
    delayed_indices: &[u64],
    preimages: &mut Preimages,
) -> Result<AccumulatorReads, RecordingError> {
    let header = reader
        .header_by_hash(block_hash)
        .await?
        .ok_or(RecordingError::MissingHeader { block_hash })?;
    // Don't trust that the node answered with the block requested.
    if header.hash != block_hash {
        return Err(RecordingError::WrongHeader {
            requested: block_hash,
            returned: header.hash,
        });
    }
    record_header(preimages, &header)?;

    let mut slots = vec![
        slot(BRIDGE_DELAYED_INBOX_ACCS_LEN_SLOT),
        slot(BRIDGE_SEQUENCER_INBOX_ACCS_LEN_SLOT),
    ];
    slots.extend(
        delayed_indices
            .iter()
            .map(|i| array_element_slot(BRIDGE_DELAYED_INBOX_ACCS_LEN_SLOT, *i)),
    );
    slots.extend(
        sequencer_indices
            .iter()
            .map(|i| array_element_slot(BRIDGE_SEQUENCER_INBOX_ACCS_LEN_SLOT, *i)),
    );

    let proof = reader
        .account_proof(bridge, slots.clone(), header.hash)
        .await?;
    let values =
        record_trie_storage_proof(preimages, header.inner.state_root, bridge, &slots, &proof)?;

    let delayed_end = 2 + delayed_indices.len();
    Ok(AccumulatorReads {
        delayed_count: slot_to_u64(values[0]),
        batch_count: slot_to_u64(values[1]),
        delayed_accs: values[2..delayed_end].to_vec(),
        sequencer_accs: values[delayed_end..].to_vec(),
    })
}

#[cfg(test)]
mod tests {
    use alloy_primitives::{U256, keccak256};
    use alloy_rpc_types_eth::Header;
    use mel0_chain_storage::{
        AccumulatorReader, StorageReadError,
        test_utils::{AccountFixture, StateFixture, assert_proven, keccak_bucket},
    };

    use super::*;
    use crate::{MockProofReader, ProofError, parent_chain::Result as ParentChainResult};

    const BRIDGE: Address = Address::repeat_byte(0xb0);
    const BLOCK_NUMBER: u64 = 1234;

    /// What the fixture Bridge holds: both array lengths, and one entry in each
    /// array, at the index it sits at. The arrays are deliberately longer than
    /// the entries recorded in them, so an index in range and one past the end
    /// are both reachable.
    const BATCH_COUNT: u64 = 5;
    const BATCH_INDEX: u64 = 4;
    const BATCH_ACC: u64 = 0xacc4;
    const DELAYED_COUNT: u64 = 3;
    const DELAYED_INDEX: u64 = 2;
    const DELAYED_ACC: u64 = 0xde2;

    fn word(value: u64) -> B256 {
        B256::from(U256::from(value).to_be_bytes::<32>())
    }

    fn fixture() -> StateFixture {
        StateFixture::build([
            AccountFixture::with_storage(
                BRIDGE,
                [
                    (
                        slot(BRIDGE_DELAYED_INBOX_ACCS_LEN_SLOT),
                        U256::from(DELAYED_COUNT),
                    ),
                    (
                        slot(BRIDGE_SEQUENCER_INBOX_ACCS_LEN_SLOT),
                        U256::from(BATCH_COUNT),
                    ),
                    (
                        array_element_slot(BRIDGE_SEQUENCER_INBOX_ACCS_LEN_SLOT, BATCH_INDEX),
                        U256::from(BATCH_ACC),
                    ),
                    (
                        array_element_slot(BRIDGE_DELAYED_INBOX_ACCS_LEN_SLOT, DELAYED_INDEX),
                        U256::from(DELAYED_ACC),
                    ),
                ],
            ),
            AccountFixture::with_storage(
                Address::repeat_byte(0xc0),
                [(B256::repeat_byte(0x01), U256::from(1))],
            ),
        ])
    }

    /// A header pinned to the fixture's state, with a hash matching its encoding.
    fn header(fixture: &StateFixture) -> Header {
        let inner = alloy_consensus::Header {
            number: BLOCK_NUMBER,
            state_root: fixture.state_root(),
            ..Default::default()
        };
        Header {
            hash: inner.hash_slow(),
            inner,
            ..Default::default()
        }
    }

    /// What a replay would be given.
    fn block_hash(fixture: &StateFixture) -> B256 {
        header(fixture).hash
    }

    /// A reader serving the header and proofs for every slot in play.
    fn reader(fixture: &StateFixture) -> MockProofReader {
        let slots = [
            slot(BRIDGE_DELAYED_INBOX_ACCS_LEN_SLOT),
            slot(BRIDGE_SEQUENCER_INBOX_ACCS_LEN_SLOT),
            array_element_slot(BRIDGE_SEQUENCER_INBOX_ACCS_LEN_SLOT, BATCH_INDEX),
            array_element_slot(BRIDGE_DELAYED_INBOX_ACCS_LEN_SLOT, DELAYED_INDEX),
        ];
        let mut mock = MockProofReader::new();
        mock.with_header(header(fixture)).with_proof(
            header(fixture).hash,
            fixture.eip1186_response(BRIDGE, &slots),
        );
        mock
    }

    #[tokio::test]
    async fn records_the_accumulator_reads_it_returns() {
        let fixture = fixture();
        let reader = reader(&fixture);
        let mut preimages = Preimages::new();

        let reads = read_and_record_bridge_accumulators(
            &reader,
            block_hash(&fixture),
            BRIDGE,
            &[BATCH_INDEX],
            &[DELAYED_INDEX],
            &mut preimages,
        )
        .await
        .unwrap();

        assert_eq!(
            reads,
            AccumulatorReads {
                delayed_count: DELAYED_COUNT,
                batch_count: BATCH_COUNT,
                delayed_accs: vec![word(DELAYED_ACC)],
                sequencer_accs: vec![word(BATCH_ACC)],
            }
        );
    }

    /// A replay reaches every value from the recorded preimages alone.
    #[tokio::test]
    async fn recorded_preimages_carry_a_replay_to_every_value() {
        let fixture = fixture();
        let reader = reader(&fixture);
        let mut preimages = Preimages::new();

        read_and_record_bridge_accumulators(
            &reader,
            block_hash(&fixture),
            BRIDGE,
            &[BATCH_INDEX],
            &[DELAYED_INDEX],
            &mut preimages,
        )
        .await
        .unwrap();
        let nodes = keccak_bucket(&preimages);

        // The header, keyed as the replay will ask for it.
        let header_hash = header(&fixture).hash;
        assert_eq!(keccak256(&nodes[&header_hash]), header_hash);

        assert_proven(
            &nodes,
            fixture.state_root(),
            keccak256(BRIDGE),
            Some(alloy_rlp::encode(fixture.trie_account(BRIDGE).unwrap())),
        );
        let storage_root = fixture.storage_root(BRIDGE);
        for (slot, value) in [
            (slot(BRIDGE_DELAYED_INBOX_ACCS_LEN_SLOT), DELAYED_COUNT),
            (slot(BRIDGE_SEQUENCER_INBOX_ACCS_LEN_SLOT), BATCH_COUNT),
            (
                array_element_slot(BRIDGE_SEQUENCER_INBOX_ACCS_LEN_SLOT, BATCH_INDEX),
                BATCH_ACC,
            ),
            (
                array_element_slot(BRIDGE_DELAYED_INBOX_ACCS_LEN_SLOT, DELAYED_INDEX),
                DELAYED_ACC,
            ),
        ] {
            assert_proven(
                &nodes,
                storage_root,
                keccak256(slot),
                Some(alloy_rlp::encode(U256::from(value))),
            );
        }
    }

    #[tokio::test]
    async fn reads_every_slot_from_the_pinned_block_in_one_call() {
        let fixture = fixture();
        let reader = reader(&fixture);
        let mut preimages = Preimages::new();

        read_and_record_bridge_accumulators(
            &reader,
            block_hash(&fixture),
            BRIDGE,
            &[BATCH_INDEX],
            &[DELAYED_INDEX],
            &mut preimages,
        )
        .await
        .unwrap();

        let calls = reader.proof_calls();
        assert_eq!(calls.len(), 1, "the account proof should be fetched once");
        assert_eq!(calls[0].address, BRIDGE);
        assert_eq!(calls[0].block_hash, block_hash(&fixture));
        assert_eq!(
            calls[0].keys,
            vec![
                slot(BRIDGE_DELAYED_INBOX_ACCS_LEN_SLOT),
                slot(BRIDGE_SEQUENCER_INBOX_ACCS_LEN_SLOT),
                array_element_slot(BRIDGE_DELAYED_INBOX_ACCS_LEN_SLOT, DELAYED_INDEX),
                array_element_slot(BRIDGE_SEQUENCER_INBOX_ACCS_LEN_SLOT, BATCH_INDEX),
            ]
        );
    }

    #[tokio::test]
    async fn requesting_no_elements_still_records_the_lengths() {
        let fixture = fixture();
        let reader = reader(&fixture);
        let mut preimages = Preimages::new();

        let reads = read_and_record_bridge_accumulators(
            &reader,
            block_hash(&fixture),
            BRIDGE,
            &[],
            &[],
            &mut preimages,
        )
        .await
        .unwrap();

        assert_eq!(reads.delayed_count, DELAYED_COUNT);
        assert_eq!(reads.batch_count, BATCH_COUNT);
        assert!(reads.delayed_accs.is_empty());
        assert!(reads.sequencer_accs.is_empty());
        assert_proven(
            &keccak_bucket(&preimages),
            fixture.storage_root(BRIDGE),
            keccak256(slot(BRIDGE_SEQUENCER_INBOX_ACCS_LEN_SLOT)),
            Some(alloy_rlp::encode(U256::from(BATCH_COUNT))),
        );
    }

    /// A reader answering any slot from the fixture, so a test can ask for one
    /// the Bridge does not hold and get the exclusion proof a node would serve.
    fn fixture_reader(state: &StateFixture) -> MockProofReader {
        let mut mock = MockProofReader::new();
        // `fixture()` is deterministic, so the reader's copy is the same state.
        mock.with_header(header(state))
            .with_state_fixture(block_hash(state), fixture());
        mock
    }

    /// How a replay learns an accumulator array has ended: the index reads as
    /// zero, backed by a recorded exclusion proof rather than a missing node.
    #[tokio::test]
    async fn an_index_past_the_end_reads_as_zero_with_an_exclusion_proof() {
        let fixture = fixture(); // sequencerInboxAccs.length == 5
        let reader = fixture_reader(&fixture);
        let mut preimages = Preimages::new();

        let reads = read_and_record_bridge_accumulators(
            &reader,
            block_hash(&fixture),
            BRIDGE,
            &[9],
            &[],
            &mut preimages,
        )
        .await
        .unwrap();

        assert_eq!(reads.batch_count, BATCH_COUNT);
        assert_eq!(reads.sequencer_accs, vec![B256::ZERO]);
        assert_proven(
            &keccak_bucket(&preimages),
            fixture.storage_root(BRIDGE),
            keccak256(array_element_slot(BRIDGE_SEQUENCER_INBOX_ACCS_LEN_SLOT, 9)),
            None,
        );
    }

    /// The shape a replay actually asks for: the last live index and the one
    /// past it, in a single request.
    #[tokio::test]
    async fn a_request_straddling_the_end_of_the_array_reads_both() {
        let fixture = fixture();
        let reader = fixture_reader(&fixture);
        let mut preimages = Preimages::new();

        let reads = read_and_record_bridge_accumulators(
            &reader,
            block_hash(&fixture),
            BRIDGE,
            &[BATCH_INDEX, BATCH_COUNT],
            &[],
            &mut preimages,
        )
        .await
        .unwrap();

        assert_eq!(reads.sequencer_accs, vec![word(BATCH_ACC), B256::ZERO]);
    }

    #[tokio::test]
    async fn a_failed_read_records_nothing_from_the_read() {
        /// Serves the header it holds, but fails every proof fetch.
        struct ProofsDown(Header);

        #[async_trait::async_trait]
        impl ParentChainProofReader for ProofsDown {
            async fn header_by_hash(&self, _hash: B256) -> ParentChainResult<Option<Header>> {
                Ok(Some(self.0.clone()))
            }

            async fn account_proof(
                &self,
                _address: Address,
                _keys: Vec<B256>,
                _block_hash: B256,
            ) -> ParentChainResult<alloy_rpc_types_eth::EIP1186AccountProofResponse> {
                Err(crate::ParentChainError::Transport(
                    alloy_transport::RpcError::local_usage_str("boom"),
                ))
            }
        }

        let fixture = fixture();
        let reader = ProofsDown(header(&fixture));
        let mut preimages = Preimages::new();

        let err = read_and_record_bridge_accumulators(
            &reader,
            block_hash(&fixture),
            BRIDGE,
            &[BATCH_INDEX],
            &[DELAYED_INDEX],
            &mut preimages,
        )
        .await
        .unwrap_err();

        assert!(matches!(err, RecordingError::ParentChain(_)));
        assert!(err.to_string().contains("boom"));
        // The header is recorded before the read; nothing from the read itself.
        assert_eq!(keccak_bucket(&preimages).len(), 1);
    }

    #[tokio::test]
    async fn a_missing_block_is_reported() {
        let fixture = fixture();
        let reader = reader(&fixture);
        let mut preimages = Preimages::new();

        let err = read_and_record_bridge_accumulators(
            &reader,
            B256::repeat_byte(0xef),
            BRIDGE,
            &[],
            &[],
            &mut preimages,
        )
        .await
        .unwrap_err();

        assert!(matches!(
            err,
            RecordingError::MissingHeader { block_hash } if block_hash == B256::repeat_byte(0xef)
        ));
        assert!(preimages.is_empty());
    }

    /// A header that does not hash to the hash it claims is a fault of its own,
    /// distinct from the wrong-block case below: the node answered for the block
    /// asked for, but the bytes it served are not that block's.
    #[tokio::test]
    async fn a_header_that_does_not_match_its_hash_is_refused_before_any_read() {
        let fixture = fixture();
        let claimed = B256::repeat_byte(0x66);
        // Registered under the claimed hash, so the identity check passes and
        // the header's own consistency check must catch it.
        let mut liar = header(&fixture);
        liar.hash = claimed;
        let mut reader = MockProofReader::new();
        reader.with_header(liar);
        let mut preimages = Preimages::new();

        let err =
            read_and_record_bridge_accumulators(&reader, claimed, BRIDGE, &[], &[], &mut preimages)
                .await
                .unwrap_err();

        assert!(matches!(
            err,
            RecordingError::Proof(ProofError::HeaderHashMismatch {
                number: BLOCK_NUMBER,
                ..
            })
        ));
        assert!(preimages.is_empty());
        assert!(reader.proof_calls().is_empty());
    }

    /// A valid block that is not the one asked for must be refused before
    /// anything is read against its state.
    #[tokio::test]
    async fn a_header_for_another_block_is_refused() {
        /// Answers every header lookup with its one block; counts proof fetches.
        struct AnotherBlock {
            header: Header,
            proof_fetches: std::sync::atomic::AtomicUsize,
        }

        #[async_trait::async_trait]
        impl ParentChainProofReader for AnotherBlock {
            async fn header_by_hash(&self, _hash: B256) -> ParentChainResult<Option<Header>> {
                Ok(Some(self.header.clone()))
            }

            async fn account_proof(
                &self,
                _address: Address,
                _keys: Vec<B256>,
                _block_hash: B256,
            ) -> ParentChainResult<alloy_rpc_types_eth::EIP1186AccountProofResponse> {
                self.proof_fetches
                    .fetch_add(1, std::sync::atomic::Ordering::SeqCst);
                Err(crate::ParentChainError::Transport(
                    alloy_transport::RpcError::local_usage_str("unexpected proof fetch"),
                ))
            }
        }

        let fixture = fixture();
        let reader = AnotherBlock {
            header: header(&fixture),
            proof_fetches: std::sync::atomic::AtomicUsize::new(0),
        };
        let wanted = B256::repeat_byte(0x5a);

        let mut preimages = Preimages::new();
        let err =
            read_and_record_bridge_accumulators(&reader, wanted, BRIDGE, &[], &[], &mut preimages)
                .await
                .unwrap_err();

        assert!(matches!(
            err,
            RecordingError::WrongHeader { requested, returned }
                if requested == wanted && returned == block_hash(&fixture)
        ));
        assert!(preimages.is_empty());
        assert_eq!(
            reader
                .proof_fetches
                .load(std::sync::atomic::Ordering::SeqCst),
            0,
            "the wrong block must be caught before any proof is fetched"
        );
    }

    /// The split-boundary fixture: arrays whose recorded entries start at
    /// index 0, so an uneven request pins where one array ends.
    const SPLIT_BATCH_COUNT: u64 = 7;
    const SPLIT_BATCH_ACCS: [u64; 3] = [0x50, 0x51, 0x52];
    const SPLIT_DELAYED_COUNT: u64 = 9;
    const SPLIT_DELAYED_ACCS: [u64; 1] = [0xd0];

    /// The boundary between the two arrays is only pinned by uneven requests.
    #[tokio::test]
    async fn the_two_arrays_are_split_at_the_right_boundary() {
        let fixture = StateFixture::build([AccountFixture::with_storage(
            BRIDGE,
            [
                (
                    slot(BRIDGE_DELAYED_INBOX_ACCS_LEN_SLOT),
                    U256::from(SPLIT_DELAYED_COUNT),
                ),
                (
                    slot(BRIDGE_SEQUENCER_INBOX_ACCS_LEN_SLOT),
                    U256::from(SPLIT_BATCH_COUNT),
                ),
                (
                    array_element_slot(BRIDGE_DELAYED_INBOX_ACCS_LEN_SLOT, 0),
                    U256::from(SPLIT_DELAYED_ACCS[0]),
                ),
                (
                    array_element_slot(BRIDGE_SEQUENCER_INBOX_ACCS_LEN_SLOT, 0),
                    U256::from(SPLIT_BATCH_ACCS[0]),
                ),
                (
                    array_element_slot(BRIDGE_SEQUENCER_INBOX_ACCS_LEN_SLOT, 1),
                    U256::from(SPLIT_BATCH_ACCS[1]),
                ),
                (
                    array_element_slot(BRIDGE_SEQUENCER_INBOX_ACCS_LEN_SLOT, 2),
                    U256::from(SPLIT_BATCH_ACCS[2]),
                ),
            ],
        )]);
        let header = header(&fixture);
        let slots = [
            slot(BRIDGE_DELAYED_INBOX_ACCS_LEN_SLOT),
            slot(BRIDGE_SEQUENCER_INBOX_ACCS_LEN_SLOT),
            array_element_slot(BRIDGE_DELAYED_INBOX_ACCS_LEN_SLOT, 0),
            array_element_slot(BRIDGE_SEQUENCER_INBOX_ACCS_LEN_SLOT, 0),
            array_element_slot(BRIDGE_SEQUENCER_INBOX_ACCS_LEN_SLOT, 1),
            array_element_slot(BRIDGE_SEQUENCER_INBOX_ACCS_LEN_SLOT, 2),
        ];
        let mut reader = MockProofReader::new();
        reader
            .with_header(header.clone())
            .with_proof(header.hash, fixture.eip1186_response(BRIDGE, &slots));

        // One delayed, three sequencer: only right if split at the delayed length.
        let mut preimages = Preimages::new();
        let reads = read_and_record_bridge_accumulators(
            &reader,
            block_hash(&fixture),
            BRIDGE,
            &[0, 1, 2],
            &[0],
            &mut preimages,
        )
        .await
        .unwrap();

        assert_eq!(
            reads,
            AccumulatorReads {
                delayed_count: SPLIT_DELAYED_COUNT,
                batch_count: SPLIT_BATCH_COUNT,
                delayed_accs: vec![word(SPLIT_DELAYED_ACCS[0])],
                sequencer_accs: SPLIT_BATCH_ACCS.iter().copied().map(word).collect(),
            }
        );
    }
    /// Record, read back, and have an independent oracle agree with both.
    #[tokio::test]
    async fn a_replay_reads_back_exactly_what_the_recorder_returned() {
        let fixture = fixture();
        let reader = reader(&fixture);
        let mut preimages = Preimages::new();

        let recorded = read_and_record_bridge_accumulators(
            &reader,
            block_hash(&fixture),
            BRIDGE,
            &[4],
            &[2],
            &mut preimages,
        )
        .await
        .unwrap();

        let replayed = AccumulatorReader::open(&preimages, block_hash(&fixture), BRIDGE)
            .unwrap()
            .read(&[4], &[2])
            .unwrap();
        assert_eq!(replayed, recorded);

        let nodes = keccak_bucket(&preimages);
        let storage_root = fixture.storage_root(BRIDGE);
        for (slot, value) in [
            (
                slot(BRIDGE_DELAYED_INBOX_ACCS_LEN_SLOT),
                word(replayed.delayed_count),
            ),
            (
                slot(BRIDGE_SEQUENCER_INBOX_ACCS_LEN_SLOT),
                word(replayed.batch_count),
            ),
            (
                array_element_slot(BRIDGE_SEQUENCER_INBOX_ACCS_LEN_SLOT, 4),
                replayed.sequencer_accs[0],
            ),
            (
                array_element_slot(BRIDGE_DELAYED_INBOX_ACCS_LEN_SLOT, 2),
                replayed.delayed_accs[0],
            ),
        ] {
            assert_proven(
                &nodes,
                storage_root,
                keccak256(slot),
                Some(alloy_rlp::encode(U256::from_be_bytes(value.0))),
            );
        }
    }

    /// An index the recorder was never asked for is an error, not a zero.
    #[tokio::test]
    async fn reading_an_index_the_recorder_was_not_asked_for_is_incomplete() {
        let fixture = fixture();
        let reader = reader(&fixture);
        let mut preimages = Preimages::new();
        read_and_record_bridge_accumulators(
            &reader,
            block_hash(&fixture),
            BRIDGE,
            &[],
            &[],
            &mut preimages,
        )
        .await
        .unwrap();

        let replay = AccumulatorReader::open(&preimages, block_hash(&fixture), BRIDGE).unwrap();

        assert_eq!(replay.batch_count().unwrap(), 5);
        assert!(matches!(
            replay.sequencer_acc(4),
            Err(StorageReadError::SlotUnresolved { .. })
        ));
        assert!(matches!(
            replay.read(&[4], &[]),
            Err(StorageReadError::SlotUnresolved { .. })
        ));
    }

    /// Uneven requests pin the array boundary on the read side too.
    #[tokio::test]
    async fn a_replay_reads_uneven_requests_back() {
        let fixture = fixture();
        let reader = reader(&fixture);

        for (sequencer, delayed) in [(&[4u64][..], &[][..]), (&[][..], &[2u64][..])] {
            let mut preimages = Preimages::new();
            let recorded = read_and_record_bridge_accumulators(
                &reader,
                block_hash(&fixture),
                BRIDGE,
                sequencer,
                delayed,
                &mut preimages,
            )
            .await
            .unwrap();

            let replayed = AccumulatorReader::open(&preimages, block_hash(&fixture), BRIDGE)
                .unwrap()
                .read(sequencer, delayed)
                .unwrap();

            assert_eq!(replayed, recorded);
            assert_eq!(replayed.sequencer_accs.len(), sequencer.len());
            assert_eq!(replayed.delayed_accs.len(), delayed.len());
        }
    }
}
