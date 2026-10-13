// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
//! Recording the preimages a replay needs to read the inbox accumulators,
//! starting from the MEL config address.

use alloy_primitives::{Address, B256};
use alloy_rpc_types_eth::Header;
use arb_chain_state::{BlockStateDb, Preimages, record_preimage};
use mel0_chain_storage::{
    AccumulatorReads, AccumulatorRequest, MEL_CONFIG_BRIDGE_SLOT, ParentChainState, ReadError,
    bridge_address, slot,
};

use crate::{
    RecordingError,
    parent_chain::ParentChainProofReader,
    proof::{record_header, record_trie_storage_proof},
};

/// Records what a replay given only `block_hash` and the MEL config address
/// needs to read the Bridge accumulators: the header, the config's account and
/// Bridge slot, then the Bridge's account, both lengths and the requested
/// elements.
///
/// The Bridge is the one the recorded config proof names, read out of the
/// recording as a replay will read it, never the node's say-so. The whole
/// recording is then read back through [`ParentChainState::open`],
/// so a Bridge the replay would refuse is refused here.
///
/// The lengths are always read, since a replay consults them every block.
/// Indices past the end record an exclusion proof and read as zero, so a
/// replay can ask for them without a missing-node error.
///
/// On error, nothing is recorded.
pub async fn read_and_record<P: ParentChainProofReader>(
    reader: &P,
    block_hash: B256,
    config: Address,
    request: AccumulatorRequest<'_>,
    preimages: &mut Preimages,
) -> Result<AccumulatorReads, RecordingError> {
    let header = fetch_header(reader, block_hash).await?;

    // Into a scratch map, merged only once every step has passed: each step is
    // all-or-nothing on its own, but a caller collecting many requests into one
    // map needs their composition to be too.
    let mut recorded = Preimages::new();
    record_header(&mut recorded, &header)?;

    let config_slots = [slot(MEL_CONFIG_BRIDGE_SLOT)];
    let proof = reader
        .account_proof(config, config_slots.to_vec(), header.hash)
        .await?;
    record_trie_storage_proof(&mut recorded, &header, config, &config_slots, &proof)?;
    let bridge = BlockStateDb::open(&mut recorded, block_hash)
        .map_err(ReadError::from)
        .and_then(|mut db| bridge_address(&mut db, config))
        .map_err(RecordingError::ReadBack)?;

    let slots = request.slots();
    let proof = reader
        .account_proof(bridge, slots.clone(), header.hash)
        .await?;
    record_trie_storage_proof(&mut recorded, &header, bridge, &slots, &proof)?;

    // Answer from the recording, as a replay would, so the two cannot disagree.
    let reads = ParentChainState::open(&mut recorded, block_hash, config)
        .and_then(|mut replay| request.read(&mut replay))
        .map_err(RecordingError::ReadBack)?;

    merge(preimages, recorded);
    Ok(reads)
}

/// The header of `block_hash`, refusing one for any other block.
async fn fetch_header<P: ParentChainProofReader>(
    reader: &P,
    block_hash: B256,
) -> Result<Header, RecordingError> {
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
    Ok(header)
}

/// Adds everything in `recorded` to `preimages`.
fn merge(preimages: &mut Preimages, recorded: Preimages) {
    for (preimage_type, bucket) in recorded {
        for (hash, value) in bucket {
            record_preimage(preimages, preimage_type, hash, value);
        }
    }
}

#[cfg(test)]
mod tests {
    use alloy_primitives::{U256, keccak256};
    use alloy_rlp::Decodable;
    use arb_chain_state::{StorageReadError, TrieWalkError};
    use mel0_chain_storage::{
        BRIDGE_DELAYED_INBOX_ACCS_LEN_SLOT, BRIDGE_SEQUENCER_INBOX_ACCS_LEN_SLOT,
        array_element_slot, slot,
        test_utils::{
            AccountFixture, BRIDGE, BRIDGE_CODE_HASH, DEEP_ACCS, MEL_CONFIG, MISSING, StateFixture,
            assert_proven, assert_slot_proven, bridge_fixture, config_account, deep_bridge_fixture,
            deep_delayed_acc, deep_sequencer_acc, header_at, keccak_bucket, word,
        },
    };

