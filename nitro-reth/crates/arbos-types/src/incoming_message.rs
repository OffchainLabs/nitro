// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
use std::io::{self, Cursor, Read};

use alloy_primitives::{Address, B256, Bytes, U256};
use alloy_rlp::{
    Decodable, Encodable, RlpDecodable, RlpEncodable, bytes::BufMut, length_of_length,
};

use crate::{
    rlp::NilList,
    serialization::{
        address_from_256_from_reader, address_from_reader, hash_from_reader, uint64_from_reader,
        uint256_from_reader,
    },
};

/// L1 message type constants.
pub const L1_MESSAGE_TYPE_L2_MESSAGE: u8 = 3;
pub const L1_MESSAGE_TYPE_END_OF_BLOCK: u8 = 6;
pub const L1_MESSAGE_TYPE_L2_FUNDED_BY_L1: u8 = 7;
pub const L1_MESSAGE_TYPE_ROLLUP_EVENT: u8 = 8;
pub const L1_MESSAGE_TYPE_SUBMIT_RETRYABLE: u8 = 9;
pub const L1_MESSAGE_TYPE_BATCH_FOR_GAS_ESTIMATION: u8 = 10;
pub const L1_MESSAGE_TYPE_INITIALIZE: u8 = 11;
pub const L1_MESSAGE_TYPE_ETH_DEPOSIT: u8 = 12;
pub const L1_MESSAGE_TYPE_BATCH_POSTING_REPORT: u8 = 13;
pub const L1_MESSAGE_TYPE_INVALID: u8 = 0xFF;

/// Maximum size of an L2 message payload.
pub const MAX_L2_MESSAGE_SIZE: usize = 256 * 1024;

/// Default initial L1 base fee (used when chain config doesn't specify one).
pub const DEFAULT_INITIAL_L1_BASE_FEE: u64 = 50_000_000_000; // 50 Gwei

/// Header of an L1 incoming message.
#[derive(Debug, Clone, Default, PartialEq, Eq)]
pub struct L1IncomingMessageHeader {
    pub kind: u8,
    pub poster: Address,
    pub block_number: u64,
    pub timestamp: u64,
    pub request_id: Option<B256>,
    pub l1_base_fee: Option<U256>,
}

impl L1IncomingMessageHeader {
    fn rlp_payload_length(&self) -> usize {
        self.kind.length()
            + self.poster.length()
            + self.block_number.length()
            + self.timestamp.length()
            + NilList(self.request_id).length()
            + self.l1_base_fee.unwrap_or_default().length()
    }
}

impl Encodable for L1IncomingMessageHeader {
    fn encode(&self, out: &mut dyn BufMut) {
        let payload_length = self.rlp_payload_length();
        alloy_rlp::Header {
            list: true,
            payload_length,
        }
        .encode(out);
        self.kind.encode(out);
        self.poster.encode(out);
        self.block_number.encode(out);
        self.timestamp.encode(out);
        NilList(self.request_id).encode(out);
        self.l1_base_fee.unwrap_or_default().encode(out);
    }

    fn length(&self) -> usize {
        let payload_length = self.rlp_payload_length();
        length_of_length(payload_length) + payload_length
    }
}

impl Decodable for L1IncomingMessageHeader {
    fn decode(buf: &mut &[u8]) -> alloy_rlp::Result<Self> {
        let header = alloy_rlp::Header::decode(buf)?;
        if !header.list {
            return Err(alloy_rlp::Error::UnexpectedString);
        }
        let started_len = buf.len();

        let kind = u8::decode(buf)?;
        let poster = Address::decode(buf)?;
        let block_number = u64::decode(buf)?;
        let timestamp = u64::decode(buf)?;
        let request_id = NilList::<B256>::decode(buf)?.0;
        let l1_base_fee = {
            let value = U256::decode(buf)?;
            (!value.is_zero()).then_some(value)
        };

        let consumed = started_len - buf.len();
        if consumed != header.payload_length {
            return Err(alloy_rlp::Error::ListLengthMismatch {
                expected: header.payload_length,
                got: consumed,
            });
        }

        Ok(Self {
            kind,
            poster,
            block_number,
            timestamp,
            request_id,
            l1_base_fee,
        })
    }
}

/// Statistics about a batch of data (for L1 cost estimation).
#[derive(Debug, Clone, Copy, Default, PartialEq, Eq, RlpEncodable, RlpDecodable)]
pub struct BatchDataStats {
    pub length: u64,
    pub non_zeros: u64,
}

