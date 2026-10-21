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

use alloy_primitives::{Address, B256};
use arb_chain_state::PreimageResolver;
use arb_wavmio::{HaltStatus, PreimageType, WavmioOracle};

use crate::assertion_end::{
    GENESIS_TARGET_PARENT_CHAIN_BLOCK_HASH, batch_count_at_target, reached_batch_count,
};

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

/// A malformed preimage or an unreadable target state panics, which traps the machine.
pub fn run<O: WavmioOracle, R: PreimageResolver>(
    oracle: &mut O,
    resolver: R,
    standin_payload_hash: B256,
    config: Address,
) -> HaltStatus {
    let (target, end) = read_recorded_end_state(oracle, standin_payload_hash);
    if target == GENESIS_TARGET_PARENT_CHAIN_BLOCK_HASH {
        println!("arb-replay mel halt: genesis, finished");
        return HaltStatus::Finished;
    }
    let batch_count = batch_count_at_target(resolver, target, config)
        .unwrap_or_else(|err| panic!("batch count at target {target}: {err}"));
    let (batch, pos_in_batch) = (oracle.inbox_position(), oracle.position_within_message());
    if reached_batch_count(batch, pos_in_batch, batch_count) {
        println!("arb-replay mel halt: started at batch count {batch_count}, finished");
        return HaltStatus::Finished;
    }

    // Provisional (NIT-5968): one jump stands in for any number of blocks.
    oracle.set_last_block_hash(end.block_hash);
    oracle.set_send_root(end.send_root);
    oracle.set_inbox_position(end.batch);
    oracle.set_position_within_message(end.pos_in_batch);
    println!("arb-replay mel exit-early: ok (target block {target}, {end})");

    let halt = match reached_batch_count(end.batch, end.pos_in_batch, batch_count) {
        true => HaltStatus::Finished,
        false => HaltStatus::Yielded,
    };
    println!("arb-replay mel halt: batch count {batch_count}, {halt:?}");
    halt
}

