// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
use std::collections::HashMap;

use alloy_primitives::B256;

use super::{DaError, DaReader};

/// Builds a fresh [`DaError`] each time a registered failure is read.
///
/// A closure rather than a stored `DaError` because `DaError` isn't `Clone`
/// (it holds boxed trait objects).
type ErrorFactory = Box<dyn Fn() -> DaError + Send + Sync>;

/// An in-memory [`DaReader`] for tests.
///
/// Batches are registered up front with the `with_*` builders, then read back
/// through the trait. Each batch is keyed by the full
/// `(batch_num, batch_block_hash, sequencer_msg)` triple the trait looks it up
/// by, so lookups can happen in any order.
///
/// A batch can be registered as a success (via [`Self::with_batch`]) or as a
/// failure (via [`Self::with_error`] for an arbitrary [`DaError`], or
/// [`Self::with_provider_error`] for the common "fail with this message" case).
/// A batch that was never registered reads back as an empty payload.
#[derive(Default)]
pub struct MockDaReader {
    batches: HashMap<(u64, B256, Vec<u8>), std::result::Result<Vec<u8>, ErrorFactory>>,
}

impl MockDaReader {
    /// Creates an empty reader.
    pub fn new() -> Self {
        Self::default()
    }

    /// Registers the payload recovered for a batch.
    pub fn with_batch(
        &mut self,
        batch_num: u64,
        batch_block_hash: B256,
        sequencer_msg: &[u8],
        payload: Vec<u8>,
    ) -> &mut Self {
        self.batches.insert(
            (batch_num, batch_block_hash, sequencer_msg.to_vec()),
            Ok(payload),
        );
        self
    }

    /// Registers a batch that fails to recover, minting the error from `error`
    /// on each read. Use this to inject any [`DaError`] variant.
    pub fn with_error(
        &mut self,
        batch_num: u64,
        batch_block_hash: B256,
        sequencer_msg: &[u8],
        error: impl Fn() -> DaError + Send + Sync + 'static,
    ) -> &mut Self {
        self.batches.insert(
            (batch_num, batch_block_hash, sequencer_msg.to_vec()),
            Err(Box::new(error)),
        );
        self
    }

    /// Registers a batch that fails to recover with `message` surfaced as a
    /// provider error — the failure shape a real reader produces. A convenience
    /// wrapper over [`Self::with_error`].
    pub fn with_provider_error(
        &mut self,
        batch_num: u64,
        batch_block_hash: B256,
        sequencer_msg: &[u8],
        message: impl Into<String>,
    ) -> &mut Self {
        let message = message.into();
        self.with_error(batch_num, batch_block_hash, sequencer_msg, move || {
            DaError::provider(std::io::Error::other(message.clone()))
        })
    }
}

impl DaReader for MockDaReader {
    fn recover_payload(
        &self,
        batch_num: u64,
        batch_block_hash: B256,
        sequencer_msg: &[u8],
    ) -> Result<Vec<u8>, DaError> {
        match self
            .batches
            .get(&(batch_num, batch_block_hash, sequencer_msg.to_vec()))
        {
            Some(Ok(payload)) => Ok(payload.clone()),
            Some(Err(make_error)) => Err(make_error()),
            None => Ok(Vec::new()),
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    /// The batch coordinates shared across the tests below.
    const BATCH_NUM: u64 = 7;
    fn block_hash() -> B256 {
        B256::repeat_byte(0x11)
    }
    const SEQ_MSG: &[u8] = &[0xde, 0xad, 0xbe, 0xef];

    #[test]
    fn recover_payload_returns_registered_payload() {
        let mut mock = MockDaReader::new();
        mock.with_batch(BATCH_NUM, block_hash(), SEQ_MSG, vec![1, 2, 3]);

        assert_eq!(
            mock.recover_payload(BATCH_NUM, block_hash(), SEQ_MSG)
                .unwrap(),
            vec![1, 2, 3]
        );
    }

    #[test]
    fn with_provider_error_surfaces_as_provider_error() {
        let mut mock = MockDaReader::new();
        mock.with_provider_error(BATCH_NUM, block_hash(), SEQ_MSG, "batch not found");

        let err = mock
            .recover_payload(BATCH_NUM, block_hash(), SEQ_MSG)
            .unwrap_err();
        assert!(matches!(err, DaError::Provider(_)));
        // The registered message is carried through.
        assert!(err.to_string().contains("batch not found"));
    }

    #[test]
    fn with_error_replays_arbitrary_variant() {
        let mut mock = MockDaReader::new();
        // A non-provider variant, to show any DaError can be injected.
        mock.with_error(BATCH_NUM, block_hash(), SEQ_MSG, || {
            DaError::MalformedSequencerMessage("too short".into())
        });

        // Re-read the same batch across calls; the factory mints a fresh error
        // each time.
        for _ in 0..2 {
            let err = mock
                .recover_payload(BATCH_NUM, block_hash(), SEQ_MSG)
                .unwrap_err();
            assert!(matches!(err, DaError::MalformedSequencerMessage(_)));
        }
    }

    #[test]
    fn unregistered_batch_reads_back_empty() {
        let mock = MockDaReader::new();

        assert!(
            mock.recover_payload(BATCH_NUM, block_hash(), SEQ_MSG)
                .unwrap()
                .is_empty()
        );
    }

    #[test]
    fn batches_are_keyed_on_the_full_triple() {
        let mut mock = MockDaReader::new();
        mock.with_batch(BATCH_NUM, block_hash(), SEQ_MSG, vec![1]);

        // Any coordinate off by one misses the registered batch.
        assert!(
            mock.recover_payload(BATCH_NUM + 1, block_hash(), SEQ_MSG)
                .unwrap()
                .is_empty()
        );
        assert!(
            mock.recover_payload(BATCH_NUM, B256::ZERO, SEQ_MSG)
                .unwrap()
                .is_empty()
        );
        assert!(
            mock.recover_payload(BATCH_NUM, block_hash(), &[0x00])
                .unwrap()
                .is_empty()
        );
    }
}
