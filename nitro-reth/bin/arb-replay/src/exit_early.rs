// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

//! # TEMPORARY. DELETE THIS FILE ONCE THE REAL MEL0 REPLAY DRIVER LANDS.
//!
//! MEL0 stand-in (NIT-5889). Under `--features mel_0` replay skips block
//! execution: the recorder folds the expected end state into the
//! MEL-config-address input, and replay resolves it back and writes it to the
//! global state. Validator and BoLD plumbing can be built against this now.
//!
//! ```text
//! melConfigInput   = keccak256(melConfigAddress ‖ keccak256(afterGS))   // 64-byte preimage
//! melConfigAddress = the real config contract address, left-padded to 32 bytes
//! afterGS          = blockHash ‖ sendRoot ‖ batch ‖ posInBatch           // 32 + 32 + 8 + 8 bytes
//! ```
//!
//! Every hop is a genuine keccak preimage, so validator integrity checks hold,
//! the real address stays recoverable, and the target block hash is never read.
//!
//! # Retirement
//!
//! The `mel_0` feature outlives this file: the real MEL0 driver (parent-chain
//! inputs, header, Bridge accumulators, batch and delayed bytes, block
//! production) takes the feature over. Then delete this file, the
//! `should_exit_early` call in `main.rs`, and the Go recorder's commitment.
//! Nothing else references them.

use core::fmt;

use alloy_primitives::{Address, B256, keccak256};
use arb_wavmio::{PreimageType, WavmioOracle};

/// TEMPORARY (NIT-5889): runs the stand-in and reports whether replay stops
/// here. The oracle is only built when needed, so a plain build fires no
/// `beforeFirstIO` from this call.
#[cfg(feature = "mel_0")]
pub fn should_exit_early<O: WavmioOracle>(oracle: impl FnOnce() -> O) -> bool {
    let resolved = jump_to_recorded_end_state(&mut oracle());
    println!("arb-replay mel0 exit-early: ok ({resolved})");
    true
}

/// Without the flag replay carries on to the full pipeline.
#[cfg(not(feature = "mel_0"))]
pub fn should_exit_early<O: WavmioOracle>(_oracle: impl FnOnce() -> O) -> bool {
    false
}

/// Length of `melConfigAddress ‖ keccak256(afterGS)`.
pub const COMMITMENT_LEN: usize = 64;
/// Length of the serialized `afterGS`.
pub const AFTER_GS_LEN: usize = 80;

/// The global state replay leaves behind, in `GlobalState` field order.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct EndState {
    pub block_hash: B256,
    pub send_root: B256,
    pub batch: u64,
    pub pos_in_batch: u64,
}

impl EndState {
    /// `blockHash ‖ sendRoot ‖ batch ‖ posInBatch`, u64s big-endian.
    pub fn to_bytes(&self) -> [u8; AFTER_GS_LEN] {
        let mut out = [0u8; AFTER_GS_LEN];
        out[..32].copy_from_slice(self.block_hash.as_slice());
        out[32..64].copy_from_slice(self.send_root.as_slice());
        out[64..72].copy_from_slice(&self.batch.to_be_bytes());
        out[72..].copy_from_slice(&self.pos_in_batch.to_be_bytes());
        out
    }

    /// Inverse of [`Self::to_bytes`]; `None` unless exactly 80 bytes.
    pub fn from_bytes(bytes: &[u8]) -> Option<Self> {
        let bytes: &[u8; AFTER_GS_LEN] = bytes.try_into().ok()?;
        let u64_at = |from: usize| {
            let mut buf = [0u8; 8];
            buf.copy_from_slice(&bytes[from..from + 8]);
            u64::from_be_bytes(buf)
        };
        Some(Self {
            block_hash: B256::from_slice(&bytes[..32]),
            send_root: B256::from_slice(&bytes[32..64]),
            batch: u64_at(64),
            pos_in_batch: u64_at(72),
        })
    }
}

impl fmt::Display for EndState {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        write!(
            f,
            "block {}, send root {}, batch {}, pos {}",
            self.block_hash, self.send_root, self.batch, self.pos_in_batch
        )
    }
}

/// What the recorder adds to a validation entry so replay can reach `end`.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct Commitment {
    /// Served as the MEL-config-address input.
    pub input: B256,
    /// `(keccak256(bytes), bytes)` pairs for the Keccak256 preimage map.
    pub preimages: [(B256, Vec<u8>); 2],
}

/// Recorder side; the Go recorder must produce the same bytes.
pub fn commit(mel_config_address: Address, end: &EndState) -> Commitment {
    let after_gs = end.to_bytes().to_vec();
    let after_gs_hash = keccak256(&after_gs);
    let address_word = B256::left_padding_from(mel_config_address.as_slice());
    let commitment = [address_word.as_slice(), after_gs_hash.as_slice()].concat();
    let input = keccak256(&commitment);
    Commitment {
        input,
        preimages: [(input, commitment), (after_gs_hash, after_gs)],
    }
}

