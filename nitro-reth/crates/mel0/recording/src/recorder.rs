// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
//! Recording the preimages a replay needs to read the inbox accumulators.

use alloy_primitives::{Address, B256};
use arb_chain_state::{Preimages, record_preimage};
use mel0_chain_storage::{AccumulatorReader, AccumulatorReads, AccumulatorRequest};

use crate::{
    RecordingError,
    parent_chain::ParentChainProofReader,
    proof::{record_header, record_trie_storage_proof},
};

/// Records what a replay needs to read the Bridge accumulators at
/// `block_hash`: the header, then the account, both lengths and the requested
/// elements in a single `eth_getProof`.
///
/// The lengths are always read, since a replay consults them every block.
/// Indices past the end record an exclusion proof and read as zero, so a
/// replay can ask for them without a missing-node error.
///
/// On error, nothing is recorded.
pub async fn read_and_record_bridge_accumulators<P: ParentChainProofReader>(
    reader: &P,
    block_hash: B256,
    bridge: Address,
    request: AccumulatorRequest<'_>,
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

    // Into a scratch map, merged only once every step has passed: each step is
    // all-or-nothing on its own, but a caller collecting many requests into one
    // map needs their composition to be too.
    let mut recorded = Preimages::new();
    record_header(&mut recorded, &header)?;

    let slots = request.slots();
    let proof = reader
        .account_proof(bridge, slots.clone(), header.hash)
        .await?;
    record_trie_storage_proof(
        &mut recorded,
        header.inner.state_root,
        bridge,
        &slots,
        &proof,
    )?;

    // Answer from the recording, as a replay would, so the two cannot disagree.
    let reads = AccumulatorReader::open(&mut recorded, block_hash, bridge)
        .and_then(|mut replay| replay.read(request))
        .map_err(RecordingError::ReadBack)?;

    for (preimage_type, bucket) in recorded {
        for (hash, value) in bucket {
            record_preimage(preimages, preimage_type, hash, value);
        }
    }
    Ok(reads)
}

#[cfg(test)]
mod tests {
    use alloy_primitives::{U256, keccak256};
    use alloy_rlp::Decodable;
    use alloy_rpc_types_eth::Header;
    use arb_chain_state::{StorageReadError, TrieWalkError};
    use mel0_chain_storage::{
        BRIDGE_DELAYED_INBOX_ACCS_LEN_SLOT, BRIDGE_SEQUENCER_INBOX_ACCS_LEN_SLOT,
        array_element_slot, slot,
        test_utils::{
            AccountFixture, DEEP_ACCS, StateFixture, assert_proven, assert_slot_proven,
            deep_bridge_fixture, deep_delayed_acc, deep_sequencer_acc, header_at, keccak_bucket,
            word,
        },
    };

    use super::*;
    use crate::{MockProofReader, ProofError, parent_chain::Result as ParentChainResult};

    const BRIDGE: Address = Address::repeat_byte(0xb0);
    const BLOCK_NUMBER: u64 = 1234;

    /// What the fixture Bridge holds. The arrays are longer than the entries
    /// in them, so both an in-range and a past-the-end index are reachable.
    const BATCH_COUNT: u64 = 5;
    const BATCH_INDEX: u64 = 4;
    const BATCH_ACC: u64 = 0xacc4;
    const DELAYED_COUNT: u64 = 3;
    const DELAYED_INDEX: u64 = 2;
    const DELAYED_ACC: u64 = 0xde2;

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

    fn header(fixture: &StateFixture) -> Header {
        header_at(BLOCK_NUMBER, fixture.state_root())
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
            AccumulatorRequest {
                delayed: &[DELAYED_INDEX],
                sequencer: &[BATCH_INDEX],
            },
            &mut preimages,
        )
        .await
        .unwrap();