    use super::*;
    use crate::{
        MockProofReader, ProofError, ReadError, parent_chain::Result as ParentChainResult,
    };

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
            )
            .with_code_hash(BRIDGE_CODE_HASH),
            AccountFixture::with_storage(
                Address::repeat_byte(0xc0),
                [(B256::repeat_byte(0x01), U256::from(1))],
            ),
            config_account(BRIDGE),
        ])
    }

    /// The config's proof of its Bridge slot, as a node serves it.
    fn config_proof(fixture: &StateFixture) -> alloy_rpc_types_eth::EIP1186AccountProofResponse {
        fixture.eip1186_response(MEL_CONFIG, &[slot(MEL_CONFIG_BRIDGE_SLOT)])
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
        mock.with_header(header(fixture))
            .with_proof(header(fixture).hash, config_proof(fixture))
            .with_proof(
                header(fixture).hash,
                fixture.eip1186_response(BRIDGE, &slots),
            );
        mock
    }

    #[tokio::test]
    async fn recorded_preimages_carry_a_replay_to_every_value() {
        let fixture = fixture();
        let reader = reader(&fixture);
        let mut preimages = Preimages::new();

        read_and_record(
            &reader,
            block_hash(&fixture),
            MEL_CONFIG,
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

        // The config's Bridge slot, which is how a replay finds the Bridge.
        assert_slot_proven(
            &nodes,
            fixture.storage_root(MEL_CONFIG),
            slot(MEL_CONFIG_BRIDGE_SLOT),
            Some(U256::from_be_slice(BRIDGE.as_slice())),
        );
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
    async fn reads_the_config_then_every_bridge_slot_from_the_pinned_block() {
        let fixture = fixture();
        let reader = reader(&fixture);
        let mut preimages = Preimages::new();

        read_and_record(
            &reader,
            block_hash(&fixture),
            MEL_CONFIG,
            AccumulatorRequest {
                delayed: &[DELAYED_INDEX],
                sequencer: &[BATCH_INDEX],
            },
            &mut preimages,
        )
        .await
        .unwrap();

        // The config's slot first, then the Bridge it names: the Bridge is
        // never asked of the node.
        let calls = reader.proof_calls();
        assert_eq!(
            calls.len(),
            2,
            "one proof for the config, one for the Bridge"
        );
        assert!(
            calls
                .iter()
                .all(|call| call.block_hash == block_hash(&fixture))
        );
        assert_eq!(calls[0].address, MEL_CONFIG);
        assert_eq!(calls[0].keys, vec![slot(MEL_CONFIG_BRIDGE_SLOT)]);
        assert_eq!(calls[1].address, BRIDGE);
        assert_eq!(
            calls[1].keys,
            vec![
                slot(BRIDGE_DELAYED_INBOX_ACCS_LEN_SLOT),
                slot(BRIDGE_SEQUENCER_INBOX_ACCS_LEN_SLOT),
                array_element_slot(BRIDGE_DELAYED_INBOX_ACCS_LEN_SLOT, DELAYED_INDEX),
                array_element_slot(BRIDGE_SEQUENCER_INBOX_ACCS_LEN_SLOT, BATCH_INDEX),
            ]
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

    struct RoundTrip {
        name: &'static str,
        delayed: &'static [u64],
        sequencer: &'static [u64],
        want: AccumulatorReads,
    }

    /// Each slot `reads` answers, paired with the value it read.
    fn read_slots(reads: &AccumulatorReads) -> Vec<(B256, U256)> {
        let element = |len_slot, (index, acc): (&u64, &B256)| {
            (
                array_element_slot(len_slot, *index),
                U256::from_be_bytes(acc.0),
            )
        };
        [
            (
                slot(BRIDGE_DELAYED_INBOX_ACCS_LEN_SLOT),
                U256::from(reads.delayed_count),
            ),
            (
                slot(BRIDGE_SEQUENCER_INBOX_ACCS_LEN_SLOT),
                U256::from(reads.batch_count),
            ),
        ]
        .into_iter()
        .chain(
            reads
                .delayed_accs
                .iter()
                .map(|e| element(BRIDGE_DELAYED_INBOX_ACCS_LEN_SLOT, e)),
        )
        .chain(
            reads
                .sequencer_accs
                .iter()
                .map(|e| element(BRIDGE_SEQUENCER_INBOX_ACCS_LEN_SLOT, e)),
        )
        .collect()
    }

    /// Every request shape a replay can ask for, recorded and then read back
    /// through [`ParentChainState`]. The recorder answers from its own recording, so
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
                delayed: &[],
                sequencer: &[],
                want: reads(&[], &[]),
            },
            RoundTrip {
                name: "in range",
                delayed: &[DELAYED_INDEX],
                sequencer: &[BATCH_INDEX],
                want: reads(
                    &[(DELAYED_INDEX, word(DELAYED_ACC))],
                    &[(BATCH_INDEX, word(BATCH_ACC))],
                ),
            },
            RoundTrip {
                name: "past the end",
                delayed: &[],
                sequencer: &[PAST_END],
                want: reads(&[], &[(PAST_END, B256::ZERO)]),
            },
            RoundTrip {
                name: "straddling the end",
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
                delayed: &[],
                sequencer: &[BATCH_INDEX, BATCH_INDEX],
                want: reads(&[], &[(BATCH_INDEX, word(BATCH_ACC))]),
            },
            RoundTrip {
                name: "uneven lists",
                delayed: &[DELAYED_INDEX],
                sequencer: &[BATCH_INDEX, PAST_END],
                want: reads(
                    &[(DELAYED_INDEX, word(DELAYED_ACC))],
                    &[(BATCH_INDEX, word(BATCH_ACC)), (PAST_END, B256::ZERO)],
                ),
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
            let recorded = read_and_record(
                &reader,
                block_hash(&fixture),
                MEL_CONFIG,
                request,
                &mut preimages,
            )
            .await
            .unwrap_or_else(|err| panic!("{}: recording failed: {err}", case.name));

            let replayed = ParentChainState::open(&mut preimages, block_hash(&fixture), MEL_CONFIG)
                .and_then(|mut replay| request.read(&mut replay))
                .unwrap_or_else(|err| panic!("{}: replay failed: {err}", case.name));

            assert_eq!(recorded, case.want, "{}: recorded", case.name);
            assert_eq!(replayed, case.want, "{}: replayed", case.name);

            // The recording proves every value on its own: a zero by an
            // exclusion proof, never by a missing node.
            let nodes = keccak_bucket(&preimages);
            for (slot, value) in read_slots(&case.want) {
                assert_slot_proven(
                    &nodes,
                    fixture.storage_root(BRIDGE),
                    slot,
                    (!value.is_zero()).then_some(value),
                );
            }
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
        read_and_record(
            &mock,
            block_hash(&fixture),
            MEL_CONFIG,
            request,
            &mut preimages,
        )
        .await
        .unwrap();

        let replayed = ParentChainState::open(&mut preimages, block_hash(&fixture), MEL_CONFIG)
            .and_then(|mut replay| request.read(&mut replay))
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
    async fn a_missing_block_is_reported() {
        let fixture = fixture();
        let reader = reader(&fixture);
        let mut preimages = Preimages::new();

        let err = read_and_record(
            &reader,
            B256::repeat_byte(0xef),
            MEL_CONFIG,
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

        let err = read_and_record(
            &reader,
            claimed,
            MEL_CONFIG,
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
        let err = read_and_record(
            &reader,
            wanted,
            MEL_CONFIG,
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

    #[tokio::test]
    async fn reading_an_index_the_recorder_was_not_asked_for_is_incomplete() {
        let fixture = fixture();
        let reader = reader(&fixture);
        let mut preimages = Preimages::new();
        read_and_record(
            &reader,
            block_hash(&fixture),
            MEL_CONFIG,
            AccumulatorRequest::default(),
            &mut preimages,
        )
        .await
        .unwrap();

        let mut replay =
            ParentChainState::open(&mut preimages, block_hash(&fixture), MEL_CONFIG).unwrap();

        assert_eq!(
            AccumulatorRequest::default()
                .read(&mut replay)
                .unwrap()
                .batch_count,
            BATCH_COUNT
        );
        // The element's own leaf is what was never recorded, not some earlier
        // node: the walk reaches the storage root and stops below it.
        let err = AccumulatorRequest {
            delayed: &[],
            sequencer: &[BATCH_INDEX],
        }
        .read(&mut replay)
        .unwrap_err();
        assert!(matches!(
            &err,
            ReadError::Storage(StorageReadError::SlotUnresolved { slot, source, .. })
                if *slot == array_element_slot(BRIDGE_SEQUENCER_INBOX_ACCS_LEN_SLOT, BATCH_INDEX)
                    && matches!(**source, TrieWalkError::MissingNode { .. })
        ));
    }

    /// The request the config tests make.
    fn config_request() -> AccumulatorRequest<'static> {
        AccumulatorRequest {
            delayed: &[0],
            sequencer: &[0, 1],
        }
    }

    /// A node holding `build()`'s state at its block. `build` is called twice,
    /// so it must be deterministic.
    fn node(build: fn() -> StateFixture) -> (MockProofReader, B256) {
        let fixture = build();
        let header = header(&fixture);
        let block_hash = header.hash;
        let mut mock = MockProofReader::new();
        mock.with_header(header)
            .with_state_fixture(block_hash, build());
        (mock, block_hash)
    }

    /// A config pointing at an account with storage but no code.
    fn config_naming_an_eoa() -> StateFixture {
        StateFixture::build([
            config_account(BRIDGE),
            AccountFixture::with_storage(BRIDGE, [(B256::repeat_byte(0x01), U256::from(5))]),
        ])
    }

    /// A deployed config whose Bridge slot was never set.
    fn config_without_a_bridge() -> StateFixture {
        StateFixture::build([
            AccountFixture::with_storage(MEL_CONFIG, []),
            AccountFixture::with_storage(BRIDGE, [(B256::repeat_byte(0x01), U256::from(5))]),
        ])
    }

    /// A config a replay would refuse is refused while recording, with
    /// nothing recorded; one that names no Bridge stops before fetching one.
    #[tokio::test]
    async fn a_config_the_replay_would_refuse_records_nothing() {
        let cases: [(&str, fn() -> StateFixture, Address, ReadError, usize); 3] = [
            (
                "no account at the config address",
                bridge_fixture,
                MISSING,
                ReadError::ConfigAbsent {
                    config: MISSING,
                    state_root: bridge_fixture().state_root(),
                },
                1,
            ),
            (
                "a config whose Bridge slot was never set",
                config_without_a_bridge,
                MEL_CONFIG,
                ReadError::BridgeAddressIsEmpty { config: MEL_CONFIG },
                1,
            ),
            (
                "a Bridge address holding no code",
                config_naming_an_eoa,
                MEL_CONFIG,
                ReadError::BridgeNotAContract {
                    config: MEL_CONFIG,
                    bridge: BRIDGE,
                },
                2,
            ),
        ];

        for (name, build, config, want, proof_calls) in cases {
            let (reader, block_hash) = node(build);
            let mut preimages = Preimages::new();

            let err = read_and_record(
                &reader,
                block_hash,
                config,
                config_request(),
                &mut preimages,
            )
            .await
            .unwrap_err();

            assert!(
                matches!(&err, RecordingError::ReadBack(got) if *got == want),
                "{name}: {err}"
            );
            assert!(preimages.is_empty(), "{name}");
            assert_eq!(reader.proof_calls().len(), proof_calls, "{name}");
        }
    }

    /// The config proof checks out but the Bridge's cannot be fetched: the
    /// config's nodes, already in the scratch map, must not leak out.
    #[tokio::test]
    async fn a_failed_bridge_fetch_records_nothing_from_the_config() {
        let fixture = bridge_fixture();
        let header = header(&fixture);
        let block_hash = header.hash;
        // Only the config's proof is registered, not the Bridge's, so the second
        // fetch, for the Bridge the config names, is the one that fails.
        let mut reader = MockProofReader::new();
        reader.with_header(header).with_proof(
            block_hash,
            fixture.eip1186_response(MEL_CONFIG, &[slot(MEL_CONFIG_BRIDGE_SLOT)]),
        );
        let mut preimages = Preimages::new();

        let err = read_and_record(
            &reader,
            block_hash,
            MEL_CONFIG,
            config_request(),
            &mut preimages,
        )
        .await
        .unwrap_err();

        assert!(matches!(err, RecordingError::ParentChain(_)));
        assert!(err.to_string().contains("no proof registered"));
        assert!(preimages.is_empty());
        assert_eq!(reader.proof_calls().len(), 2);
    }
}