/// An L1 incoming message containing the header and L2 payload.
#[derive(Debug, Clone, Default, PartialEq, Eq, RlpEncodable, RlpDecodable)]
#[rlp(trailing)]
pub struct L1IncomingMessage {
    pub header: L1IncomingMessageHeader,
    pub l2_msg: Bytes,
    /// Only used for `L1_MESSAGE_TYPE_BATCH_POSTING_REPORT`. Filled lazily once
    /// the referenced batch has been serialized. Mirrors the Go
    /// `L1IncomingMessage.LegacyBatchGasCost` / `BatchDataStats` fields.
    pub legacy_batch_gas_cost: Option<u64>,
    pub batch_data_stats: Option<BatchDataStats>,
}

/// A helpful constructor to build an invalid l1 incoming message.
pub fn invalid_l1_message() -> L1IncomingMessage {
    let header = L1IncomingMessageHeader {
        kind: L1_MESSAGE_TYPE_INVALID,
        ..Default::default()
    };
    L1IncomingMessage {
        header,
        l2_msg: Bytes::new(),
        legacy_batch_gas_cost: None,
        batch_data_stats: None,
    }
}

/// Parsed initialization message from the first L1 message.
#[derive(Debug, Clone)]
pub struct ParsedInitMessage {
    pub chain_id: U256,
    pub initial_l1_base_fee: U256,
    /// Serialized chain config JSON bytes (stored in ArbOS state).
    pub serialized_chain_config: Vec<u8>,
}

impl L1IncomingMessageHeader {
    /// Extracts the sequence number from the RequestId.
    pub fn seq_num(&self) -> Option<u64> {
        self.request_id.map(|id| {
            let bytes = id.as_slice();
            u64::from_be_bytes(bytes[24..32].try_into().unwrap_or([0; 8]))
        })
    }
}

impl L1IncomingMessage {
    /// Returns batch numbers this message depends on.
    ///
    /// Only BatchPostingReport messages reference past batches; all other
    /// message types return an empty list.
    pub fn past_batches_required(&self) -> io::Result<Vec<u64>> {
        if self.header.kind != L1_MESSAGE_TYPE_BATCH_POSTING_REPORT {
            return Ok(Vec::new());
        }
        let fields = parse_batch_posting_report_fields(&self.l2_msg)?;
        Ok(vec![fields.batch_number])
    }

    /// Serializes this message to bytes.
    pub fn serialize(&self) -> Vec<u8> {
        let mut buf = Vec::new();
        buf.push(self.header.kind);
        // poster (32 bytes, left-padded address)
        buf.extend_from_slice(B256::left_padding_from(self.header.poster.as_slice()).as_slice());
        // block number (8 bytes BE)
        buf.extend_from_slice(&self.header.block_number.to_be_bytes());
        // timestamp (8 bytes BE)
        buf.extend_from_slice(&self.header.timestamp.to_be_bytes());
        // request id (32 bytes, zero if none)
        match &self.header.request_id {
            Some(id) => buf.extend_from_slice(id.as_slice()),
            None => buf.extend_from_slice(&[0u8; 32]),
        }
        // l1 base fee (32 bytes BE, zero if none)
        match &self.header.l1_base_fee {
            Some(fee) => buf.extend_from_slice(&fee.to_be_bytes::<32>()),
            None => buf.extend_from_slice(&[0u8; 32]),
        }
        // l2 msg
        buf.extend_from_slice(&self.l2_msg);
        buf
    }
}

/// Parses an L1 incoming message from raw bytes.
pub fn parse_incoming_l1_message(data: &[u8]) -> io::Result<L1IncomingMessage> {
    if data.is_empty() {
        return Err(io::Error::new(io::ErrorKind::InvalidData, "empty message"));
    }
    let mut reader = Cursor::new(data);

    let mut kind_buf = [0u8; 1];
    reader.read_exact(&mut kind_buf)?;
    let kind = kind_buf[0];

    let poster = address_from_256_from_reader(&mut reader)?;
    let block_number = uint64_from_reader(&mut reader)?;
    let timestamp = uint64_from_reader(&mut reader)?;
    // Nitro's ParseIncomingL1Message always populates request_id and l1_base_fee from the
    // wire, even when zero (`RequestId: &requestId`, `L1BaseFee: baseFeeL1.Big()`). Mirror
    // that: a genuinely-absent field is only ever an in-code `None`, never a parsed zero.
    let request_id = Some(hash_from_reader(&mut reader)?);
    let l1_base_fee = Some(uint256_from_reader(&mut reader)?);

    let mut l2_msg = Vec::new();
    reader.read_to_end(&mut l2_msg)?;

    Ok(L1IncomingMessage {
        header: L1IncomingMessageHeader {
            kind,
            poster,
            block_number,
            timestamp,
            request_id,
            l1_base_fee,
        },
        l2_msg: l2_msg.into(),
        legacy_batch_gas_cost: None,
        batch_data_stats: None,
    })
}