        assert_eq!(
            reads,
            AccumulatorReads {
                delayed_count: DELAYED_COUNT,
                batch_count: BATCH_COUNT,
                delayed_accs: [(DELAYED_INDEX, word(DELAYED_ACC))].into(),
                sequencer_accs: [(BATCH_INDEX, word(BATCH_ACC))].into(),
            }
        );
    }

    #[tokio::test]
    async fn recorded_preimages_carry_a_replay_to_every_value() {
        let fixture = fixture();
        let reader = reader(&fixture);
        let mut preimages = Preimages::new();

        read_and_record_bridge_accumulators(
            &reader,
            block_hash(&fixture),
            BRIDGE,
            AccumulatorRequest {
                delayed: &[DELAYED_INDEX],
                sequencer: &[BATCH_INDEX],
            },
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
            assert_slot_proven(&nodes, storage_root, slot, Some(U256::from(value)));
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
            AccumulatorRequest {
                delayed: &[DELAYED_INDEX],
                sequencer: &[BATCH_INDEX],
            },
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
            AccumulatorRequest::default(),
            &mut preimages,
        )
        .await
        .unwrap();

        assert_eq!(reads.delayed_count, DELAYED_COUNT);
        assert_eq!(reads.batch_count, BATCH_COUNT);
        assert!(reads.delayed_accs.is_empty());
        assert!(reads.sequencer_accs.is_empty());
        assert_slot_proven(
            &keccak_bucket(&preimages),
            fixture.storage_root(BRIDGE),
            slot(BRIDGE_SEQUENCER_INBOX_ACCS_LEN_SLOT),
            Some(U256::from(BATCH_COUNT)),
        );
    }

    /// Answers any slot from the fixture, so a slot the Bridge does not hold
    /// comes back as the exclusion proof a node would serve.
    fn fixture_reader(state: &StateFixture) -> MockProofReader {
        let mut mock = MockProofReader::new();
        // `fixture()` is deterministic, so the reader's copy is the same state.
        mock.with_header(header(state))
            .with_state_fixture(block_hash(state), fixture());
        mock
    }

    /// How a replay learns an array has ended: zero, backed by a recorded
    /// exclusion proof rather than a missing node.
    #[tokio::test]
    async fn an_index_past_the_end_reads_as_zero_with_an_exclusion_proof() {
        let fixture = fixture(); // sequencerInboxAccs.length == 5
        let reader = fixture_reader(&fixture);
        let mut preimages = Preimages::new();

        let reads = read_and_record_bridge_accumulators(
            &reader,
            block_hash(&fixture),
            BRIDGE,
            AccumulatorRequest {
                delayed: &[],
                sequencer: &[9],
            },
            &mut preimages,
        )
        .await
        .unwrap();

        assert_eq!(reads.batch_count, BATCH_COUNT);
        assert_eq!(reads.sequencer_accs, [(9, B256::ZERO)].into());
        assert_proven(
            &keccak_bucket(&preimages),
            fixture.storage_root(BRIDGE),
            keccak256(array_element_slot(BRIDGE_SEQUENCER_INBOX_ACCS_LEN_SLOT, 9)),
            None,
        );
    }

    /// An address the fixture does not hold.
    const ABSENT: Address = Address::repeat_byte(0xde);

    struct RoundTrip {
        name: &'static str,
        bridge: Address,
        delayed: &'static [u64],
        sequencer: &'static [u64],
        want: AccumulatorReads,
    }

    /// Every request shape a replay can ask for, recorded and then read back
    /// through the reader. The recorder answers from its own recording, so
    /// these assert the values rather than that the two agree.
    #[tokio::test]
    async fn a_replay_reads_back_every_request_shape() {
        // One past the last live index, where a replay learns the array ended.
        const PAST_END: u64 = BATCH_COUNT;
        let reads = |delayed: &[(u64, B256)], sequencer: &[(u64, B256)]| AccumulatorReads {
            delayed_count: DELAYED_COUNT,
            batch_count: BATCH_COUNT,
            delayed_accs: delayed.iter().copied().collect(),
            sequencer_accs: sequencer.iter().copied().collect(),
        };

        let cases = [
            RoundTrip {
                name: "both lists empty",
                bridge: BRIDGE,
                delayed: &[],
                sequencer: &[],
                want: reads(&[], &[]),
            },
            RoundTrip {
                name: "in range",
                bridge: BRIDGE,
                delayed: &[DELAYED_INDEX],
                sequencer: &[BATCH_INDEX],
                want: reads(
                    &[(DELAYED_INDEX, word(DELAYED_ACC))],
                    &[(BATCH_INDEX, word(BATCH_ACC))],
                ),
            },
            RoundTrip {
                name: "past the end",
                bridge: BRIDGE,
                delayed: &[],
                sequencer: &[PAST_END],
                want: reads(&[], &[(PAST_END, B256::ZERO)]),
            },
            RoundTrip {
                name: "straddling the end",
                bridge: BRIDGE,
                delayed: &[],
                sequencer: &[BATCH_INDEX, PAST_END],
                want: reads(
                    &[],
                    &[(BATCH_INDEX, word(BATCH_ACC)), (PAST_END, B256::ZERO)],
                ),
            },
            RoundTrip {
                // A duplicate collapses: the map is keyed by index.
                name: "duplicate indices",
                bridge: BRIDGE,
                delayed: &[],
                sequencer: &[BATCH_INDEX, BATCH_INDEX],
                want: reads(&[], &[(BATCH_INDEX, word(BATCH_ACC))]),
            },
            RoundTrip {
                name: "uneven lists",
                bridge: BRIDGE,
                delayed: &[DELAYED_INDEX],
                sequencer: &[BATCH_INDEX, PAST_END],
                want: reads(
                    &[(DELAYED_INDEX, word(DELAYED_ACC))],
                    &[(BATCH_INDEX, word(BATCH_ACC)), (PAST_END, B256::ZERO)],
                ),
            },
            RoundTrip {
                name: "absent bridge",
                bridge: ABSENT,
                delayed: &[0],
                sequencer: &[0],
                want: AccumulatorReads {
                    delayed_count: 0,
                    batch_count: 0,
                    delayed_accs: [(0, B256::ZERO)].into(),
                    sequencer_accs: [(0, B256::ZERO)].into(),
                },
            },
        ];

        let fixture = fixture();
        let reader = fixture_reader(&fixture);
        for case in cases {
            let request = AccumulatorRequest {
                delayed: case.delayed,
                sequencer: case.sequencer,
            };
            let mut preimages = Preimages::new();
            read_and_record_bridge_accumulators(
                &reader,
                block_hash(&fixture),
                case.bridge,
                request,
                &mut preimages,
            )
            .await
            .unwrap_or_else(|err| panic!("{}: recording failed: {err}", case.name));

            let replayed =
                AccumulatorReader::open(&mut preimages, block_hash(&fixture), case.bridge)
                    .and_then(|mut replay| replay.read(request))
                    .unwrap_or_else(|err| panic!("{}: replay failed: {err}", case.name));

            assert_eq!(replayed, case.want, "{}", case.name);
        }
    }

    /// A round trip over a Bridge deep enough that proofs cross branch and
    /// extension nodes, and an absent index ends at a diverging leaf. The
    /// shallow fixture's five slots all sit near the storage root.
    #[tokio::test]
    async fn a_replay_reads_back_from_a_deep_bridge() {
        let fixture = deep_bridge_fixture();
        let mut mock = MockProofReader::new();
        mock.with_header(header(&fixture))
            .with_state_fixture(block_hash(&fixture), deep_bridge_fixture());

        // A spread across the arrays, plus two past the end.
        let present: Vec<u64> = [0, 1, 2, DEEP_ACCS / 2, DEEP_ACCS - 2, DEEP_ACCS - 1].into();
        let indices: Vec<u64> = present
            .iter()
            .copied()
            .chain([DEEP_ACCS, DEEP_ACCS + 7])
            .collect();
        let request = AccumulatorRequest {
            delayed: &indices,
            sequencer: &indices,
        };

        let mut preimages = Preimages::new();
        read_and_record_bridge_accumulators(
            &mock,
            block_hash(&fixture),
            BRIDGE,
            request,
            &mut preimages,
        )
        .await
        .unwrap();

        let replayed = AccumulatorReader::open(&mut preimages, block_hash(&fixture), BRIDGE)
            .and_then(|mut replay| replay.read(request))
            .unwrap();

        // The premise: this trie has interior structure the shallow one lacks.
        let kinds: Vec<_> = keccak_bucket(&preimages)
            .values()
            .filter_map(|raw| alloy_trie::nodes::TrieNode::decode(&mut &raw[..]).ok())
            .collect();
        assert!(
            kinds
                .iter()
                .any(|n| matches!(n, alloy_trie::nodes::TrieNode::Branch(_)))
                && kinds
                    .iter()
                    .any(|n| matches!(n, alloy_trie::nodes::TrieNode::Extension(_))),
            "recorded proofs should cross branch and extension nodes"
        );

        assert_eq!(replayed.batch_count, DEEP_ACCS);
        assert_eq!(replayed.delayed_count, DEEP_ACCS);
        for index in &indices {
            let (want_sequencer, want_delayed) = if *index < DEEP_ACCS {
                (
                    B256::from(deep_sequencer_acc(*index)),
                    B256::from(deep_delayed_acc(*index)),
                )
            } else {
                (B256::ZERO, B256::ZERO)
            };
            assert_eq!(
                replayed.sequencer_accs.get(index),
                Some(&want_sequencer),
                "sequencer[{index}]"
            );
            assert_eq!(
                replayed.delayed_accs.get(index),
                Some(&want_delayed),
                "delayed[{index}]"
            );
        }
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
            AccumulatorRequest {
                delayed: &[DELAYED_INDEX],
                sequencer: &[BATCH_INDEX],
            },
            &mut preimages,
        )
        .await
        .unwrap_err();

        assert!(matches!(err, RecordingError::ParentChain(_)));
        assert!(err.to_string().contains("boom"));
        // Not even the header, which is recorded before the proof is fetched.
        assert!(preimages.is_empty());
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
            AccumulatorRequest::default(),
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

    /// Distinct from the wrong-block case below: the node answered for the
    /// block asked for, but its bytes are not that block's.
    #[tokio::test]
    async fn a_header_that_does_not_match_its_hash_is_refused_before_any_read() {
        let fixture = fixture();
        let claimed = B256::repeat_byte(0x66);
        // Registered under the claimed hash, so only the header's own
        // consistency check can catch it.
        let mut liar = header(&fixture);
        liar.hash = claimed;
        let mut reader = MockProofReader::new();
        reader.with_header(liar);
        let mut preimages = Preimages::new();

        let err = read_and_record_bridge_accumulators(
            &reader,
            claimed,
            BRIDGE,
            AccumulatorRequest::default(),
            &mut preimages,
        )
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

    /// A valid block, just not the one asked for; refused before any read.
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
        let err = read_and_record_bridge_accumulators(
            &reader,
            wanted,
            BRIDGE,
            AccumulatorRequest::default(),
            &mut preimages,
        )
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

    /// The split-boundary fixture: entries from index 0, so an uneven request
    /// pins where one array ends.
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
            AccumulatorRequest {
                delayed: &[0],
                sequencer: &[0, 1, 2],
            },
            &mut preimages,
        )
        .await
        .unwrap();

        assert_eq!(
            reads,
            AccumulatorReads {
                delayed_count: SPLIT_DELAYED_COUNT,
                batch_count: SPLIT_BATCH_COUNT,
                delayed_accs: [(0, word(SPLIT_DELAYED_ACCS[0]))].into(),
                sequencer_accs: SPLIT_BATCH_ACCS
                    .iter()
                    .enumerate()
                    .map(|(i, a)| (i as u64, word(*a)))
                    .collect(),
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
            AccumulatorRequest {
                delayed: &[2],
                sequencer: &[4],
            },
            &mut preimages,
        )
        .await
        .unwrap();

        let replayed = AccumulatorReader::open(&mut preimages, block_hash(&fixture), BRIDGE)
            .unwrap()
            .read(AccumulatorRequest {
                delayed: &[2],
                sequencer: &[4],
            })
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
                replayed.sequencer_accs[&4],
            ),
            (
                array_element_slot(BRIDGE_DELAYED_INBOX_ACCS_LEN_SLOT, 2),
                replayed.delayed_accs[&2],
            ),
        ] {
            assert_slot_proven(
                &nodes,
                storage_root,
                slot,
                Some(U256::from_be_bytes(value.0)),
            );
        }
    }

    #[tokio::test]
    async fn reading_an_index_the_recorder_was_not_asked_for_is_incomplete() {
        let fixture = fixture();
        let reader = reader(&fixture);
        let mut preimages = Preimages::new();
        read_and_record_bridge_accumulators(
            &reader,
            block_hash(&fixture),
            BRIDGE,
            AccumulatorRequest::default(),
            &mut preimages,
        )
        .await
        .unwrap();

        let mut replay =
            AccumulatorReader::open(&mut preimages, block_hash(&fixture), BRIDGE).unwrap();

        assert_eq!(replay.batch_count().unwrap(), BATCH_COUNT);
        // The element's own leaf is what was never recorded, not some earlier
        // node: the walk reaches the storage root and stops below it.
        let unrecorded = |result| {
            matches!(
                &result,
                Err(StorageReadError::SlotUnresolved { slot, source, .. })
                    if *slot == array_element_slot(
                        BRIDGE_SEQUENCER_INBOX_ACCS_LEN_SLOT,
                        BATCH_INDEX,
                    ) && matches!(**source, TrieWalkError::MissingNode { .. })
            )
        };
        assert!(unrecorded(replay.sequencer_acc(BATCH_INDEX).map(|_| ())));
        assert!(unrecorded(
            replay
                .read(AccumulatorRequest {
                    delayed: &[],
                    sequencer: &[BATCH_INDEX],
                })
                .map(|_| ())
        ));
    }
}
