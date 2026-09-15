// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
//! Recording the preimages a replay needs to read the inbox accumulators.

use alloy_primitives::{Address, B256};
use mel0_chain_storage::{
    AccumulatorReads, BRIDGE_DELAYED_INBOX_ACCS_LEN_SLOT, BRIDGE_SEQUENCER_INBOX_ACCS_LEN_SLOT,
    Preimages, array_element_slot, record_header_preimage, slot_key, slot_value_to_u64,
    verify_and_record_proof,
};

use crate::{RecordingError, parent_chain::ParentChainProofReader};

/// Records everything a replay needs to read the Bridge accumulators as of
/// `block_hash`: the header, the Bridge account, both array lengths, and the
/// requested elements — in a single `eth_getProof`.
///
/// The lengths are always read, since a replay consults them on every block.
/// Indices past the end are not rejected: they record an exclusion proof and
/// read as zero, which is how a replay learns the array ended.
pub async fn record_accumulator_access<P: ParentChainProofReader>(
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
    record_header_preimage(preimages, &header)?;

    let mut slots = vec![
        slot_key(BRIDGE_DELAYED_INBOX_ACCS_LEN_SLOT),
        slot_key(BRIDGE_SEQUENCER_INBOX_ACCS_LEN_SLOT),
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
        verify_and_record_proof(preimages, header.inner.state_root, bridge, &slots, &proof)?;

    let delayed_end = 2 + delayed_indices.len();
    Ok(AccumulatorReads {
        delayed_count: slot_value_to_u64(values[0]),
        batch_count: slot_value_to_u64(values[1]),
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
    use crate::{MockProofReader, parent_chain::Result as ParentChainResult};

    const BRIDGE: Address = Address::repeat_byte(0xb0);
    const BLOCK_NUMBER: u64 = 1234;

    fn fixture() -> StateFixture {
        StateFixture::build([
            AccountFixture::with_storage(
                BRIDGE,
                [
                    (slot_key(BRIDGE_DELAYED_INBOX_ACCS_LEN_SLOT), U256::from(3)),
                    (
                        slot_key(BRIDGE_SEQUENCER_INBOX_ACCS_LEN_SLOT),
                        U256::from(5),
                    ),
                    (
                        array_element_slot(BRIDGE_SEQUENCER_INBOX_ACCS_LEN_SLOT, 4),
                        U256::from(0xacc4),
                    ),
                    (
                        array_element_slot(BRIDGE_DELAYED_INBOX_ACCS_LEN_SLOT, 2),
                        U256::from(0xde2),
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
            slot_key(BRIDGE_DELAYED_INBOX_ACCS_LEN_SLOT),
            slot_key(BRIDGE_SEQUENCER_INBOX_ACCS_LEN_SLOT),
            array_element_slot(BRIDGE_SEQUENCER_INBOX_ACCS_LEN_SLOT, 4),
            array_element_slot(BRIDGE_DELAYED_INBOX_ACCS_LEN_SLOT, 2),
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

        let reads = record_accumulator_access(
            &reader,
            block_hash(&fixture),
            BRIDGE,
            &[4],
            &[2],
            &mut preimages,
        )
        .await
        .unwrap();

        assert_eq!(
            reads,
            AccumulatorReads {
                delayed_count: 3,
                batch_count: 5,
                delayed_accs: vec![B256::from(U256::from(0xde2).to_be_bytes::<32>())],
                sequencer_accs: vec![B256::from(U256::from(0xacc4).to_be_bytes::<32>())],
            }
        );
    }

    /// A replay reaches every value from the recorded preimages alone.
    #[tokio::test]
    async fn recorded_preimages_carry_a_replay_to_every_value() {
        let fixture = fixture();
        let reader = reader(&fixture);
        let mut preimages = Preimages::new();

        record_accumulator_access(
            &reader,
            block_hash(&fixture),
            BRIDGE,
            &[4],
            &[2],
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
            (slot_key(BRIDGE_DELAYED_INBOX_ACCS_LEN_SLOT), 3u64),
            (slot_key(BRIDGE_SEQUENCER_INBOX_ACCS_LEN_SLOT), 5),
            (
                array_element_slot(BRIDGE_SEQUENCER_INBOX_ACCS_LEN_SLOT, 4),
                0xacc4,
            ),
            (
                array_element_slot(BRIDGE_DELAYED_INBOX_ACCS_LEN_SLOT, 2),
                0xde2,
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

        record_accumulator_access(
            &reader,
            block_hash(&fixture),
            BRIDGE,
            &[4],
            &[2],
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
                slot_key(BRIDGE_DELAYED_INBOX_ACCS_LEN_SLOT),
                slot_key(BRIDGE_SEQUENCER_INBOX_ACCS_LEN_SLOT),
                array_element_slot(BRIDGE_DELAYED_INBOX_ACCS_LEN_SLOT, 2),
                array_element_slot(BRIDGE_SEQUENCER_INBOX_ACCS_LEN_SLOT, 4),
            ]
        );
    }

    #[tokio::test]
    async fn requesting_no_elements_still_records_the_lengths() {
        let fixture = fixture();
        let reader = reader(&fixture);
        let mut preimages = Preimages::new();

        let reads = record_accumulator_access(
            &reader,
            block_hash(&fixture),
            BRIDGE,
            &[],
            &[],
            &mut preimages,
        )
        .await
        .unwrap();

        assert_eq!(reads.delayed_count, 3);
        assert_eq!(reads.batch_count, 5);
        assert!(reads.delayed_accs.is_empty());
        assert!(reads.sequencer_accs.is_empty());
        assert_proven(
            &keccak_bucket(&preimages),
            fixture.storage_root(BRIDGE),
            keccak256(slot_key(BRIDGE_SEQUENCER_INBOX_ACCS_LEN_SLOT)),
            Some(alloy_rlp::encode(U256::from(5))),
        );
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

        let err = record_accumulator_access(
            &reader,
            block_hash(&fixture),
            BRIDGE,
            &[4],
            &[2],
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

        let err = record_accumulator_access(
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

        let err = record_accumulator_access(&reader, claimed, BRIDGE, &[], &[], &mut preimages)
            .await
            .unwrap_err();

        assert!(matches!(err, RecordingError::ChainStorage(_)));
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
        let err = record_accumulator_access(&reader, wanted, BRIDGE, &[], &[], &mut preimages)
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

    /// A different fault from the wrong block: caught when the header is recorded.
    #[tokio::test]
    async fn a_header_that_lies_about_its_own_hash_is_refused() {
        let fixture = fixture();
        let wanted = B256::repeat_byte(0x5a);

        // Identity check passes; the bytes hash to something else.
        let mut reader = MockProofReader::new();
        let mut liar = header(&fixture);
        liar.hash = wanted;
        reader.with_header(liar);

        let mut preimages = Preimages::new();
        let err = record_accumulator_access(&reader, wanted, BRIDGE, &[], &[], &mut preimages)
            .await
            .unwrap_err();

        assert!(matches!(err, RecordingError::ChainStorage(_)));
        assert!(preimages.is_empty());
    }

    /// The boundary between the two arrays is only pinned by uneven requests.
    #[tokio::test]
    async fn the_two_arrays_are_split_at_the_right_boundary() {
        let fixture = StateFixture::build([AccountFixture::with_storage(
            BRIDGE,
            [
                (slot_key(BRIDGE_DELAYED_INBOX_ACCS_LEN_SLOT), U256::from(9)),
                (
                    slot_key(BRIDGE_SEQUENCER_INBOX_ACCS_LEN_SLOT),
                    U256::from(7),
                ),
                (
                    array_element_slot(BRIDGE_DELAYED_INBOX_ACCS_LEN_SLOT, 0),
                    U256::from(0xd0),
                ),
                (
                    array_element_slot(BRIDGE_SEQUENCER_INBOX_ACCS_LEN_SLOT, 0),
                    U256::from(0x50),
                ),
                (
                    array_element_slot(BRIDGE_SEQUENCER_INBOX_ACCS_LEN_SLOT, 1),
                    U256::from(0x51),
                ),
                (
                    array_element_slot(BRIDGE_SEQUENCER_INBOX_ACCS_LEN_SLOT, 2),
                    U256::from(0x52),
                ),
            ],
        )]);
        let header = header(&fixture);
        let slots = [
            slot_key(BRIDGE_DELAYED_INBOX_ACCS_LEN_SLOT),
            slot_key(BRIDGE_SEQUENCER_INBOX_ACCS_LEN_SLOT),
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
        let reads = record_accumulator_access(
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
                delayed_count: 9,
                batch_count: 7,
                delayed_accs: vec![word(0xd0)],
                sequencer_accs: vec![word(0x50), word(0x51), word(0x52)],
            }
        );
    }

    fn word(value: u64) -> B256 {
        B256::from(U256::from(value).to_be_bytes::<32>())
    }

    /// Record, read back, and have an independent oracle agree with both.
    #[tokio::test]
    async fn a_replay_reads_back_exactly_what_the_recorder_returned() {
        let fixture = fixture();
        let reader = reader(&fixture);
        let mut preimages = Preimages::new();

        let recorded = record_accumulator_access(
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
                slot_key(BRIDGE_DELAYED_INBOX_ACCS_LEN_SLOT),
                word(replayed.delayed_count),
            ),
            (
                slot_key(BRIDGE_SEQUENCER_INBOX_ACCS_LEN_SLOT),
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
        record_accumulator_access(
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
            let recorded = record_accumulator_access(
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
