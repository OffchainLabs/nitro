// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

//! TEMPORARY (NIT-5968): delete this file once the real MEL driver lands.
//!
//! MEL exit-early stand-in. The recorder (`validator/melstandin`) piggybacks
//! the end global state on the target parent-chain block hash; replay unwraps
//! both and writes the end global state to the registers instead of executing
//! anything. The caller reads the served word and passes it in.
//!
//! ```text
//! served target parent-chain block hash = keccak256(targetParentChainBlockHash ‖ keccak256(endGlobalState))   // 64-byte stand-in payload
//! endGlobalState                        = blockHash ‖ sendRoot ‖ batch ‖ posInBatch                           // 32 + 32 + 8 + 8 bytes
//! ```
//!
//! Both preimages are checked for length only. That they hash to their keys
//! is the host's guarantee, as for every other preimage replay reads.

use core::fmt;

use alloy_primitives::B256;
use arb_wavmio::{PreimageType, WavmioOracle};

pub const STANDIN_PAYLOAD_LEN: usize = 64;
pub const END_GLOBAL_STATE_LEN: usize = 80;

/// The preimage of the hash served as the target parent-chain block hash.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct StandinPayload {
    pub target_parent_chain_block_hash: B256,
    pub end_global_state_hash: B256,
}

impl StandinPayload {
    pub fn to_bytes(&self) -> [u8; STANDIN_PAYLOAD_LEN] {
        let mut out = [0u8; STANDIN_PAYLOAD_LEN];
        out[..32].copy_from_slice(self.target_parent_chain_block_hash.as_slice());
        out[32..].copy_from_slice(self.end_global_state_hash.as_slice());
        out
    }

    /// Inverse of [`Self::to_bytes`]; `None` unless exactly 64 bytes.
    pub fn from_bytes(bytes: &[u8]) -> Option<Self> {
        let bytes: &[u8; STANDIN_PAYLOAD_LEN] = bytes.try_into().ok()?;
        Some(Self {
            target_parent_chain_block_hash: B256::from_slice(&bytes[..32]),
            end_global_state_hash: B256::from_slice(&bytes[32..]),
        })
    }
}

/// The global state replay leaves behind, in `GlobalState` field order.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct EndGlobalState {
    pub block_hash: B256,
    pub send_root: B256,
    pub batch: u64,
    pub pos_in_batch: u64,
}

impl EndGlobalState {
    pub fn to_bytes(&self) -> [u8; END_GLOBAL_STATE_LEN] {
        let mut out = [0u8; END_GLOBAL_STATE_LEN];
        out[..32].copy_from_slice(self.block_hash.as_slice());
        out[32..64].copy_from_slice(self.send_root.as_slice());
        out[64..72].copy_from_slice(&self.batch.to_be_bytes());
        out[72..].copy_from_slice(&self.pos_in_batch.to_be_bytes());
        out
    }

    /// Inverse of [`Self::to_bytes`]; `None` unless exactly 80 bytes.
    pub fn from_bytes(bytes: &[u8]) -> Option<Self> {
        let bytes: &[u8; END_GLOBAL_STATE_LEN] = bytes.try_into().ok()?;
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

impl fmt::Display for EndGlobalState {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        write!(
            f,
            "block {}, send root {}, batch {}, pos {}",
            self.block_hash, self.send_root, self.batch, self.pos_in_batch
        )
    }
}

/// Unwraps `standin_payload_hash`, the target parent-chain block hash the host served,
/// into the real one and the end global state. A preimage of the wrong length panics,
/// which traps the machine.
pub fn read_recorded_end_state<O: WavmioOracle>(
    oracle: &O,
    standin_payload_hash: B256,
) -> (B256, EndGlobalState) {
    let payload = resolve_exact(
        oracle,
        standin_payload_hash,
        STANDIN_PAYLOAD_LEN,
        "stand-in payload",
    );
    let payload = StandinPayload::from_bytes(&payload).expect("length checked above");
    let end = resolve_exact(
        oracle,
        payload.end_global_state_hash,
        END_GLOBAL_STATE_LEN,
        "end global state",
    );
    let end = EndGlobalState::from_bytes(&end).expect("length checked above");
    (payload.target_parent_chain_block_hash, end)
}

/// Writes `end` to the four registers.
pub fn jump_to_recorded_end_state<O: WavmioOracle>(
    oracle: &mut O,
    target_parent_chain_block_hash: B256,
    end: &EndGlobalState,
) {
    oracle.set_last_block_hash(end.block_hash);
    oracle.set_send_root(end.send_root);
    oracle.set_inbox_position(end.batch);
    oracle.set_position_within_message(end.pos_in_batch);
    println!(
        "arb-replay mel exit-early: ok (target block {target_parent_chain_block_hash}, {end})"
    );
}

/// The keccak preimage of `hash`, which must be `len` bytes.
fn resolve_exact<O: WavmioOracle>(oracle: &O, hash: B256, len: usize, what: &str) -> Vec<u8> {
    let bytes = oracle.resolve_typed_preimage(PreimageType::Keccak256, hash);
    assert_eq!(bytes.len(), len, "{what} preimage has the wrong length");
    bytes
}

#[cfg(test)]
pub(crate) mod tests {
    use std::collections::HashMap;

    use alloy_primitives::{B256, b256, keccak256};

