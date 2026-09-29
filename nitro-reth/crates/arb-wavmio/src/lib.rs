// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

//! The `wavmio` host interface for the replay binary, mirroring Go's `wavmio`
//! package: global-state registers, parent-chain inputs, inbox reads, and
//! preimage resolution.
//!
//! Only the replay driver consumes the oracle — block-execution functions take
//! their inputs as arguments and never pull data through it.

use alloy_primitives::B256;

#[cfg(target_family = "wasm")]
mod host;

#[cfg(target_family = "wasm")]
pub use host::HostOracle;
pub use nitro_arbutil::PreimageType;

/// What the replay driver reads its inputs through and writes its results back
/// to, mirroring the API of Go's `wavmio` package (`wavmio/higher.go`). On wasm
/// the implementation is the `wavmio` host-import module; native implementors
/// (tests, the node) back it with their own state.
pub trait WavmioOracle {
    fn last_block_hash(&mut self) -> B256;
    fn set_last_block_hash(&mut self, hash: B256);
    fn set_send_root(&mut self, root: B256);

    /// Parent-chain inputs the validator sets next to the global state
    /// (arbitrator `GetParentChainInput`, opcode 0x8033): the block MEL extracts
    /// up to, and the MEL config contract address left-padded to 32 bytes.
    fn end_parent_chain_block_hash(&mut self) -> B256;
    fn mel_config_address(&mut self) -> B256;

    fn inbox_position(&mut self) -> u64;
    fn set_inbox_position(&mut self, pos: u64);
    fn position_within_message(&mut self) -> u64;
    fn set_position_within_message(&mut self, pos: u64);

    fn read_inbox_message(&mut self, msg_num: u64) -> Vec<u8>;
    fn read_delayed_inbox_message(&mut self, seq_num: u64) -> Vec<u8>;

    /// A missing preimage is a protocol violation the host traps on, so
    /// resolution is infallible.
    fn resolve_typed_preimage(&mut self, ty: PreimageType, hash: B256) -> Vec<u8>;
    fn validate_certificate(&mut self, ty: PreimageType, hash: B256) -> bool;

    /// Moves to the next sequencer message. Provided here so every
    /// implementation shares the read-then-write semantics of Go's replay.
    fn advance_inbox_message(&mut self) {
        let pos = self.inbox_position();
        self.set_inbox_position(pos + 1);
    }
}