/// What replay resolved on its way to the end state.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct ResolvedEndState {
    pub input: B256,
    pub mel_config_address: Address,
    pub end: EndState,
}

impl fmt::Display for ResolvedEndState {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        write!(
            f,
            "input {}, config {}, {}",
            self.input, self.mel_config_address, self.end
        )
    }
}

/// Replay side: resolves the chain and writes the four registers. A malformed
/// chain panics, which traps the machine: inputs the recorder did not make
/// must never validate.
pub fn jump_to_recorded_end_state<O: WavmioOracle>(oracle: &mut O) -> ResolvedEndState {
    let input = oracle.mel_config_address();
    let commitment = resolve_checked(oracle, input, COMMITMENT_LEN, "commitment");
    let (address_word, after_gs_hash) = commitment.split_at(32);
    assert!(
        address_word[..12].iter().all(|b| *b == 0),
        "MEL config address word is not left-padded"
    );
    let mel_config_address = Address::from_slice(&address_word[12..]);
    let after_gs_hash = B256::from_slice(after_gs_hash);
    let after_gs = resolve_checked(oracle, after_gs_hash, AFTER_GS_LEN, "afterGS");
    let end = EndState::from_bytes(&after_gs).expect("length checked above");

    oracle.set_last_block_hash(end.block_hash);
    oracle.set_send_root(end.send_root);
    oracle.set_inbox_position(end.batch);
    oracle.set_position_within_message(end.pos_in_batch);
    ResolvedEndState {
        input,
        mel_config_address,
        end,
    }
}

/// Resolves a keccak preimage and insists it is one: right length, right hash.
fn resolve_checked<O: WavmioOracle>(oracle: &mut O, hash: B256, len: usize, what: &str) -> Vec<u8> {
    let bytes = oracle.resolve_typed_preimage(PreimageType::Keccak256, hash);
    assert_eq!(
        bytes.len(),
        len,
        "{what} preimage {hash} has the wrong length"
    );
    assert_eq!(
        keccak256(&bytes),
        hash,
        "{what} preimage does not hash to its key"
    );
    bytes
}

#[cfg(test)]
mod tests {
    use std::collections::HashMap;

    use alloy_primitives::{Address, B256, keccak256};
    use arb_wavmio::{PreimageType, WavmioOracle};

    use super::{
        AFTER_GS_LEN, COMMITMENT_LEN, Commitment, EndState, ResolvedEndState, commit,
        jump_to_recorded_end_state, should_exit_early,
    };

    /// Serves one committed chain and records what replay wrote. Anything the
    /// stand-in must not touch is unreachable, mirroring a host trap.
    #[derive(Debug, Default)]
    struct MockOracle {
        input: B256,
        preimages: HashMap<B256, Vec<u8>>,
        resolved: Vec<B256>,
        last_block_hash: Option<B256>,
        send_root: Option<B256>,
        inbox_position: Option<u64>,
        position_within_message: Option<u64>,
    }

    impl MockOracle {
        fn serving(commitment: &Commitment) -> Self {
            Self {
                input: commitment.input,
                preimages: commitment.preimages.iter().cloned().collect(),
                ..Self::default()
            }
        }
    }

    impl WavmioOracle for MockOracle {
        fn last_block_hash(&mut self) -> B256 {
            unreachable!("the stand-in never reads a register")
        }

        fn set_last_block_hash(&mut self, hash: B256) {
            self.last_block_hash = Some(hash);
        }

        fn set_send_root(&mut self, root: B256) {
            self.send_root = Some(root);
        }

        fn end_parent_chain_block_hash(&mut self) -> B256 {
            unreachable!("the stand-in leaves the target block hash alone")
        }

        fn mel_config_address(&mut self) -> B256 {
            self.input
        }

        fn inbox_position(&mut self) -> u64 {
            unreachable!("the stand-in never reads a register")
        }

        fn set_inbox_position(&mut self, pos: u64) {
            self.inbox_position = Some(pos);
        }

        fn position_within_message(&mut self) -> u64 {
            unreachable!("the stand-in never reads a register")
        }

        fn set_position_within_message(&mut self, pos: u64) {
            self.position_within_message = Some(pos);
        }

        fn read_inbox_message(&mut self, _msg_num: u64) -> Vec<u8> {
            unreachable!("the stand-in never reads the inbox")
        }

        fn read_delayed_inbox_message(&mut self, _seq_num: u64) -> Vec<u8> {
            unreachable!("the stand-in never reads the inbox")
        }

        fn resolve_typed_preimage(&mut self, ty: PreimageType, hash: B256) -> Vec<u8> {
            assert!(
                matches!(ty, PreimageType::Keccak256),
                "the chain is keccak-only"
            );
            self.resolved.push(hash);
            self.preimages
                .get(&hash)
                .cloned()
                .unwrap_or_else(|| panic!("no preimage served for {hash}"))
        }