/// Parses an initialization message to extract chain ID and initial L1 base fee.
///
///   - len == 32: chain_id only, default base fee, no chain config
///   - len > 32: chain_id (32) || version (1 byte) || version-specific tail
///   - version 0: chain_config (rest), default base fee
///   - version 1: l1_base_fee (32) || chain_config (rest)
///   - any other length (including empty): error
pub fn parse_init_message(data: &[u8]) -> io::Result<ParsedInitMessage> {
    let default_base_fee = U256::from(DEFAULT_INITIAL_L1_BASE_FEE);

    if data.len() == 32 {
        return Ok(ParsedInitMessage {
            chain_id: U256::from_be_slice(data),
            initial_l1_base_fee: default_base_fee,
            serialized_chain_config: Vec::new(),
        });
    }
    if data.len() < 33 {
        return Err(io::Error::new(
            io::ErrorKind::InvalidData,
            format!("invalid init message length: {}", data.len()),
        ));
    }

    let chain_id = U256::from_be_slice(&data[..32]);
    let version = data[32];
    let mut reader = Cursor::new(&data[33..]);

    match version {
        0 => {
            let mut serialized_chain_config = Vec::new();
            reader.read_to_end(&mut serialized_chain_config)?;
            Ok(ParsedInitMessage {
                chain_id,
                initial_l1_base_fee: default_base_fee,
                serialized_chain_config,
            })
        }
        1 => {
            let initial_l1_base_fee = uint256_from_reader(&mut reader)?;
            let mut serialized_chain_config = Vec::new();
            reader.read_to_end(&mut serialized_chain_config)?;
            Ok(ParsedInitMessage {
                chain_id,
                initial_l1_base_fee,
                serialized_chain_config,
            })
        }
        _ => Err(io::Error::new(
            io::ErrorKind::InvalidData,
            format!("unsupported init message version: {version}"),
        )),
    }
}

/// Returns data statistics (total bytes and non-zero byte count).
pub fn get_data_stats(data: &[u8]) -> BatchDataStats {
    let non_zeros = data.iter().filter(|&&b| b != 0).count() as u64;
    BatchDataStats {
        length: data.len() as u64,
        non_zeros,
    }
}

/// Estimates L1 gas cost using legacy pricing model.
pub fn legacy_cost_for_stats(stats: &BatchDataStats) -> u64 {
    let zeros = stats.length.saturating_sub(stats.non_zeros);
    // Calldata gas: 4 gas per zero byte, 16 gas per non-zero byte.
    let mut gas = zeros * 4 + stats.non_zeros * 16;
    // Poster also pays to keccak the batch and write a batch posting report.
    let keccak_words = stats.length.div_ceil(32);
    gas += 30 + keccak_words * 6; // Keccak256Gas + words * Keccak256WordGas
    gas += 2 * 20_000; // 2 × SstoreSetGasEIP2200
    gas
}

/// Parses fields from a batch posting report message.
pub fn parse_batch_posting_report_fields(data: &[u8]) -> io::Result<BatchPostingReportFields> {
    let mut reader = Cursor::new(data);

    let batch_timestamp_u256 = uint256_from_reader(&mut reader)?;
    let batch_timestamp: u64 = batch_timestamp_u256
        .try_into()
        .map_err(|_| io::Error::new(io::ErrorKind::InvalidData, "batch timestamp too large"))?;

    let batch_poster = address_from_reader(&mut reader)?;
    let data_hash = hash_from_reader(&mut reader)?;

    let batch_number_u256 = uint256_from_reader(&mut reader)?;
    let batch_number: u64 = batch_number_u256
        .try_into()
        .map_err(|_| io::Error::new(io::ErrorKind::InvalidData, "batch number too large"))?;

    let l1_base_fee_estimate = uint256_from_reader(&mut reader)?;

    let extra_gas = match uint64_from_reader(&mut reader) {
        Ok(v) => v,
        Err(e) if e.kind() == io::ErrorKind::UnexpectedEof => 0,
        Err(e) => return Err(e),
    };

    Ok(BatchPostingReportFields {
        batch_timestamp,
        batch_poster,
        data_hash,
        batch_number,
        l1_base_fee_estimate,
        extra_gas,
    })
}

/// Fields extracted from a batch posting report.
#[derive(Debug, Clone)]
pub struct BatchPostingReportFields {
    pub batch_timestamp: u64,
    pub batch_poster: Address,
    pub data_hash: B256,
    pub batch_number: u64,
    pub l1_base_fee_estimate: U256,
    pub extra_gas: u64,
}
