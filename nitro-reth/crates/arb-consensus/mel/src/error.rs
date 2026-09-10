// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
#[derive(Debug, thiserror::Error)]
pub enum MelError {
    /// Recovering a batch payload from a data-availability provider failed.
    #[error(transparent)]
    Da(#[from] arb_da_provider::DaError),

    #[error("failed to ABI-decode {event} log: {source}")]
    AbiDecode {
        event: &'static str,
        source: alloy_sol_types::Error,
    },

    #[error("failed to fetch sequencer batch data: {0}")]
    SequencerBatchData(&'static str),

    #[error("sequencer message missing L1 header")]
    SequencerMessageTooShort,

    #[error("tx data too short to decode")]
    TxDataTooShort,

    #[error(
        "batch {batch_num} has unsupported authenticated header byte {header_byte:#04x}; node may be out of date"
    )]
    NodeOutOfDate { batch_num: u64, header_byte: u8 },

    #[error(
        "batch {batch_num} requires an unsupported data-availability provider (header byte {header_byte:#04x})"
    )]
    UnsupportedDaHeaderByte { batch_num: u64, header_byte: u8 },

    #[error("unsupported sequencer message encoding: {0}")]
    UnsupportedEncoding(&'static str),

    #[error("failed to decompress batch payload")]
    BatchDecompressionFailed,

    #[error("unknown error")]
    Unknown,
}
