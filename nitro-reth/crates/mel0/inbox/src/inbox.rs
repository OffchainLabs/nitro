// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
//! MEL0's inbox backend.

use std::io;

use alloy_primitives::B256;
use arb_chain_state::PreimageResolver;
use arb_inbox::backend::InboxBackend;
use arbos_types::{L1IncomingMessage, parse_incoming_l1_message};
use mel0_chain_storage::{MessageReadError, ParentChainState, delayed_message, sequencer_message};

/// The inbox could not serve a read.
#[derive(Debug, thiserror::Error)]
pub enum InboxError {
    #[error(transparent)]
    Read(#[from] MessageReadError),

    /// Unreachable today: `delayed_message` re-serializes a valid message; kept for stored bytes.
    #[error("delayed message {seq_num} does not parse: {source}")]
    MalformedDelayedMessage { seq_num: u64, source: io::Error },

    /// The fill's fetcher returns `io::Result`, so a failed batch read arrives as text.
    #[error("delayed message {seq_num}: {source}")]
    BatchGasFields { seq_num: u64, source: io::Error },

    #[error("invalid batch fetch request {requested}, max {position}")]
    BatchPastPosition { requested: u64, position: u64 },
}

/// MEL0's counterpart to arb-replay's `WavmInbox`: the same `InboxBackend`,
/// but serving bytes proven from parent-chain state instead of the
/// `readInboxMessage` / `readDelayedInboxMessage` host calls.
#[derive(Debug)]
pub struct Mel0Inbox<'a, R> {
    state: &'a mut ParentChainState<R>,
    /// The global state's inbox position, kept here rather than in wavmio because the
    /// resolver may hold the oracle; the driver writes it back after popping.
    position: u64,
    /// The global state's position within message, likewise.
    position_within_message: u64,
}

impl<'a, R: PreimageResolver> Mel0Inbox<'a, R> {
    pub fn new(
        state: &'a mut ParentChainState<R>,
        position: u64,
        position_within_message: u64,
    ) -> Self {
        Self {
            state,
            position,
            position_within_message,
        }
    }

    /// Go's replay `batchFetcher`: refuses a batch past the inbox position.
    pub fn fetch_batch(&mut self, batch_num: u64) -> Result<Vec<u8>, InboxError> {
        if batch_num > self.position {
            return Err(InboxError::BatchPastPosition {
                requested: batch_num,
                position: self.position,
            });
        }
        Ok(sequencer_message(self.state, batch_num)?)
    }
}

impl<R: PreimageResolver> InboxBackend for Mel0Inbox<'_, R> {
    type Error = InboxError;

    /// Zero block hash, as in Go: only the blob reader takes it, and ignores it.
    fn peek_sequencer_inbox(&mut self) -> Result<(Vec<u8>, B256), InboxError> {
        Ok((sequencer_message(self.state, self.position)?, B256::ZERO))
    }

    fn sequencer_inbox_position(&mut self) -> u64 {
        self.position
    }

    fn advance_sequencer_inbox(&mut self) {
        self.position += 1;
    }

    fn position_within_message(&mut self) -> u64 {
        self.position_within_message
    }

    fn set_position_within_message(&mut self, position: u64) {
        self.position_within_message = position;
    }

    /// As Go's `ParseIncomingL1Message`: a report's batch is fetched with no bound.
    fn read_delayed_inbox(&mut self, seq_num: u64) -> Result<L1IncomingMessage, InboxError> {
        let bytes = delayed_message(self.state, seq_num)?;
        let mut msg = parse_incoming_l1_message(&bytes)
            .map_err(|source| InboxError::MalformedDelayedMessage { seq_num, source })?;
        msg.fill_in_batch_gas_fields(|batch| {
            sequencer_message(self.state, batch).map_err(io::Error::other)
        })
        .map_err(|source| InboxError::BatchGasFields { seq_num, source })?;
        Ok(msg)
    }
}

#[cfg(test)]
mod tests {
    use arb_chain_state::Preimages;
    use arb_da_provider::DaReaderRegistry;
    use arb_inbox::{DEFAULT_MAX_UNCOMPRESSED_BATCH_SIZE, mux::InboxMultiplexer};
    use arbos_types::{BATCH_POSTER_ADDRESS, get_data_stats, legacy_cost_for_stats};
    use mel0_chain_storage::{
        ParentChainState,
        test_utils::{InboxFixture, MEL_CONFIG},
    };

    use super::*;
    use crate::fixtures::{batch, batch_posting_report, delayed_message, l2_batch};

    /// Delayed 0 and 1, batch 0 reading both, delayed 2 reporting batch 0, batch 1.
    fn inbox() -> InboxFixture {
        let mut inbox = InboxFixture::default();
        for i in 0..2 {
            inbox.push_delayed_message(delayed_message(i).serialize());
        }
        inbox.push_batch(batch(0, 2));
        inbox.push_delayed_message(batch_posting_report(2, &inbox.batches[0], 0).serialize());
        inbox.push_batch(batch(1, 3));
        inbox
    }

