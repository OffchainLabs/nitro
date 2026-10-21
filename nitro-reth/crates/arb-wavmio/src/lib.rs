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

/// How a run halts the machine, as `wavmio.haltAndSetStatus` takes it.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
#[repr(u32)]
pub enum HaltStatus {
    Finished = 0,
    Yielded = 1,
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
}
