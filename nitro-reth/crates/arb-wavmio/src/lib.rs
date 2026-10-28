// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

//! The `wavmio` host interface for the replay binary: global-state registers,
//! parent-chain inputs, inbox reads, and preimage resolution.
//!
//! Only the replay driver consumes the oracle — block-execution functions take
//! their inputs as arguments and never pull data through it.

use alloy_primitives::{Address, B256};
use nitro_arbutil::{Bytes20, Bytes32};

#[cfg(target_family = "wasm")]
mod host;

#[cfg(target_family = "wasm")]
pub use host::HostOracle;
pub use nitro_arbutil::PreimageType;

/// How a run halts the machine.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum HaltStatus {
    Finished,
    Yielded,
}

/// What the arbitrator serves for a parent-chain input the host never set.
pub const ABSENT_INPUT: B256 = B256::repeat_byte(0xff);

/// Whether the host set a parent-chain input word.
fn is_set(word: B256) -> bool {
    word != ABSENT_INPUT && !word.is_zero()
}

/// The target parent-chain block hash in the 32-byte word the host serves.
pub fn target_parent_chain_block_hash_from_word(word: B256) -> Option<B256> {
    is_set(word).then_some(word)
}

/// The MEL config address in the 32-byte word the host serves.
pub fn address_from_word(word: B256) -> Result<Address, ConfigAddressError> {
    if !is_set(word) {
        return Err(ConfigAddressError::Absent);
    }
    let address =
        Bytes20::try_from(Bytes32(word.0)).map_err(|_| ConfigAddressError::Malformed(word))?;
    Ok(Address::from(address.0))
}

#[derive(Debug, Clone, Copy, PartialEq, Eq, thiserror::Error)]
pub enum ConfigAddressError {
    #[error("the MEL config address was not set")]
    Absent,
    #[error("the MEL config address word {0} is not a left-padded address")]
    Malformed(B256),
}

/// What the replay driver reads its inputs through and writes its results back
/// to, modeled on Go's `wavmio` package (`wavmio/higher.go`). On wasm the
/// implementation is the `wavmio` host-import module; native implementors
/// (tests, the node) back it with their own state.
pub trait WavmioOracle {
    fn last_block_hash(&self) -> B256;
    fn set_last_block_hash(&mut self, hash: B256);
    fn set_send_root(&mut self, root: B256);

    fn target_parent_chain_block_hash(&self) -> B256;
    fn mel_config_address(&self) -> Address;

    fn inbox_position(&self) -> u64;
    fn set_inbox_position(&mut self, pos: u64);
    fn position_within_message(&self) -> u64;
    fn set_position_within_message(&mut self, pos: u64);

    fn read_inbox_message(&self, msg_num: u64) -> Vec<u8>;
    fn read_delayed_inbox_message(&self, seq_num: u64) -> Vec<u8>;

    /// A missing preimage is a protocol violation the host traps on, so
    /// resolution is infallible.
    fn resolve_typed_preimage(&self, ty: PreimageType, hash: B256) -> Vec<u8>;
    fn validate_certificate(&self, ty: PreimageType, hash: B256) -> bool;

    /// Moves to the next sequencer message. Provided here so every
    /// implementation shares the read-then-write semantics of Go's replay.
    fn advance_inbox_message(&mut self) {
        let pos = self.inbox_position();
        self.set_inbox_position(pos + 1);
    }
}

// Global-state register indices, from `wavmio/higher.go`. The bytes32 and u64
// registers are numbered separately, so an index only means something together
// with the width it is read or written at.

/// The chain head replay starts from, and reports back to.
pub const IDX_LAST_BLOCKHASH: u32 = 0;
/// The outbox root of the block replay produced.
pub const IDX_SEND_ROOT: u32 = 1;
/// Which sequencer message the inbox is on.
pub const IDX_INBOX_POSITION: u32 = 0;
/// How far into that message the reader has got.
pub const IDX_POSITION_WITHIN_MESSAGE: u32 = 1;

