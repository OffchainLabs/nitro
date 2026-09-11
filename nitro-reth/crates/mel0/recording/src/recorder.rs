// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
//! Recording the preimages a replay needs to read the inbox accumulators.

use std::sync::Mutex;

use alloy_primitives::{Address, B256};
use alloy_rpc_types_eth::Header;
use mel0_chain_storage::{
    BRIDGE_DELAYED_INBOX_ACCS_LEN_SLOT, BRIDGE_SEQUENCER_INBOX_ACCS_LEN_SLOT, ChainStorageFetcher,
    Preimages, array_element_slot, record_header_preimage, slot_key, slot_value_to_u64,
    verify_and_record_proof,
};

use crate::{RecordingError, parent_chain::ParentChainProofReader};

/// What one accumulator recording read off the Bridge.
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

/// Records everything a replay needs to read the Bridge accumulators as of the
/// block with hash `block_hash`: the block header, the Bridge account, both
/// array lengths, and the requested elements of each array.
///
/// The block is named by hash because that is what a replay is given: it
/// resolves the header from the hash and takes the state root from there.
///
/// The lengths are always read, because a replay consults them on every block
/// to know how far each array runs; leaving them out would strand it. Indices
/// past the end are not rejected — they record an exclusion proof and read as
/// zero, which is exactly how a replay learns the array ended.
///
/// Every slot goes into a single `eth_getProof`, so the account proof is
/// fetched and recorded once rather than once per slot.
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
    // Ask the header itself which block it is, rather than trusting that the
    // node answered with the one requested.
    if header.hash != block_hash {
        return Err(RecordingError::WrongHeader {
            requested: block_hash,
            returned: header.hash,
        });
    }

    record_accumulator_access_at(
        reader,
        &header,
        bridge,
        sequencer_indices,
        delayed_indices,
        preimages,
    )
    .await
}

/// As [`record_accumulator_access`], for a caller that already holds the header.
pub async fn record_accumulator_access_at<P: ParentChainProofReader>(
    reader: &P,
    header: &Header,
    bridge: Address,
    sequencer_indices: &[u64],
    delayed_indices: &[u64],
    preimages: &mut Preimages,
) -> Result<AccumulatorReads, RecordingError> {
    record_header_preimage(preimages, header)?;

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

    let values = fetch_and_record(
        reader,
        header.hash,
        header.inner.state_root,
        bridge,
        &slots,
        preimages,
    )
    .await?;

    let delayed_end = 2 + delayed_indices.len();
    Ok(AccumulatorReads {
        delayed_count: slot_value_to_u64(values[0]),
        batch_count: slot_value_to_u64(values[1]),
        delayed_accs: values[2..delayed_end].to_vec(),
        sequencer_accs: values[delayed_end..].to_vec(),
    })
}

/// Fetches `slots` in one proof, checks it against `state_root`, records its
/// nodes, and returns one value per slot.
async fn fetch_and_record<P: ParentChainProofReader>(
    reader: &P,
    block_hash: B256,
    state_root: B256,
    account: Address,
    slots: &[B256],
    preimages: &mut Preimages,
) -> Result<Vec<B256>, RecordingError> {
    let proof = reader
        .account_proof(account, slots.to_vec(), block_hash)
        .await?;
    Ok(verify_and_record_proof(
        preimages, state_root, account, slots, &proof,
    )?)
}

/// A [`ChainStorageFetcher`] that records what it reads, pinned to one
/// parent-chain block.
pub struct ChainStorageRecorder<'a, P> {
    reader: &'a P,
    block_hash: B256,
    state_root: B256,
    // `storage_at` takes `&self`, so the map needs interior mutability.
    preimages: &'a Mutex<Preimages>,
}

impl<'a, P: ParentChainProofReader> ChainStorageRecorder<'a, P> {
    /// Records reads taken as of `header`, into `preimages`.
    ///
    /// Recording `header` is part of constructing the recorder, not something
    /// the caller is left to remember: every read below is rooted in this
    /// header's state root, so without it the preimages have nothing to be
    /// anchored to and a replay handed them could not begin.
    pub fn new(
        reader: &'a P,
        header: &Header,
        preimages: &'a Mutex<Preimages>,
    ) -> Result<Self, RecordingError> {
        let recorder = Self {
            reader,
            block_hash: header.hash,
            state_root: header.inner.state_root,
            preimages,
        };
        record_header_preimage(&mut recorder.lock(), header)?;
        Ok(recorder)
    }

    /// Reads several slots of one account in a single proof.
    ///
    /// The fetch happens before the lock is taken, and the map is only ever
    /// added to — never removed and put back. So concurrent reads accumulate
    /// instead of overwriting each other, and dropping this future part-way
    /// (a timeout, a `select!`) costs at most the reads it was making.
    pub async fn storage_slots(
        &self,
        account: Address,
        slots: &[B256],
    ) -> Result<Vec<B256>, RecordingError> {
        let proof = self
            .reader
            .account_proof(account, slots.to_vec(), self.block_hash)
            .await?;

        let mut preimages = self.lock();
        Ok(verify_and_record_proof(
            &mut preimages,
            self.state_root,
            account,
            slots,
            &proof,
        )?)
    }

