// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

use alloy_primitives::U256;
use alloy_rlp::Decodable;
use arb_da_provider::DaReaderSource;
use arbos_types::{
    BATCH_POSTER_ADDRESS, L1_MESSAGE_TYPE_L2_MESSAGE, L1IncomingMessage, L1IncomingMessageHeader,
    MAX_L2_MESSAGE_SIZE, MessageWithMetadata, invalid_l1_message,
};
use num_enum::TryFromPrimitive;
use tracing::{error, info, warn};

use crate::{
    InvalidSequencerMessage, SequencerMessage, backend::InboxBackend,
    sequencer_message::decompress_brotli,
};

/// Byte prefixing each batch segment.
#[derive(Clone, Copy, Debug, PartialEq, Eq, TryFromPrimitive)]
#[repr(u8)]
enum BatchSegmentKind {
    L2Message = 0,
    L2MessageBrotli = 1,
    DelayedMessages = 2,
    AdvanceTimestamp = 3,
    AdvanceL1BlockNumber = 4,
}

/// Stand-in segment for delayed messages owed past the batch's last real
/// segment.
const VIRTUAL_DELAYED_MESSAGE_SEGMENT: &[u8] = &[BatchSegmentKind::DelayedMessages as u8];

/// Errors for the [`InboxMultiplexer`]
#[derive(Debug, thiserror::Error)]
pub enum MultiplexerError<E> {
    #[error("inbox backend: {0}")]
    Backend(E),
    #[error(transparent)]
    Parse(#[from] InvalidSequencerMessage),
}

/// Streams the sequencer and delayed inboxes as individual L1 messages.
///
/// Port of Go's `inboxMultiplexer` (`arbstate/inbox.go:211`).
pub struct InboxMultiplexer<'a, B: InboxBackend> {
    backend: B,
    da_reader_source: &'a dyn DaReaderSource,
    delayed_messages_read: u64,
    max_uncompressed_batch_size: usize,

    cached_sequencer_message: Option<SequencerMessage>,
    cached_sequencer_message_num: u64,
    cached_segment_num: u64,
    cached_segment_timestamp: u64,
    cached_segment_block_number: u64,
    cached_sub_message_number: u64,
}

impl<'a, B: InboxBackend> InboxMultiplexer<'a, B> {
    pub fn new(
        backend: B,
        delayed_messages_read: u64,
        da_reader_source: &'a dyn DaReaderSource,
        max_uncompressed_batch_size: usize,
    ) -> Self {
        Self {
            backend,
            delayed_messages_read,
            da_reader_source,
            max_uncompressed_batch_size,
            cached_sequencer_message: None,
            cached_sequencer_message_num: 0,
            cached_segment_num: 0,
            cached_segment_timestamp: 0,
            cached_segment_block_number: 0,
            cached_sub_message_number: 0,
        }
    }

    /// Returns the next message and advances past it.
    pub async fn pop(&mut self) -> Result<MessageWithMetadata, MultiplexerError<B::Error>> {
        if self.cached_sequencer_message.is_none() {
            let (bytes, batch_block_hash) = self
                .backend
                .peek_sequencer_inbox()
                .map_err(MultiplexerError::Backend)?;
            self.cached_sequencer_message_num = self.backend.sequencer_inbox_position();
            self.cached_sequencer_message = Some(
                SequencerMessage::parse(
                    &bytes,
                    self.cached_sequencer_message_num,
                    batch_block_hash,
                    self.max_uncompressed_batch_size,
                    self.da_reader_source,
                )
                .await?,
            );
        }
        let result = self.get_next_msg();
        // Advance before inspecting the result (Go advances even on error).
        if self.is_cached_segment_last() {
            self.advance_sequencer_msg();
        } else {
            self.advance_sub_msg();
        }
        match result? {
            Some(msg) => Ok(msg),
            None => Ok(MessageWithMetadata {
                message: invalid_l1_message(),
                delayed_messages_read: self.delayed_messages_read,
            }),
        }
    }

    pub fn delayed_messages_read(&self) -> u64 {
        self.delayed_messages_read
    }

    /// The backend, for reads between pops such as Go's replay `batchFetcher`.
    pub fn backend_mut(&mut self) -> &mut B {
        &mut self.backend
    }