        fn validate_certificate(&mut self, _ty: PreimageType, _hash: B256) -> bool {
            unreachable!("the stand-in never validates a certificate")
        }
    }

    fn fixture() -> (Address, EndState) {
        let end = EndState {
            block_hash: B256::repeat_byte(0x71),
            send_root: B256::repeat_byte(0x72),
            batch: 0x7373,
            pos_in_batch: 0x74,
        };
        (Address::repeat_byte(0x70), end)
    }

    #[test]
    fn exit_early_follows_the_build_flag() {
        let (address, end) = fixture();
        let commitment = commit(address, &end);
        let mut oracle_built = false;

        let exits = should_exit_early(|| {
            oracle_built = true;
            MockOracle::serving(&commitment)
        });

        let flagged = cfg!(feature = "mel_0");
        assert_eq!(exits, flagged, "exit decision must follow the build flag");
        assert_eq!(
            oracle_built, flagged,
            "a plain build must not touch the oracle"
        );
    }

    #[test]
    fn end_state_bytes_follow_the_global_state_layout() {
        let (_, end) = fixture();
        let bytes = end.to_bytes();
        assert_eq!(&bytes[..32], end.block_hash.as_slice());
        assert_eq!(&bytes[32..64], end.send_root.as_slice());
        assert_eq!(&bytes[64..72], &0x7373u64.to_be_bytes());
        assert_eq!(&bytes[72..], &0x74u64.to_be_bytes());
        assert_eq!(EndState::from_bytes(&bytes), Some(end));
        assert_eq!(EndState::from_bytes(&bytes[..AFTER_GS_LEN - 1]), None);
        assert_eq!(EndState::from_bytes(&[0; AFTER_GS_LEN + 1]), None);
    }

    #[test]
    fn commitment_hashes_every_hop() {
        let (address, end) = fixture();
        let c = commit(address, &end);
        let (input, commitment) = &c.preimages[0];
        let (after_gs_hash, after_gs) = &c.preimages[1];

        assert_eq!(*input, c.input);
        assert_eq!(keccak256(commitment), c.input);
        assert_eq!(commitment.len(), COMMITMENT_LEN);
        assert_eq!(&commitment[..12], &[0; 12], "address is left-padded");
        assert_eq!(&commitment[12..32], address.as_slice());
        assert_eq!(&commitment[32..], after_gs_hash.as_slice());
        assert_eq!(keccak256(after_gs), *after_gs_hash);
        assert_eq!(after_gs.as_slice(), &end.to_bytes());
    }

    #[test]
    fn jump_writes_the_committed_end_state() {
        let (address, end) = fixture();
        let c = commit(address, &end);
        let mut oracle = MockOracle::serving(&c);

        let resolved = jump_to_recorded_end_state(&mut oracle);

        assert_eq!(
            resolved,
            ResolvedEndState {
                input: c.input,
                mel_config_address: address,
                end,
            }
        );
        assert_eq!(
            oracle.resolved,
            vec![c.input, c.preimages[1].0],
            "exactly the two hops, in order"
        );
        assert_eq!(oracle.last_block_hash, Some(end.block_hash));
        assert_eq!(oracle.send_root, Some(end.send_root));
        assert_eq!(oracle.inbox_position, Some(end.batch));
        assert_eq!(oracle.position_within_message, Some(end.pos_in_batch));
    }

    #[test]
    #[should_panic(expected = "commitment preimage")]
    fn jump_rejects_a_commitment_of_the_wrong_length() {
        let (address, _) = fixture();
        // A bare address word under its own keccak: a genuine preimage, wrong shape.
        let word = B256::left_padding_from(address.as_slice());
        let input = keccak256(word);
        let mut oracle = MockOracle {
            input,
            preimages: [(input, word.to_vec())].into_iter().collect(),
            ..MockOracle::default()
        };
        jump_to_recorded_end_state(&mut oracle);
    }

    #[test]
    #[should_panic(expected = "not left-padded")]
    fn jump_rejects_an_address_word_that_is_not_left_padded() {
        let (address, end) = fixture();
        let mut c = commit(address, &end);
        c.preimages[0].1[0] = 0x01;
        c.preimages[0].0 = keccak256(&c.preimages[0].1);
        c.input = c.preimages[0].0;
        let mut oracle = MockOracle::serving(&c);
        jump_to_recorded_end_state(&mut oracle);
    }

    #[test]
    #[should_panic(expected = "afterGS preimage does not hash to its key")]
    fn jump_rejects_a_preimage_that_does_not_hash_to_its_key() {
        let (address, end) = fixture();
        let mut c = commit(address, &end);
        c.preimages[1].1[0] ^= 0xff;
        let mut oracle = MockOracle::serving(&c);
        jump_to_recorded_end_state(&mut oracle);
        assert!(oracle.last_block_hash.is_none(), "nothing may be written");
    }
}
