// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

//! TEMPORARY (NIT-5968): delete this file once the real MEL0 driver lands.
//!
//! MEL0 exit-early stand-in. The recorder (`validator/mel0standin`) serves
//! `keccak256(afterGS)` as the target block hash; replay resolves the preimage
//! and writes it to the global state instead of executing anything.
//!
//! ```text
//! targetBlockHash = keccak256(afterGS)
//! afterGS         = blockHash ‖ sendRoot ‖ batch ‖ posInBatch   // 32 + 32 + 8 + 8 bytes
//! ```

use core::fmt;

use alloy_primitives::{B256, keccak256};
use arb_wavmio::{PreimageType, WavmioOracle};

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

/// Resolves `afterGS` from the target block hash and writes the four registers.
/// A malformed preimage panics, which traps the machine.
pub fn jump_to_recorded_end_state<O: WavmioOracle>(oracle: &mut O) -> EndState {
    let hash = oracle.target_block_hash();
    let after_gs = oracle.resolve_typed_preimage(PreimageType::Keccak256, hash);
    assert_eq!(
        keccak256(&after_gs),
        hash,
        "afterGS preimage does not hash to its key"
    );
    let end = EndState::from_bytes(&after_gs).expect("afterGS preimage has the wrong length");

    oracle.set_last_block_hash(end.block_hash);
    oracle.set_send_root(end.send_root);
    oracle.set_inbox_position(end.batch);
    oracle.set_position_within_message(end.pos_in_batch);
    println!("arb-replay mel0 exit-early: ok ({end})");
    end
}

#[cfg(test)]
mod tests {
    use std::collections::HashMap;

    use alloy_primitives::{Address, B256, keccak256};
    use arb_wavmio::{PreimageType, WavmioOracle};

    use super::{AFTER_GS_LEN, EndState, jump_to_recorded_end_state};

    /// Serves one preimage under the target block hash and records what replay
    /// wrote. Anything the stand-in must not touch is unreachable, mirroring a
    /// host trap.
    #[derive(Debug, Default)]
    struct MockOracle {
        target_block_hash: B256,
        preimages: HashMap<B256, Vec<u8>>,
        resolved: Vec<B256>,
        last_block_hash: Option<B256>,
        send_root: Option<B256>,
        inbox_position: Option<u64>,
        position_within_message: Option<u64>,
    }

    impl MockOracle {
        /// What the Go recorder serves for `after_gs`.
        fn serving(after_gs: Vec<u8>) -> Self {
            let target_block_hash = keccak256(&after_gs);
            Self {
                target_block_hash,
                preimages: HashMap::from([(target_block_hash, after_gs)]),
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
            self.target_block_hash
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
                "afterGS is a keccak preimage"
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
        let mut oracle = MockOracle::serving(end.to_bytes().to_vec());

        assert_eq!(jump_to_recorded_end_state(&mut oracle), end);
        assert_eq!(
            oracle.resolved,
            vec![oracle.target_block_hash],
            "exactly one hop"
        );
        assert_eq!(oracle.last_block_hash, Some(end.block_hash));
        assert_eq!(oracle.send_root, Some(end.send_root));
        assert_eq!(oracle.inbox_position, Some(end.batch));
        assert_eq!(oracle.position_within_message, Some(end.pos_in_batch));
    }

    #[test]
    #[should_panic(expected = "afterGS preimage has the wrong length")]
    fn jump_rejects_a_preimage_of_the_wrong_length() {
        // A genuine preimage, wrong shape.
        let mut oracle = MockOracle::serving(fixture().to_bytes()[..AFTER_GS_LEN - 1].to_vec());
        jump_to_recorded_end_state(&mut oracle);
    }

    #[test]
    #[should_panic(expected = "afterGS preimage does not hash to its key")]
    fn jump_rejects_a_preimage_that_does_not_hash_to_its_key() {
        let mut oracle = MockOracle::serving(fixture().to_bytes().to_vec());
        let key = oracle.target_block_hash;
        oracle.preimages.get_mut(&key).unwrap()[0] ^= 0xff;
        jump_to_recorded_end_state(&mut oracle);
    }
}