    /// The map holds plain data with no invariant a panic could break, so a
    /// poisoned lock is recovered rather than propagated — otherwise one failed
    /// read would turn every later one into a panic.
    fn lock(&self) -> std::sync::MutexGuard<'_, Preimages> {
        self.preimages
            .lock()
            .unwrap_or_else(|poisoned| poisoned.into_inner())
    }
}

#[async_trait::async_trait]
impl<P: ParentChainProofReader> ChainStorageFetcher for ChainStorageRecorder<'_, P> {
    type Error = RecordingError;

    async fn storage_at(&self, account: Address, slot: B256) -> Result<B256, Self::Error> {
        let mut values = self.storage_slots(account, &[slot]).await?;
        Ok(values.pop().expect("one value per requested slot"))
    }
}

#[cfg(test)]
mod tests {
    use alloy_primitives::{U256, keccak256};
    use mel0_chain_storage::test_utils::{
        AccountFixture, StateFixture, assert_proven, keccak_bucket,
    };

    use super::*;
    use crate::{MockProofReader, parent_chain::Result as ParentChainResult};

    const BRIDGE: Address = Address::repeat_byte(0xb0);
    const BLOCK_NUMBER: u64 = 1234;

    /// Wraps a reader so every call suspends, giving other tasks a chance to
    /// interleave and letting a caller drop the future mid-flight.
    struct Suspending(MockProofReader);

    #[async_trait::async_trait]
    impl ParentChainProofReader for Suspending {
        async fn header_by_hash(&self, hash: B256) -> ParentChainResult<Option<Header>> {
            tokio::task::yield_now().await;
            self.0.header_by_hash(hash).await
        }

        async fn account_proof(
            &self,
            address: Address,
            keys: Vec<B256>,
            block_hash: B256,
        ) -> ParentChainResult<alloy_rpc_types_eth::EIP1186AccountProofResponse> {
            tokio::task::yield_now().await;
            let proof = self.0.account_proof(address, keys, block_hash).await;
            tokio::task::yield_now().await;
            proof
        }
    }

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

    /// A header pinned to the fixture's state, whose hash matches its own
    /// encoding, as a real one does.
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

    /// The hash the fixture's block is known by — what a replay would be given.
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

    /// The point of recording: a replay can get from the pinned header to every
    /// value using the recorded preimages alone.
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
        let fixture = fixture();
        let reader = reader(&fixture);
        let header = header(&fixture);
        reader.set_error(Some("boom"));
        let mut preimages = Preimages::new();

        let err =
            record_accumulator_access_at(&reader, &header, BRIDGE, &[4], &[2], &mut preimages)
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
        let reader = reader(&fixture);
        let mut header = header(&fixture);
        header.hash = B256::repeat_byte(0x66);
        let mut preimages = Preimages::new();

        let err = record_accumulator_access_at(&reader, &header, BRIDGE, &[], &[], &mut preimages)
            .await
            .unwrap_err();

