// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

//! Fixtures for the `wavmio` host imports

/// The arguments the guest drives the wavmio smoke test with; the runner test
/// asserts exactly these arrive on the host side. Each has a distinctive fill
/// so the runner can tell them apart when they land in the wrong place.
pub const WAVMIO_PARAMS: WavmioParams = WavmioParams {
    delayed_seq_num: 7,
    preimage_hash: [0x50; 32],
    cert_hash: [0x51; 32],
    next_block_hash: [0x52; 32],
    send_root: [0x53; 32],
};

pub struct WavmioParams {
    /// Sequence number for the delayed-message read.
    pub delayed_seq_num: u64,
    /// Keccak preimage hash the guest resolves; the mock serves bytes under
    /// this key.
    pub preimage_hash: [u8; 32],
    /// DA certificate hash the guest validates.
    pub cert_hash: [u8; 32],
    /// Block hash the guest writes back at the end.
    pub next_block_hash: [u8; 32],
    /// Send root the guest writes back at the end.
    pub send_root: [u8; 32],
}