    fn reader(inbox: &InboxFixture) -> ParentChainState<Preimages> {
        let (preimages, block_hash) = inbox.record();
        ParentChainState::open(preimages, block_hash, MEL_CONFIG).unwrap()
    }

    fn debug(msg: &L1IncomingMessage) -> String {
        format!("{msg:?}")
    }

    #[test]
    fn peek_sequencer_inbox_returns_each_batch_with_a_zero_block_hash() {
        let inbox = inbox();
        let mut state = reader(&inbox);
        let mut backend = Mel0Inbox::new(&mut state, 0, 0);

        for (n, batch) in inbox.batches.iter().enumerate() {
            assert_eq!(backend.sequencer_inbox_position(), n as u64);
            assert_eq!(
                backend.peek_sequencer_inbox().unwrap(),
                (batch.clone(), B256::ZERO)
            );
            backend.advance_sequencer_inbox();
        }

        assert!(matches!(
            backend.peek_sequencer_inbox().unwrap_err(),
            InboxError::Read(MessageReadError::BatchNotFound { index: 2 })
        ));
    }

    #[test]
    fn read_delayed_inbox_fills_a_batch_posting_report_from_its_batch() {
        let inbox = inbox();
        let mut state = reader(&inbox);
        let mut backend = Mel0Inbox::new(&mut state, 0, 0);

        let report = backend.read_delayed_inbox(2).unwrap();

        let stats = get_data_stats(&inbox.batches[0]);
        assert_eq!(report.batch_data_stats, Some(stats));
        assert_eq!(
            report.legacy_batch_gas_cost,
            Some(legacy_cost_for_stats(&stats))
        );
    }

    #[test]
    fn read_delayed_inbox_returns_batch_gas_fields_error_for_an_unposted_batch() {
        let mut inbox = inbox();
        inbox.push_delayed_message(batch_posting_report(3, &batch(2, 0), 2).serialize());
        let mut state = reader(&inbox);
        let mut backend = Mel0Inbox::new(&mut state, 0, 0);

        let err = backend.read_delayed_inbox(3).unwrap_err();

        assert!(matches!(err, InboxError::BatchGasFields { seq_num: 3, .. }));
        assert!(err.to_string().ends_with(&format!(
            "failed to fetch batch mentioned by batch posting report: {}",
            MessageReadError::BatchNotFound { index: 2 }
        )));
    }

    #[test]
    fn fetch_batch_refuses_a_batch_past_the_inbox_position() {
        let inbox = inbox();
        let mut state = reader(&inbox);
        let mut backend = Mel0Inbox::new(&mut state, 1, 0);

        assert_eq!(backend.fetch_batch(0).unwrap(), inbox.batches[0]);
        assert_eq!(backend.fetch_batch(1).unwrap(), inbox.batches[1]);
        let err = backend.fetch_batch(2).unwrap_err();
        assert!(matches!(
            err,
            InboxError::BatchPastPosition {
                requested: 2,
                position: 1
            }
        ));
        assert_eq!(err.to_string(), "invalid batch fetch request 2, max 1");
    }

    /// The multiplexer pops a batch's L2 message, then the delayed message it owes.
    #[tokio::test]
    async fn inbox_multiplexer_pops_through_mel0_inbox() {
        let mut inbox = InboxFixture::default();
        inbox.push_delayed_message(delayed_message(0).serialize());
        inbox.push_batch(l2_batch(b"hello l2", 1));
        let mut state = reader(&inbox);
        let da = DaReaderRegistry::new();
        let mut mux = InboxMultiplexer::new(
            Mel0Inbox::new(&mut state, 0, 0),
            0,
            &da,
            DEFAULT_MAX_UNCOMPRESSED_BATCH_SIZE,
        );

        let l2 = mux.pop().await.unwrap();
        assert_eq!(l2.message.header.poster, BATCH_POSTER_ADDRESS);
        assert_eq!(l2.message.l2_msg.as_ref(), b"hello l2");
        assert_eq!(l2.delayed_messages_read, 0);
        // Between pops, as Go's replay fills a popped report's gas fields.
        assert_eq!(mux.backend_mut().fetch_batch(0).unwrap(), inbox.batches[0]);
        assert!(matches!(
            mux.backend_mut().fetch_batch(1).unwrap_err(),
            InboxError::BatchPastPosition {
                requested: 1,
                position: 0
            }
        ));

        let delayed = mux.pop().await.unwrap();
        assert_eq!(
            debug(&delayed.message),
            debug(&parse_incoming_l1_message(&inbox.delayed_messages[0]).unwrap())
        );
        assert_eq!(delayed.delayed_messages_read, 1);
        // The batch is done, so the cursor is on the next one.
        assert_eq!(mux.backend_mut().sequencer_inbox_position(), 1);
        assert_eq!(mux.backend_mut().position_within_message(), 0);
        drop(mux);
        // The driver still holds the state once the multiplexer is gone.
        assert_eq!(state.config(), MEL_CONFIG);
    }
}