fn read_recorded_end_state<O: WavmioOracle>(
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

/// The keccak preimage of `hash`, which must be `len` bytes.
fn resolve_exact<O: WavmioOracle>(oracle: &O, hash: B256, len: usize, what: &str) -> Vec<u8> {
    let bytes = oracle.resolve_typed_preimage(PreimageType::Keccak256, hash);
    assert_eq!(bytes.len(), len, "{what} preimage has the wrong length");
    bytes
}

#[cfg(test)]
mod tests {
    use std::{cell::RefCell, collections::HashMap};

    use alloy_primitives::{Address, B256, b256, keccak256};
    use arb_chain_state::Preimages;
    use arb_wavmio::{HaltStatus, PreimageType, WavmioOracle};
    use mel_chain_storage::test_utils::{MEL_CONFIG, record_batch_count};

    use super::{END_GLOBAL_STATE_LEN, EndGlobalState, STANDIN_PAYLOAD_LEN, StandinPayload, run};
    use crate::assertion_end::GENESIS_TARGET_PARENT_CHAIN_BLOCK_HASH;

    /// Serves preimages under the stand-in payload hash it is given and records what
    /// replay wrote. Anything the stand-in must not touch is unreachable,
    /// mirroring a host trap.
    #[derive(Debug, Default)]
    struct MockOracle {
        // What the oracle serves.
        standin_payload_hash: B256, // what the host serves as the target parent-chain block hash
        preimages: HashMap<B256, Vec<u8>>,
        start: (u64, u64), // inbox position, position within message
        // What replay asked for and wrote.
        resolved: RefCell<Vec<B256>>,
        last_block_hash: Option<B256>,
        send_root: Option<B256>,
        inbox_position: Option<u64>,
        position_within_message: Option<u64>,
    }

    impl MockOracle {
        /// What the Go recorder serves for `target_parent_chain_block_hash` and `end_global_state`.
        fn serving(target_parent_chain_block_hash: B256, end_global_state: Vec<u8>) -> Self {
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
                standin_payload_hash,
                preimages,
                ..Self::default()
            }
        }

        fn starting_at(mut self, batch: u64, pos_in_batch: u64) -> Self {
            self.start = (batch, pos_in_batch);
            self
        }

        fn run(&mut self, target_state: &Preimages) -> HaltStatus {
            let standin_payload_hash = self.standin_payload_hash;
            run(self, target_state, standin_payload_hash, MEL_CONFIG)
        }

        fn wrote_nothing(&self) -> bool {
            self.last_block_hash.is_none()
                && self.send_root.is_none()
                && self.inbox_position.is_none()
                && self.position_within_message.is_none()
        }
    }

    impl WavmioOracle for MockOracle {
        fn last_block_hash(&self) -> B256 {
            unreachable!("the stand-in never reads the last block hash")
        }

        fn set_last_block_hash(&mut self, hash: B256) {
            self.last_block_hash = Some(hash);
        }

        fn set_send_root(&mut self, root: B256) {
            self.send_root = Some(root);
        }

        fn target_parent_chain_block_hash(&self) -> B256 {
            unreachable!("the caller passes the served target parent-chain block hash in")
        }

        fn mel_config_address(&self) -> Address {
            unreachable!("the caller passes the MEL config address in")
        }

        fn inbox_position(&self) -> u64 {
            self.start.0
        }

        fn set_inbox_position(&mut self, pos: u64) {
            self.inbox_position = Some(pos);
        }

        fn position_within_message(&self) -> u64 {
            self.start.1
        }

        fn set_position_within_message(&mut self, pos: u64) {
            self.position_within_message = Some(pos);
        }

        fn read_inbox_message(&self, _msg_num: u64) -> Vec<u8> {
            unreachable!("the stand-in never reads the inbox")
        }

        fn read_delayed_inbox_message(&self, _seq_num: u64) -> Vec<u8> {
            unreachable!("the stand-in never reads the inbox")
        }

        fn resolve_typed_preimage(&self, ty: PreimageType, hash: B256) -> Vec<u8> {
            assert!(
                matches!(ty, PreimageType::Keccak256),
                "both hops are keccak preimages"
            );
            self.resolved.borrow_mut().push(hash);
            self.preimages
                .get(&hash)
                .cloned()
                .unwrap_or_else(|| panic!("no preimage served for {hash}"))
        }

        fn validate_certificate(&self, _ty: PreimageType, _hash: B256) -> bool {
            unreachable!("the stand-in never validates a certificate")
        }
    }

    const TARGET_PARENT_CHAIN_BLOCK_HASH: B256 = B256::repeat_byte(0x70);
    const BATCH_COUNT: u64 = 3;

    fn fixture() -> EndGlobalState {
        EndGlobalState {
            block_hash: B256::repeat_byte(0x71),
            send_root: B256::repeat_byte(0x72),
            batch: 0x7373,
            pos_in_batch: 0x74,
        }
    }

    fn end_at(batch: u64, pos_in_batch: u64) -> EndGlobalState {
        EndGlobalState {
            batch,
            pos_in_batch,
            ..fixture()
        }
    }

    fn standin_to(end: &EndGlobalState) -> (MockOracle, Preimages) {
        let (target_state, target) = record_batch_count(BATCH_COUNT);
        (
            MockOracle::serving(target, end.to_bytes().to_vec()),
            target_state,
        )
    }

    fn assert_wrote(oracle: &MockOracle, end: &EndGlobalState) {
        assert_eq!(oracle.last_block_hash, Some(end.block_hash));
        assert_eq!(oracle.send_root, Some(end.send_root));
        assert_eq!(oracle.inbox_position, Some(end.batch));
        assert_eq!(oracle.position_within_message, Some(end.pos_in_batch));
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
    fn standin_payload_hash_matches_the_go_recorder() {
        let oracle = MockOracle::serving(
            TARGET_PARENT_CHAIN_BLOCK_HASH,
            fixture().to_bytes().to_vec(),
        );
        // Pinned in Go's `melstandin` tests too.
        assert_eq!(
            oracle.standin_payload_hash,
            b256!("1b2069217d5ca21173b53aca718f5b64e445bc6810b62d13e1b8b981b61ed95d")
        );
    }

    #[test]
    fn run_yields_with_the_end_state_short_of_the_batch_count() {
        let end = end_at(BATCH_COUNT - 1, 5);
        let (mut oracle, target_state) = standin_to(&end);

        assert_eq!(oracle.run(&target_state), HaltStatus::Yielded);
        assert_eq!(
            *oracle.resolved.borrow(),
            vec![oracle.standin_payload_hash, keccak256(end.to_bytes())],
            "the stand-in payload, then the end global state; the target state comes from the resolver"
        );
        assert_wrote(&oracle, &end);
    }

    #[test]
    fn run_finishes_with_the_end_state_exactly_at_the_batch_count() {
        let end = end_at(BATCH_COUNT, 0);
        let (mut oracle, target_state) = standin_to(&end);

        assert_eq!(oracle.run(&target_state), HaltStatus::Finished);
        assert_wrote(&oracle, &end);
    }

    #[test]
    fn run_yields_with_the_end_state_inside_the_batch_at_the_count() {
        let end = end_at(BATCH_COUNT, 1);
        let (mut oracle, target_state) = standin_to(&end);

        assert_eq!(oracle.run(&target_state), HaltStatus::Yielded);
        assert_wrote(&oracle, &end);
    }

    #[test]
    fn run_finishes_without_writing_when_started_at_the_batch_count() {
        let (oracle, target_state) = standin_to(&end_at(BATCH_COUNT + 1, 0));
        let mut oracle = oracle.starting_at(BATCH_COUNT, 0);

        assert_eq!(oracle.run(&target_state), HaltStatus::Finished);
        assert!(oracle.wrote_nothing());
    }

    #[test]
    fn run_finishes_at_genesis_without_reading_the_target_state() {
        let mut oracle = MockOracle::serving(
            GENESIS_TARGET_PARENT_CHAIN_BLOCK_HASH,
            fixture().to_bytes().to_vec(),
        )
        .starting_at(1, 0);

        assert_eq!(oracle.run(&Preimages::new()), HaltStatus::Finished);
        assert!(oracle.wrote_nothing());
    }

    #[test]
    #[should_panic(expected = "batch count at target")]
    fn run_traps_without_the_target_state() {
        let (mut oracle, _) = standin_to(&fixture());
        oracle.run(&Preimages::new());
    }

    #[test]
    #[should_panic(expected = "stand-in payload preimage has the wrong length")]
    fn run_rejects_a_payload_of_the_wrong_length() {
        let mut oracle = MockOracle::serving_payload(TARGET_PARENT_CHAIN_BLOCK_HASH.to_vec(), []);
        oracle.run(&Preimages::new());
    }

    #[test]
    #[should_panic(expected = "end global state preimage has the wrong length")]
    fn run_rejects_an_end_global_state_of_the_wrong_length() {
        // A genuine preimage, wrong shape.
        let mut oracle = MockOracle::serving(
            TARGET_PARENT_CHAIN_BLOCK_HASH,
            fixture().to_bytes()[..END_GLOBAL_STATE_LEN - 1].to_vec(),
        );
        oracle.run(&Preimages::new());
    }
}