    /// Reads the message at the backend's position within the cached batch.
    ///
    /// `Ok(None)` means the segment was garbage.
    fn get_next_msg(&mut self) -> Result<Option<MessageWithMetadata>, MultiplexerError<B::Error>> {
        let target_sub_message = self.backend.position_within_message();
        let seq_msg = self
            .cached_sequencer_message
            .as_ref()
            .expect("pop fills the cache before get_next_msg");
        let mut segment_num = self.cached_segment_num as usize;
        let mut timestamp = self.cached_segment_timestamp;
        let mut block_number = self.cached_segment_block_number;
        let mut sub_message_number = self.cached_sub_message_number;

        // Walk to the target submessage, applying advance segments on the way.
        while let Some(segment) = seq_msg.segments.get(segment_num) {
            let Some(&kind_byte) = segment.first() else {
                segment_num += 1;
                continue;
            };
            let kind = BatchSegmentKind::try_from(kind_byte).ok();
            if matches!(
                kind,
                Some(BatchSegmentKind::AdvanceTimestamp | BatchSegmentKind::AdvanceL1BlockNumber)
            ) {
                match u64::decode(&mut &segment[1..]) {
                    Ok(advancing) if kind == Some(BatchSegmentKind::AdvanceTimestamp) => {
                        timestamp = timestamp.wrapping_add(advancing);
                    }
                    Ok(advancing) => block_number = block_number.wrapping_add(advancing),
                    Err(error) => warn!("Error parsing sequencer advancing segment: {error}"),
                }
                segment_num += 1;
            } else if sub_message_number < target_sub_message {
                segment_num += 1;
                sub_message_number += 1;
            } else {
                break;
            }
        }
        self.cached_segment_num = segment_num as u64;
        self.cached_segment_timestamp = timestamp;
        self.cached_segment_block_number = block_number;
        self.cached_sub_message_number = sub_message_number;

        let timestamp = clamp(timestamp, seq_msg.min_timestamp, seq_msg.max_timestamp);
        let block_number = clamp(block_number, seq_msg.min_l1_block, seq_msg.max_l1_block);

        let segment: &[u8] = match seq_msg.segments.get(segment_num) {
            Some(segment) => segment,
            None => {
                warn!(
                    "Reading virtual delayed message segment: delayed_messages_read {}, after_delayed_messages {}",
                    self.delayed_messages_read, seq_msg.after_delayed_messages
                );
                VIRTUAL_DELAYED_MESSAGE_SEGMENT
            }
        };
        let Some((&kind_byte, payload)) = segment.split_first() else {
            error!("Empty sequencer message segment {segment_num}");
            return Ok(None);
        };
        match BatchSegmentKind::try_from(kind_byte).ok() {
            Some(BatchSegmentKind::L2Message | BatchSegmentKind::L2MessageBrotli) => {
                let l2_msg = if kind_byte == BatchSegmentKind::L2MessageBrotli as u8 {
                    match decompress_brotli(payload, MAX_L2_MESSAGE_SIZE) {
                        Ok(decompressed) => decompressed,
                        Err(error) => {
                            info!(
                                "Dropping compressed message at delayed position {}: {error}",
                                self.delayed_messages_read
                            );
                            return Ok(None);
                        }
                    }
                } else {
                    payload.to_vec()
                };
                Ok(Some(MessageWithMetadata {
                    message: L1IncomingMessage {
                        header: L1IncomingMessageHeader {
                            kind: L1_MESSAGE_TYPE_L2_MESSAGE,
                            poster: BATCH_POSTER_ADDRESS,
                            block_number,
                            timestamp,
                            request_id: None,
                            l1_base_fee: Some(U256::ZERO),
                        },
                        l2_msg: l2_msg.into(),
                        legacy_batch_gas_cost: None,
                        batch_data_stats: None,
                    },
                    delayed_messages_read: self.delayed_messages_read,
                }))
            }
            Some(BatchSegmentKind::DelayedMessages) => {
                if self.delayed_messages_read >= seq_msg.after_delayed_messages {
                    if segment_num < seq_msg.segments.len() {
                        warn!(
                            "Attempt to read past batch delayed message count: delayed_messages_read {}, after_delayed_messages {}",
                            self.delayed_messages_read, seq_msg.after_delayed_messages
                        );
                    }
                    Ok(Some(MessageWithMetadata {
                        message: invalid_l1_message(),
                        delayed_messages_read: seq_msg.after_delayed_messages,
                    }))
                } else {
                    let delayed = self
                        .backend
                        .read_delayed_inbox(self.delayed_messages_read)
                        .map_err(MultiplexerError::Backend)?;
                    self.delayed_messages_read += 1;
                    Ok(Some(MessageWithMetadata {
                        message: delayed,
                        delayed_messages_read: self.delayed_messages_read,
                    }))
                }
            }
            Some(BatchSegmentKind::AdvanceTimestamp | BatchSegmentKind::AdvanceL1BlockNumber)
            | None => {
                error!("Bad sequencer message segment kind {kind_byte} at segment {segment_num}");
                Ok(None)
            }
        }
    }

