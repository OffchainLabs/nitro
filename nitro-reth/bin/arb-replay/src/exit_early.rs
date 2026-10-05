// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

//! TEMPORARY (NIT-5968): delete this file once the real MEL0 driver lands.
//!
//! MEL0 exit-early stand-in. The recorder (`validator/mel0standin`) piggybacks
//! the end state on the target block hash; replay unwraps both and writes the
//! end state to the global state instead of executing anything.
//!
//! ```text
//! served target block hash = keccak256(targetBlockHash ‖ keccak256(afterGS))   // 64-byte preimage
//! afterGS                  = blockHash ‖ sendRoot ‖ batch ‖ posInBatch         // 32 + 32 + 8 + 8 bytes
//! ```

use core::fmt;

use alloy_primitives::{B256, keccak256};
use arb_wavmio::{PreimageType, WavmioOracle};

pub const COMMITMENT_LEN: usize = 64;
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

/// Unwraps the served target block hash into the real one and `afterGS`, and
/// writes the four registers. A malformed preimage panics, which traps the machine.
pub fn jump_to_recorded_end_state<O: WavmioOracle>(oracle: &mut O) -> (B256, EndState) {
    let input = oracle.target_block_hash();
    let commitment = resolve_checked(oracle, input, COMMITMENT_LEN, "commitment");
    let target_block_hash = B256::from_slice(&commitment[..32]);
    let after_gs_hash = B256::from_slice(&commitment[32..]);
    let after_gs = resolve_checked(oracle, after_gs_hash, AFTER_GS_LEN, "afterGS");
    let end = EndState::from_bytes(&after_gs).expect("length checked above");

    oracle.set_last_block_hash(end.block_hash);
    oracle.set_send_root(end.send_root);
    oracle.set_inbox_position(end.batch);
    oracle.set_position_within_message(end.pos_in_batch);
    println!("arb-replay mel0 exit-early: ok (target block {target_block_hash}, {end})");
    (target_block_hash, end)
}

fn resolve_checked<O: WavmioOracle>(oracle: &mut O, hash: B256, len: usize, what: &str) -> Vec<u8> {
    let bytes = oracle.resolve_typed_preimage(PreimageType::Keccak256, hash);
    assert_eq!(
        keccak256(&bytes),
        hash,
        "{what} preimage does not hash to its key"
    );
    assert_eq!(bytes.len(), len, "{what} preimage has the wrong length");
    bytes
}

#[cfg(test)]
mod tests {
    use std::collections::HashMap;

    use alloy_primitives::{Address, B256, b256, keccak256};
    use arb_wavmio::{PreimageType, WavmioOracle};

    use super::{AFTER_GS_LEN, EndState, jump_to_recorded_end_state};

    /// Serves preimages under the target block hash it is given and records what
    /// replay wrote. Anything the stand-in must not touch is unreachable,
    /// mirroring a host trap.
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
        /// What the Go recorder serves for `target_block_hash` and `after_gs`.
        fn serving(target_block_hash: B256, after_gs: Vec<u8>) -> Self {
            let after_gs_hash = keccak256(&after_gs);
            Self::serving_commitment(
                [target_block_hash.as_slice(), after_gs_hash.as_slice()].concat(),
                [(after_gs_hash, after_gs)],
            )
        }

        fn serving_commitment(
            commitment: Vec<u8>,
            others: impl IntoIterator<Item = (B256, Vec<u8>)>,
        ) -> Self {
            let input = keccak256(&commitment);
            let mut preimages = HashMap::from([(input, commitment)]);
            preimages.extend(others);
            Self {
                input,
                preimages,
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

        fn target_block_hash(&mut self) -> B256 {
            self.input
        }

        fn mel_config_address(&mut self) -> Address {
            unreachable!("the stand-in never reads the MEL config address")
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
                "both hops are keccak preimages"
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

    const TARGET_BLOCK_HASH: B256 = B256::repeat_byte(0x70);

    fn fixture() -> EndState {
        EndState {
            block_hash: B256::repeat_byte(0x71),
            send_root: B256::repeat_byte(0x72),
            batch: 0x7373,
            pos_in_batch: 0x74,
        }
    }

    #[test]
    fn end_state_bytes_follow_the_global_state_layout() {
        let end = fixture();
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
    fn jump_writes_the_committed_end_state() {
        let end = fixture();
        let mut oracle = MockOracle::serving(TARGET_BLOCK_HASH, end.to_bytes().to_vec());
        // Pinned in Go's `mel0standin` tests too.
        assert_eq!(
            oracle.input,
            b256!("1b2069217d5ca21173b53aca718f5b64e445bc6810b62d13e1b8b981b61ed95d")
        );

        assert_eq!(
            jump_to_recorded_end_state(&mut oracle),
            (TARGET_BLOCK_HASH, end)
        );
        assert_eq!(
            oracle.resolved,
            vec![oracle.input, keccak256(end.to_bytes())],
            "the commitment, then afterGS"
        );
        assert_eq!(oracle.last_block_hash, Some(end.block_hash));
        assert_eq!(oracle.send_root, Some(end.send_root));
        assert_eq!(oracle.inbox_position, Some(end.batch));
        assert_eq!(oracle.position_within_message, Some(end.pos_in_batch));
    }

    #[test]
    #[should_panic(expected = "commitment preimage has the wrong length")]
    fn jump_rejects_a_commitment_of_the_wrong_length() {
        let mut oracle = MockOracle::serving_commitment(TARGET_BLOCK_HASH.to_vec(), []);
        jump_to_recorded_end_state(&mut oracle);
    }

    #[test]
    #[should_panic(expected = "afterGS preimage has the wrong length")]
    fn jump_rejects_an_after_gs_of_the_wrong_length() {
        // A genuine preimage, wrong shape.
        let mut oracle = MockOracle::serving(
            TARGET_BLOCK_HASH,
            fixture().to_bytes()[..AFTER_GS_LEN - 1].to_vec(),
        );
        jump_to_recorded_end_state(&mut oracle);
    }

    #[test]
    #[should_panic(expected = "afterGS preimage does not hash to its key")]
    fn jump_rejects_a_preimage_that_does_not_hash_to_its_key() {
        let mut oracle = MockOracle::serving(TARGET_BLOCK_HASH, fixture().to_bytes().to_vec());
        let after_gs_hash = keccak256(fixture().to_bytes());
        oracle.preimages.get_mut(&after_gs_hash).unwrap()[0] ^= 0xff;
        jump_to_recorded_end_state(&mut oracle);
    }
}
