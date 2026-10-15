// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

use std::io;

use alloy_primitives::B256;
use arb_inbox::backend::InboxBackend;
use arb_wavmio::WavmioOracle;
use arbos_types::{L1IncomingMessage, parse_incoming_l1_message};

/// The inbox cursor backed by the `wavmio` host oracle.
pub struct WavmInbox<O: WavmioOracle> {
    oracle: O,
}

impl<O: WavmioOracle> WavmInbox<O> {
    pub fn new(oracle: O) -> Self {
        Self { oracle }
    }
}

impl<O: WavmioOracle> InboxBackend for WavmInbox<O> {
    type Error = io::Error;

    fn peek_sequencer_inbox(&self) -> Result<(Vec<u8>, B256), Self::Error> {
        let position = self.oracle.inbox_position();
        Ok((self.oracle.read_inbox_message(position), B256::ZERO))
    }

    fn sequencer_inbox_position(&self) -> u64 {
        self.oracle.inbox_position()
    }

    fn advance_sequencer_inbox(&mut self) {
        self.oracle.advance_inbox_message();
    }

    fn position_within_message(&self) -> u64 {
        self.oracle.position_within_message()
    }

    fn set_position_within_message(&mut self, position: u64) {
        self.oracle.set_position_within_message(position);
    }

    fn read_delayed_inbox(&self, sequence_number: u64) -> Result<L1IncomingMessage, Self::Error> {
        let data = self.oracle.read_delayed_inbox_message(sequence_number);
        let mut msg = parse_incoming_l1_message(&data)?;
        let oracle = &self.oracle;
        msg.fill_in_batch_gas_fields(|batch_num| Ok(oracle.read_inbox_message(batch_num)))?;
        Ok(msg)
    }
}

#[cfg(test)]
mod tests {
    use alloy_primitives::{Address, U256, keccak256};
    use arb_da_provider::DaReaderRegistry;
    use arb_inbox::{DEFAULT_MAX_UNCOMPRESSED_BATCH_SIZE, mux::InboxMultiplexer};
    use arb_test_utils::ChainFixture;
    use arb_wavmio::PreimageType;
    use arbos_types::{
        BATCH_POSTER_ADDRESS, L1_MESSAGE_TYPE_BATCH_POSTING_REPORT, L1_MESSAGE_TYPE_END_OF_BLOCK,
        L1_MESSAGE_TYPE_L2_MESSAGE, get_data_stats, legacy_cost_for_stats,
    };

    use super::*;

    /// The wavmio host state as the replay guest would see it.
    #[derive(Default)]
    struct MockOracle {
        inbox_position: u64,
        position_within_message: u64,
        batches: Vec<Vec<u8>>,
        delayed: Vec<Vec<u8>>,
    }

    impl WavmioOracle for MockOracle {
        fn last_block_hash(&self) -> B256 {
            unimplemented!()
        }

        fn set_last_block_hash(&mut self, _hash: B256) {
            unimplemented!()
        }

        fn set_send_root(&mut self, _root: B256) {
            unimplemented!()
        }

        fn target_block_hash(&self) -> B256 {
            unimplemented!()
        }

        fn mel_config_address(&self) -> Address {
            unimplemented!()
        }

        fn inbox_position(&self) -> u64 {
            self.inbox_position
        }

        fn set_inbox_position(&mut self, pos: u64) {
            self.inbox_position = pos;
        }

        fn position_within_message(&self) -> u64 {
            self.position_within_message
        }

        fn set_position_within_message(&mut self, pos: u64) {
            self.position_within_message = pos;
        }

        fn read_inbox_message(&self, msg_num: u64) -> Vec<u8> {
            self.batches[msg_num as usize].clone()
        }

        fn read_delayed_inbox_message(&self, seq_num: u64) -> Vec<u8> {
            self.delayed[seq_num as usize].clone()
        }

        fn resolve_typed_preimage(&self, _ty: PreimageType, _hash: B256) -> Vec<u8> {
            unimplemented!()
        }

        fn validate_certificate(&self, _ty: PreimageType, _hash: B256) -> bool {
            unimplemented!()
        }
    }

    /// A one-L2-segment batch in wire form: 40-byte header with wide-open
    /// bounds, then brotli(rlp(segment)).
    fn batch(l2: &[u8]) -> Vec<u8> {
        let mut segment = vec![0u8]; // BatchSegmentKindL2Message
        segment.extend_from_slice(l2);
        // RLP short-string encoding; enough for these fixtures.
        assert!(segment.len() <= 55);
        let mut raw = vec![0x80 + segment.len() as u8];
        raw.extend_from_slice(&segment);
        let compressed =
            nitro_brotli::compress(&raw, 9, 22, nitro_brotli::Dictionary::Empty).expect("compress");

        let mut data = Vec::new();
        for bound in [0, u64::MAX, 0, u64::MAX, 0] {
            data.extend_from_slice(&bound.to_be_bytes());
        }
        data.push(0); // brotli header byte
        data.extend_from_slice(&compressed);
        data
    }