    /// Whether the cached batch has nothing left to yield: all its delayed
    /// messages issued and no message segments past the cursor.
    fn is_cached_segment_last(&self) -> bool {
        let seq_msg = self
            .cached_sequencer_message
            .as_ref()
            .expect("pop fills the cache before is_cached_segment_last");
        if self.delayed_messages_read < seq_msg.after_delayed_messages {
            return false;
        }
        !seq_msg
            .segments
            .iter()
            .skip(self.cached_segment_num as usize + 1)
            .filter_map(|segment| {
                segment
                    .first()
                    .and_then(|&b| BatchSegmentKind::try_from(b).ok())
            })
            .any(|kind| {
                matches!(
                    kind,
                    BatchSegmentKind::L2Message
                        | BatchSegmentKind::L2MessageBrotli
                        | BatchSegmentKind::DelayedMessages
                )
            })
    }

    /// Finishes the cached batch.
    fn advance_sequencer_msg(&mut self) {
        if let Some(seq_msg) = &self.cached_sequencer_message {
            self.delayed_messages_read = seq_msg.after_delayed_messages;
        }
        self.backend.set_position_within_message(0);
        self.backend.advance_sequencer_inbox();
        self.cached_sequencer_message = None;
        self.cached_segment_num = 0;
        self.cached_segment_timestamp = 0;
        self.cached_segment_block_number = 0;
        self.cached_sub_message_number = 0;
    }

    /// Bumps the backend's position within the current batch.
    fn advance_sub_msg(&mut self) {
        let prev = self.backend.position_within_message();
        self.backend.set_position_within_message(prev + 1);
    }
}

fn clamp(value: u64, min: u64, max: u64) -> u64 {
    if value < min {
        min
    } else if value > max {
        max
    } else {
        value
    }
}

#[cfg(test)]
mod tests {
    use alloy_primitives::B256;
    use arb_da_provider::DaReaderRegistry;
    use arbos_types::{L1_MESSAGE_TYPE_END_OF_BLOCK, L1_MESSAGE_TYPE_INVALID};

    use super::*;
    use crate::{
        DEFAULT_MAX_UNCOMPRESSED_BATCH_SIZE,
        test_utils::{brotli_compress, frame, rlp_segments},
    };

    /// In-memory InboxBackend for testing.
    #[derive(Default)]
    struct MockBackend {
        batches: Vec<Vec<u8>>,
        delayed: Vec<L1IncomingMessage>,
        position: u64,
        position_within_message: u64,
    }

    impl InboxBackend for MockBackend {
        type Error = String;

        fn peek_sequencer_inbox(&self) -> Result<(Vec<u8>, B256), Self::Error> {
            self.batches
                .get(self.position as usize)
                .cloned()
                .map(|bytes| (bytes, B256::ZERO))
                .ok_or_else(|| "peek past end of sequencer batches".into())
        }

        fn sequencer_inbox_position(&self) -> u64 {
            self.position
        }

        fn advance_sequencer_inbox(&mut self) {
            self.position += 1;
        }

        fn position_within_message(&self) -> u64 {
            self.position_within_message
        }

        fn set_position_within_message(&mut self, position: u64) {
            self.position_within_message = position;
        }

        fn read_delayed_inbox(
            &self,
            sequence_number: u64,
        ) -> Result<L1IncomingMessage, Self::Error> {
            self.delayed
                .get(sequence_number as usize)
                .cloned()
                .ok_or_else(|| "delayed read past end".into())
        }
    }