/// The most bytes a single host read returns; a shorter chunk ends the read.
pub const QUERY_SIZE: usize = 32;

/// Drains a chunked host read into a vec, requesting [`QUERY_SIZE`] bytes at a
/// growing offset until the host returns a short chunk.
pub fn read_buffer(mut read: impl FnMut(u32, &mut [u8]) -> u32) -> Vec<u8> {
    const INITIAL_CAPACITY: usize = 128;

    let mut buf = Vec::with_capacity(INITIAL_CAPACITY);
    let mut offset = 0;
    loop {
        buf.resize(offset + QUERY_SIZE, 0);
        let count = read(offset as u32, &mut buf[offset..]) as usize;
        debug_assert!(count <= QUERY_SIZE, "host wrote past the requested chunk");
        offset += count;
        if count < QUERY_SIZE {
            buf.truncate(offset);
            return buf;
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn target_parent_chain_block_hash_from_word_rejects_an_unset_word() {
        let hash = B256::repeat_byte(0x70);
        for (word, want) in [(ABSENT_INPUT, None), (B256::ZERO, None), (hash, Some(hash))] {
            assert_eq!(
                target_parent_chain_block_hash_from_word(word),
                want,
                "{word}"
            );
        }
    }

    #[test]
    fn address_from_word_accepts_only_a_set_left_padded_address() {
        let address = Address::repeat_byte(0x70);
        let mut leading_zero = [0x70u8; 20];
        leading_zero[0] = 0;
        let mut dirty = B256::left_padding_from(address.as_slice());
        dirty[11] = 1;

        for (word, want) in [
            (ABSENT_INPUT, Err(ConfigAddressError::Absent)),
            (B256::ZERO, Err(ConfigAddressError::Absent)),
            (B256::left_padding_from(address.as_slice()), Ok(address)),
            (
                B256::left_padding_from(&leading_zero),
                Ok(Address::from(leading_zero)),
            ),
            (dirty, Err(ConfigAddressError::Malformed(dirty))),
        ] {
            assert_eq!(address_from_word(word), want, "{word}");
        }
    }

    /// Serves `payload` the way the host does: at most [`QUERY_SIZE`] bytes per
    /// call, from the requested offset.
    fn serve(payload: &[u8]) -> (Vec<u8>, usize) {
        let mut calls = 0;
        let drained = read_buffer(|offset, out| {
            calls += 1;
            let offset = offset as usize;
            let end = payload.len().min(offset + QUERY_SIZE);
            let chunk = &payload[offset.min(payload.len())..end];
            out[..chunk.len()].copy_from_slice(chunk);
            chunk.len() as u32
        });
        (drained, calls)
    }

    #[test]
    fn a_short_final_chunk_ends_the_read() {
        let payload: Vec<u8> = (0..70).map(|i| i as u8).collect();
        let (drained, calls) = serve(&payload);
        assert_eq!(drained, payload);
        assert_eq!(calls, 3, "32 + 32 + 6");
    }

    /// The case a fixture cannot be relied on to produce: the payload ends
    /// exactly on a chunk boundary, so the host has to be asked once more and
    /// answer zero. Getting this wrong truncates nothing and loops forever, or
    /// returns early with a full buffer.
    #[test]
    fn an_exact_multiple_asks_once_more_and_gets_nothing() {
        for len in [32usize, 64, 128] {
            let payload: Vec<u8> = (0..len).map(|i| i as u8).collect();
            let (drained, calls) = serve(&payload);
            assert_eq!(drained, payload, "{len} bytes");
            assert_eq!(
                calls,
                len / QUERY_SIZE + 1,
                "{len} bytes: one call past the end"
            );
        }
    }

    #[test]
    fn an_empty_payload_reads_as_empty() {
        let (drained, calls) = serve(&[]);
        assert!(drained.is_empty());
        assert_eq!(calls, 1);
    }
}