        assert!(matches!(err, RecordingError::ChainStorage(_)));
        assert!(preimages.is_empty());
        assert!(reader.proof_calls().is_empty());
    }

    #[tokio::test]
    async fn the_fetcher_reads_one_slot_and_records_it() {
        let fixture = fixture();
        let reader = reader(&fixture);
        let header = header(&fixture);
        let preimages = Mutex::new(Preimages::new());
        let recorder = ChainStorageRecorder::new(&reader, &header, &preimages).unwrap();

        let slot = slot_key(BRIDGE_SEQUENCER_INBOX_ACCS_LEN_SLOT);
        let value = recorder.storage_at(BRIDGE, slot).await.unwrap();

        assert_eq!(slot_value_to_u64(value), 5);
        assert_proven(
            &keccak_bucket(&preimages.into_inner().unwrap()),
            fixture.storage_root(BRIDGE),
            keccak256(slot),
            Some(alloy_rlp::encode(U256::from(5))),
        );
    }

    #[tokio::test]
    async fn the_fetcher_accumulates_across_reads() {
        let fixture = fixture();
        let reader = reader(&fixture);
        let header = header(&fixture);
        let preimages = Mutex::new(Preimages::new());
        let recorder = ChainStorageRecorder::new(&reader, &header, &preimages).unwrap();

        recorder
            .storage_at(BRIDGE, slot_key(BRIDGE_DELAYED_INBOX_ACCS_LEN_SLOT))
            .await
            .unwrap();
        recorder
            .storage_at(
                BRIDGE,
                array_element_slot(BRIDGE_SEQUENCER_INBOX_ACCS_LEN_SLOT, 4),
            )
            .await
            .unwrap();

        let nodes = keccak_bucket(&preimages.into_inner().unwrap());
        let storage_root = fixture.storage_root(BRIDGE);
        assert_proven(
            &nodes,
            storage_root,
            keccak256(slot_key(BRIDGE_DELAYED_INBOX_ACCS_LEN_SLOT)),
            Some(alloy_rlp::encode(U256::from(3))),
        );
        assert_proven(
            &nodes,
            storage_root,
            keccak256(array_element_slot(BRIDGE_SEQUENCER_INBOX_ACCS_LEN_SLOT, 4)),
            Some(alloy_rlp::encode(U256::from(0xacc4))),
        );
    }

    /// The hash identifies the block, so a node answering with a different one
    /// — a perfectly valid block, just not the one asked for — must be refused
    /// before anything is read against its state.
    #[tokio::test]
    async fn a_header_for_another_block_is_refused() {
        /// Answers every header lookup with the one block it holds, and counts
        /// proof fetches so the test can show none were made.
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

    /// A header that does not hash to the hash it claims is a different fault,
    /// caught when it is recorded.
    #[tokio::test]
    async fn a_header_that_lies_about_its_own_hash_is_refused() {
        let fixture = fixture();
        let wanted = B256::repeat_byte(0x5a);

        // Registered under `wanted`, so the block identity check passes, but
        // its bytes hash to something else.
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

    /// The two arrays are sliced out of one flat list of values, so their
    /// boundary is only pinned when the two index lists differ in length.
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

        // One delayed index, three sequencer indices: a boundary that only
        // lands correctly if it is taken from the delayed list's length.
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

    /// Recording must only ever add to the shared map. Abandoning a read
    /// half-way must not cost the reads that already finished.
    #[tokio::test]
    async fn abandoning_a_read_keeps_what_was_already_recorded() {
        let fixture = fixture();
        let reader = Suspending(reader(&fixture));
        let header = header(&fixture);
        let preimages = Mutex::new(Preimages::new());
        let recorder = ChainStorageRecorder::new(&reader, &header, &preimages).unwrap();

        let len_slot = slot_key(BRIDGE_SEQUENCER_INBOX_ACCS_LEN_SLOT);
        recorder.storage_at(BRIDGE, len_slot).await.unwrap();
        let recorded = keccak_bucket(&preimages.lock().unwrap()).len();
        assert!(recorded > 0);

        // Drop a second read while it is suspended mid-flight.
        let abandoned = recorder.storage_at(
            BRIDGE,
            array_element_slot(BRIDGE_SEQUENCER_INBOX_ACCS_LEN_SLOT, 4),
        );
        let abandoned = std::pin::pin!(abandoned);
        assert!(
            futures_poll_once(abandoned).is_none(),
            "the read should still be in flight"
        );

        let nodes = keccak_bucket(&preimages.lock().unwrap());
        assert_eq!(nodes.len(), recorded, "the finished read must survive");
        assert_proven(
            &nodes,
            fixture.storage_root(BRIDGE),
            keccak256(len_slot),
            Some(alloy_rlp::encode(U256::from(5))),
        );
    }

    /// The fetcher hands out `&self`, so it advertises concurrent use; reads
    /// that overlap must both land.
    #[tokio::test]
    async fn overlapping_reads_both_land() {
        let fixture = fixture();
        let reader = Suspending(reader(&fixture));
        let header = header(&fixture);
        let preimages = Mutex::new(Preimages::new());
        let recorder = ChainStorageRecorder::new(&reader, &header, &preimages).unwrap();

        let len_slot = slot_key(BRIDGE_DELAYED_INBOX_ACCS_LEN_SLOT);
        let elem_slot = array_element_slot(BRIDGE_SEQUENCER_INBOX_ACCS_LEN_SLOT, 4);
        let (a, b) = tokio::join!(
            recorder.storage_at(BRIDGE, len_slot),
            recorder.storage_at(BRIDGE, elem_slot),
        );
        assert_eq!(slot_value_to_u64(a.unwrap()), 3);
        assert_eq!(slot_value_to_u64(b.unwrap()), 0xacc4);

        // Both reads' nodes are present, not just the last writer's.
        let nodes = keccak_bucket(&preimages.into_inner().unwrap());
        let storage_root = fixture.storage_root(BRIDGE);
        assert_proven(
            &nodes,
            storage_root,
            keccak256(len_slot),
            Some(alloy_rlp::encode(U256::from(3))),
        );
        assert_proven(
            &nodes,
            storage_root,
            keccak256(elem_slot),
            Some(alloy_rlp::encode(U256::from(0xacc4))),
        );
    }

    /// Polls a future once, returning its output only if it is already ready.
    fn futures_poll_once<F: Future>(mut future: std::pin::Pin<&mut F>) -> Option<F::Output> {
        use std::task::{Context, Poll, RawWaker, RawWakerVTable, Waker};

        const VTABLE: RawWakerVTable = RawWakerVTable::new(
            |_| RawWaker::new(std::ptr::null(), &VTABLE),
            |_| {},
            |_| {},
            |_| {},
        );
        // Safety: the vtable's operations are all no-ops on a null pointer.
        let waker = unsafe { Waker::from_raw(RawWaker::new(std::ptr::null(), &VTABLE)) };
        match future.as_mut().poll(&mut Context::from_waker(&waker)) {
            Poll::Ready(output) => Some(output),
            Poll::Pending => None,
        }
    }
}