    /// A batch whose payload is brotli(rlp(segments)) behind the 0x00 header.
    fn batch(header: [u64; 5], segments: &[Vec<u8>]) -> Vec<u8> {
        let refs: Vec<&[u8]> = segments.iter().map(Vec::as_slice).collect();
        let mut payload = vec![0u8];
        payload.extend_from_slice(&brotli_compress(&rlp_segments(&refs)));
        frame(header, &payload)
    }

    fn l2_segment(msg: &[u8]) -> Vec<u8> {
        let mut seg = vec![BatchSegmentKind::L2Message as u8];
        seg.extend_from_slice(msg);
        seg
    }

    fn delayed_segment() -> Vec<u8> {
        vec![BatchSegmentKind::DelayedMessages as u8]
    }

    fn advance_timestamp(by: u64) -> Vec<u8> {
        let mut seg = vec![BatchSegmentKind::AdvanceTimestamp as u8];
        seg.extend_from_slice(&alloy_rlp::encode(by));
        seg
    }

    /// A delayed message recognisable by its timestamp.
    fn delayed_msg(tag: u64) -> L1IncomingMessage {
        let mut msg = L1IncomingMessage::default();
        msg.header.kind = L1_MESSAGE_TYPE_END_OF_BLOCK;
        msg.header.timestamp = tag;
        msg
    }

    fn no_da() -> DaReaderRegistry {
        DaReaderRegistry::new()
    }