    /// A serialized batch posting report naming `batch` as batch number 0.
    fn report(batch: &[u8]) -> Vec<u8> {
        let mut body = Vec::new();
        body.extend_from_slice(&U256::from(12_345u64).to_be_bytes::<32>()); // timestamp
        body.extend_from_slice(Address::repeat_byte(0xaa).as_slice()); // poster
        body.extend_from_slice(keccak256(batch).as_slice());
        body.extend_from_slice(&U256::ZERO.to_be_bytes::<32>()); // batch number 0
        body.extend_from_slice(&U256::from(7u64).to_be_bytes::<32>()); // l1 base fee estimate

        let mut msg = L1IncomingMessage::default();
        msg.header.kind = L1_MESSAGE_TYPE_BATCH_POSTING_REPORT;
        msg.l2_msg = body.into();
        msg.serialize()
    }

    #[test]
    fn peek_reads_current_batch_without_advancing() {
        let inbox = WavmInbox::new(MockOracle {
            inbox_position: 1,
            batches: vec![b"zero".to_vec(), b"one".to_vec()],
            ..Default::default()
        });

        let (bytes, hash) = inbox.peek_sequencer_inbox().expect("peek");
        assert_eq!(bytes, b"one");
        assert_eq!(hash, B256::ZERO);
        assert_eq!(inbox.sequencer_inbox_position(), 1);
    }

    #[test]
    fn delayed_message_parses_from_wire_bytes() {
        let mut wire = L1IncomingMessage::default();
        wire.header.kind = L1_MESSAGE_TYPE_END_OF_BLOCK;
        wire.header.timestamp = 999;

        let inbox = WavmInbox::new(MockOracle {
            delayed: vec![wire.serialize()],
            ..Default::default()
        });

        let msg = inbox.read_delayed_inbox(0).expect("delayed read");
        assert_eq!(msg.header.kind, L1_MESSAGE_TYPE_END_OF_BLOCK);
        assert_eq!(msg.header.timestamp, 999);
    }

    #[test]
    fn delayed_batch_posting_report_gets_gas_fields_filled() {
        let batch_bytes = batch(b"referenced batch");
        let inbox = WavmInbox::new(MockOracle {
            batches: vec![batch_bytes.clone()],
            delayed: vec![report(&batch_bytes)],
            ..Default::default()
        });

        let msg = inbox.read_delayed_inbox(0).expect("delayed read");
        let stats = msg.batch_data_stats.expect("stats filled");
        assert_eq!(stats, get_data_stats(&batch_bytes));
        assert_eq!(
            msg.legacy_batch_gas_cost,
            Some(legacy_cost_for_stats(&stats))
        );
    }

    #[tokio::test]
    async fn multiplexer_pops_through_wavm_inbox() {
        let oracle = MockOracle {
            batches: vec![batch(b"hello l2")],
            ..Default::default()
        };
        let da = DaReaderRegistry::new();
        let mut mux = InboxMultiplexer::new(
            WavmInbox::new(oracle),
            0,
            &da,
            DEFAULT_MAX_UNCOMPRESSED_BATCH_SIZE,
        );

        let msg = mux.pop().await.expect("pop");
        assert_eq!(msg.message.header.kind, L1_MESSAGE_TYPE_L2_MESSAGE);
        assert_eq!(msg.message.header.poster, BATCH_POSTER_ADDRESS);
        assert_eq!(msg.message.l2_msg.as_ref(), b"hello l2");
        assert_eq!(msg.delayed_messages_read, 0);
    }

    #[tokio::test]
    async fn the_chain_fixture_batch_delivers_its_message() {
        let chain = ChainFixture::build([]);
        let da = DaReaderRegistry::new();
        let mut mux = InboxMultiplexer::new(
            WavmInbox::new(chain.oracle()),
            0,
            &da,
            DEFAULT_MAX_UNCOMPRESSED_BATCH_SIZE,
        );

        let msg = mux.pop().await.expect("the fixture's batch pops");
        assert_eq!(msg.message.header.kind, L1_MESSAGE_TYPE_L2_MESSAGE);
        assert_eq!(
            msg.message.l2_msg, chain.transfer.message.l2_msg,
            "the batch must deliver the L2 message the fixture signed"
        );
    }
}