    use super::{
        END_GLOBAL_STATE_LEN, EndGlobalState, STANDIN_PAYLOAD_LEN, StandinPayload,
        jump_to_recorded_end_state, read_recorded_end_state,
    };
    use crate::test_utils::MockOracle;

    impl MockOracle {
        /// What the Go recorder serves for `target_parent_chain_block_hash` and `end_global_state`.
        pub(crate) fn serving(
            target_parent_chain_block_hash: B256,
            end_global_state: Vec<u8>,
        ) -> Self {
            let end_global_state_hash = keccak256(&end_global_state);
            Self::serving_payload(
                StandinPayload {
                    target_parent_chain_block_hash,
                    end_global_state_hash,
                }
                .to_bytes()
                .to_vec(),
                [(end_global_state_hash, end_global_state)],
            )
        }

        fn serving_payload(
            payload: Vec<u8>,
            other_preimages: impl IntoIterator<Item = (B256, Vec<u8>)>,
        ) -> Self {
            let standin_payload_hash = keccak256(&payload);
            let mut preimages = HashMap::from([(standin_payload_hash, payload)]);
            preimages.extend(other_preimages);
            Self {
                target_parent_chain_block_hash: standin_payload_hash,
                preimages,
                ..Self::default()
            }
        }
    }

    const TARGET_PARENT_CHAIN_BLOCK_HASH: B256 = B256::repeat_byte(0x70);

    pub(crate) fn fixture() -> EndGlobalState {
        EndGlobalState {
            block_hash: B256::repeat_byte(0x71),
            send_root: B256::repeat_byte(0x72),
            batch: 0x7373,
            pos_in_batch: 0x74,
        }
    }

    #[test]
    fn end_global_state_bytes_follow_the_global_state_layout() {
        let end = fixture();
        let bytes = end.to_bytes();
        assert_eq!(&bytes[..32], end.block_hash.as_slice());
        assert_eq!(&bytes[32..64], end.send_root.as_slice());
        assert_eq!(&bytes[64..72], &0x7373u64.to_be_bytes());
        assert_eq!(&bytes[72..], &0x74u64.to_be_bytes());
        assert_eq!(EndGlobalState::from_bytes(&bytes), Some(end));
        assert_eq!(
            EndGlobalState::from_bytes(&bytes[..END_GLOBAL_STATE_LEN - 1]),
            None
        );
        assert_eq!(
            EndGlobalState::from_bytes(&[0; END_GLOBAL_STATE_LEN + 1]),
            None
        );
    }

    #[test]
    fn standin_payload_bytes_are_the_two_hashes_in_order() {
        let payload = StandinPayload {
            target_parent_chain_block_hash: TARGET_PARENT_CHAIN_BLOCK_HASH,
            end_global_state_hash: keccak256(fixture().to_bytes()),
        };
        let bytes = payload.to_bytes();
        assert_eq!(&bytes[..32], TARGET_PARENT_CHAIN_BLOCK_HASH.as_slice());
        assert_eq!(&bytes[32..], payload.end_global_state_hash.as_slice());
        assert_eq!(StandinPayload::from_bytes(&bytes), Some(payload));
        assert_eq!(
            StandinPayload::from_bytes(&bytes[..STANDIN_PAYLOAD_LEN - 1]),
            None
        );
    }

    #[test]
    fn read_and_jump_write_the_served_end_global_state() {
        let end = fixture();
        let mut oracle =
            MockOracle::serving(TARGET_PARENT_CHAIN_BLOCK_HASH, end.to_bytes().to_vec());
        // Pinned in Go's `melstandin` tests too.
        assert_eq!(
            oracle.target_parent_chain_block_hash,
            b256!("1b2069217d5ca21173b53aca718f5b64e445bc6810b62d13e1b8b981b61ed95d")
        );

        let standin_payload_hash = oracle.target_parent_chain_block_hash;
        assert_eq!(
            read_recorded_end_state(&oracle, standin_payload_hash),
            (TARGET_PARENT_CHAIN_BLOCK_HASH, end)
        );
        jump_to_recorded_end_state(&mut oracle, TARGET_PARENT_CHAIN_BLOCK_HASH, &end);
        assert_eq!(
            *oracle.resolved.borrow(),
            vec![standin_payload_hash, keccak256(end.to_bytes())],
            "the stand-in payload, then the end global state"
        );
        assert_eq!(oracle.last_block_hash, Some(end.block_hash));
        assert_eq!(oracle.send_root, Some(end.send_root));
        assert_eq!(oracle.inbox_position, Some(end.batch));
        assert_eq!(oracle.position_within_message, Some(end.pos_in_batch));
    }

    #[test]
    #[should_panic(expected = "stand-in payload preimage has the wrong length")]
    fn read_rejects_a_payload_of_the_wrong_length() {
        let oracle = MockOracle::serving_payload(TARGET_PARENT_CHAIN_BLOCK_HASH.to_vec(), []);
        read_recorded_end_state(&oracle, oracle.target_parent_chain_block_hash);
    }

    #[test]
    #[should_panic(expected = "end global state preimage has the wrong length")]
    fn read_rejects_an_end_global_state_of_the_wrong_length() {
        // A genuine preimage, wrong shape.
        let oracle = MockOracle::serving(
            TARGET_PARENT_CHAIN_BLOCK_HASH,
            fixture().to_bytes()[..END_GLOBAL_STATE_LEN - 1].to_vec(),
        );
        read_recorded_end_state(&oracle, oracle.target_parent_chain_block_hash);
    }
}