    fn make_mux(backend: MockBackend, da: &DaReaderRegistry) -> InboxMultiplexer<'_, MockBackend> {
        InboxMultiplexer::new(backend, 0, da, DEFAULT_MAX_UNCOMPRESSED_BATCH_SIZE)
    }

    #[tokio::test]
    async fn pops_l2_messages_in_order() {
        let backend = MockBackend {
            batches: vec![batch(
                [10, 20, 100, 200, 0],
                &[l2_segment(b"first"), l2_segment(b"second")],
            )],
            ..Default::default()
        };
        let da = no_da();
        let mut mux = make_mux(backend, &da);

        let first = mux.pop().await.expect("first pop");
        assert_eq!(first.message.header.kind, L1_MESSAGE_TYPE_L2_MESSAGE);
        assert_eq!(first.message.header.poster, BATCH_POSTER_ADDRESS);
        assert_eq!(first.message.header.timestamp, 10); // clamped up to min
        assert_eq!(first.message.header.block_number, 100); // clamped up to min
        assert_eq!(first.message.l2_msg.as_ref(), b"first");
        assert_eq!(first.delayed_messages_read, 0);

        let second = mux.pop().await.expect("second pop");
        assert_eq!(second.message.l2_msg.as_ref(), b"second");
    }

    #[tokio::test]
    async fn interleaves_delayed_messages() {
        let backend = MockBackend {
            batches: vec![batch(
                [0, 0, 0, 0, 2],
                &[l2_segment(b"a"), delayed_segment(), delayed_segment()],
            )],
            delayed: vec![delayed_msg(111), delayed_msg(222)],
            ..Default::default()
        };
        let da = no_da();
        let mut mux = make_mux(backend, &da);

        let l2 = mux.pop().await.expect("l2 pop");
        assert_eq!(l2.message.l2_msg.as_ref(), b"a");
        assert_eq!(l2.delayed_messages_read, 0);

        let d0 = mux.pop().await.expect("first delayed");
        assert_eq!(d0.message.header.timestamp, 111);
        assert_eq!(d0.delayed_messages_read, 1);

        let d1 = mux.pop().await.expect("second delayed");
        assert_eq!(d1.message.header.timestamp, 222);
        assert_eq!(d1.delayed_messages_read, 2);
    }

    #[tokio::test]
    async fn reading_past_delayed_count_yields_invalid_snapped_to_count() {
        let backend = MockBackend {
            batches: vec![batch(
                [0, 0, 0, 0, 1],
                &[delayed_segment(), delayed_segment()],
            )],
            delayed: vec![delayed_msg(111)],
            ..Default::default()
        };
        let da = no_da();
        let mut mux = make_mux(backend, &da);

        let ok = mux.pop().await.expect("in-count delayed");
        assert_eq!(ok.message.header.timestamp, 111);

        let past = mux.pop().await.expect("past-count delayed");
        assert_eq!(past.message.header.kind, L1_MESSAGE_TYPE_INVALID);
        assert_eq!(past.delayed_messages_read, 1); // snapped to after_delayed_messages
    }

    #[tokio::test]
    async fn advance_segments_move_timestamp_and_clamp() {
        let backend = MockBackend {
            batches: vec![batch(
                [100, 150, 0, 10, 0],
                &[
                    advance_timestamp(120),
                    l2_segment(b"x"),
                    advance_timestamp(100),
                    l2_segment(b"y"),
                ],
            )],
            ..Default::default()
        };
        let da = no_da();
        let mut mux = make_mux(backend, &da);

        let x = mux.pop().await.expect("x");
        assert_eq!(x.message.header.timestamp, 120); // within [100, 150]

        let y = mux.pop().await.expect("y");
        assert_eq!(y.message.header.timestamp, 150); // 220 clamped down to max
    }

    #[tokio::test]
    async fn clamping_prefers_min_when_bounds_inverted() {
        let backend = MockBackend {
            batches: vec![batch([50, 10, 0, 0, 0], &[l2_segment(b"x")])],
            ..Default::default()
        };
        let da = no_da();
        let mut mux = make_mux(backend, &da);

        let msg = mux.pop().await.expect("pop");
        assert_eq!(msg.message.header.timestamp, 50); // min wins, as in Go
    }

    #[tokio::test]
    async fn resumes_mid_batch_from_backend_position() {
        // A fresh multiplexer over a backend already two submessages in must
        // yield the third message
        let backend = MockBackend {
            batches: vec![batch(
                [0; 5],
                &[l2_segment(b"a"), l2_segment(b"b"), l2_segment(b"c")],
            )],
            position_within_message: 2,
            ..Default::default()
        };
        let da = no_da();
        let mut mux = make_mux(backend, &da);

        let msg = mux.pop().await.expect("resumed pop");
        assert_eq!(msg.message.l2_msg.as_ref(), b"c");
    }

    #[tokio::test]
    async fn pop_crosses_batch_boundary() {
        let backend = MockBackend {
            batches: vec![
                batch([0, 0, 0, 0, 1], &[l2_segment(b"first"), delayed_segment()]),
                batch([0, 0, 0, 0, 2], &[l2_segment(b"second"), delayed_segment()]),
            ],
            delayed: vec![delayed_msg(111), delayed_msg(222)],
            ..Default::default()
        };
        let da = no_da();
        let mut mux = make_mux(backend, &da);

        let a = mux.pop().await.expect("first batch l2");
        assert_eq!(a.message.l2_msg.as_ref(), b"first");
        let d0 = mux.pop().await.expect("first batch delayed");
        assert_eq!(d0.message.header.timestamp, 111);
        assert_eq!(d0.delayed_messages_read, 1);

        // First batch is exhausted; this pop must roll over to the second,
        // with the delayed counter carried across the boundary.
        let b = mux.pop().await.expect("second batch l2");
        assert_eq!(b.message.l2_msg.as_ref(), b"second");
        assert_eq!(b.delayed_messages_read, 1);
        let d1 = mux.pop().await.expect("second batch delayed");
        assert_eq!(d1.message.header.timestamp, 222);
        assert_eq!(d1.delayed_messages_read, 2);
    }

    #[tokio::test]
    async fn delayed_counter_starting_above_zero_reads_correct_message() {
        let backend = MockBackend {
            batches: vec![batch([0, 0, 0, 0, 3], &[delayed_segment()])],
            delayed: vec![delayed_msg(111), delayed_msg(222), delayed_msg(333)],
            ..Default::default()
        };
        let da = no_da();
        let mut mux = InboxMultiplexer::new(backend, 2, &da, DEFAULT_MAX_UNCOMPRESSED_BATCH_SIZE);

        let d = mux.pop().await.expect("delayed pop");
        assert_eq!(d.message.header.timestamp, 333);
        assert_eq!(d.delayed_messages_read, 3);
    }

    #[tokio::test]
    async fn virtual_delayed_segment_past_last_segment() {
        let backend = MockBackend {
            batches: vec![batch([0, 0, 0, 0, 1], &[l2_segment(b"a")])],
            delayed: vec![delayed_msg(111)],
            ..Default::default()
        };
        let da = no_da();
        let mut mux = make_mux(backend, &da);

        let l2 = mux.pop().await.expect("l2 pop");
        assert_eq!(l2.message.l2_msg.as_ref(), b"a");

        // No delayed segment in the batch, but one delayed message is owed.
        let delayed = mux.pop().await.expect("virtual delayed pop");
        assert_eq!(delayed.message.header.timestamp, 111);
        assert_eq!(delayed.delayed_messages_read, 1);
    }

    #[tokio::test]
    async fn garbage_segment_kind_yields_invalid_and_stream_continues() {
        let backend = MockBackend {
            batches: vec![batch([0; 5], &[vec![7, 1, 2, 3], l2_segment(b"after")])],
            ..Default::default()
        };
        let da = no_da();
        let mut mux = make_mux(backend, &da);

        let bad = mux.pop().await.expect("garbage pop");
        assert_eq!(bad.message.header.kind, L1_MESSAGE_TYPE_INVALID);

        let after = mux.pop().await.expect("pop after garbage");
        assert_eq!(after.message.l2_msg.as_ref(), b"after");
    }

    #[tokio::test]
    async fn brotli_segment_decompresses() {
        let payload = b"compressed l2 payload".repeat(8);
        let mut seg = vec![BatchSegmentKind::L2MessageBrotli as u8];
        seg.extend_from_slice(&brotli_compress(&payload));

        let backend = MockBackend {
            batches: vec![batch([0; 5], &[seg])],
            ..Default::default()
        };
        let da = no_da();
        let mut mux = make_mux(backend, &da);

        let msg = mux.pop().await.expect("pop");
        assert_eq!(msg.message.l2_msg.as_ref(), payload.as_slice());
    }

    #[tokio::test]
    async fn oversized_brotli_segment_drops_to_invalid() {
        let payload = vec![0u8; MAX_L2_MESSAGE_SIZE + 1];
        let mut seg = vec![BatchSegmentKind::L2MessageBrotli as u8];
        seg.extend_from_slice(&brotli_compress(&payload));

        let backend = MockBackend {
            batches: vec![batch([0; 5], &[seg])],
            ..Default::default()
        };
        let da = no_da();
        let mut mux = make_mux(backend, &da);

        let msg = mux.pop().await.expect("pop");
        assert_eq!(msg.message.header.kind, L1_MESSAGE_TYPE_INVALID);
    }

    #[tokio::test]
    async fn empty_batch_yields_invalid() {
        let backend = MockBackend {
            batches: vec![frame([0; 5], &[])],
            ..Default::default()
        };
        let da = no_da();
        let mut mux = make_mux(backend, &da);

        let msg = mux.pop().await.expect("pop");
        assert_eq!(msg.message.header.kind, L1_MESSAGE_TYPE_INVALID);
        assert_eq!(msg.delayed_messages_read, 0);
    }

    #[tokio::test]
    async fn peek_error_propagates() {
        let da = no_da();
        let mut mux = make_mux(MockBackend::default(), &da);
        let result = mux.pop().await;
        assert!(matches!(result, Err(MultiplexerError::Backend(_))));
    }

    #[tokio::test]
    async fn delayed_read_error_propagates() {
        let backend = MockBackend {
            batches: vec![batch([0, 0, 0, 0, 1], &[delayed_segment()])],
            ..Default::default()
        };
        let da = no_da();
        let mut mux = make_mux(backend, &da);
        let result = mux.pop().await;
        assert!(matches!(result, Err(MultiplexerError::Backend(_))));
    }

    #[tokio::test]
    async fn batch_parse_error_propagates() {
        // Zeroheavy payloads are unsupported and must fail the pop loudly.
        let backend = MockBackend {
            batches: vec![frame([0; 5], &[0x20])],
            ..Default::default()
        };
        let da = no_da();
        let mut mux = make_mux(backend, &da);
        let result = mux.pop().await;
        assert!(matches!(
            result,
            Err(MultiplexerError::Parse(
                InvalidSequencerMessage::UnsupportedEncoding("zeroheavy")
            ))
        ));
    }
}
