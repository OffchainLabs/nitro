// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

//! The MEL build's run: it always ends by halting FINISHED or YIELDED.

use alloy_primitives::{Address, B256};
use arb_chain_state::PreimageResolver;
use arb_wavmio::{HaltStatus, WavmioOracle};

use crate::{
    assertion_end::{
        GENESIS_TARGET_PARENT_CHAIN_BLOCK_HASH, assert_batch_in_bounds, batch_count_at_target,
        reached_batch_count,
    },
    exit_early,
};

/// Runs the MEL replay on the host and halts the machine.
#[cfg(target_family = "wasm")]
pub fn run() -> ! {
    // Same host imports as the full build.
    arb_crypto::install();
    let mut oracle = arb_wavmio::HostOracle::ready();
    let resolver = arb_chain_state::OracleResolver::new(oracle);
    let status = run_with(&mut oracle, resolver);
    oracle.halt(status)
}

/// Runs the MEL replay and returns the status to halt with. A malformed preimage or an
/// unreadable target state panics, which traps the machine.
pub fn run_with<O: WavmioOracle, R: PreimageResolver>(oracle: &mut O, resolver: R) -> HaltStatus {
    let (target_parent_chain_block_hash, config) = read_mel_inputs(oracle);
    // TEMPORARY (NIT-5968): the stand-in hides the real target and end state behind the served
    // word.
    let (target, end) = exit_early::read_recorded_end_state(oracle, target_parent_chain_block_hash);
    if target == GENESIS_TARGET_PARENT_CHAIN_BLOCK_HASH {
        println!("arb-replay mel halt: genesis, finished");
        return HaltStatus::Finished;
    }
    let batch_count = batch_count_at_target(resolver, target, config)
        .unwrap_or_else(|err| panic!("batch count at target {target}: {err}"));
    if is_finished(oracle, batch_count) {
        println!("arb-replay mel halt: started at batch count {batch_count}, finished");
        return HaltStatus::Finished;
    }

    // TEMPORARY (NIT-5968): one jump stands in for any number of blocks.
    exit_early::jump_to_recorded_end_state(oracle, target, &end);

    let halt = match is_finished(oracle, batch_count) {
        true => HaltStatus::Finished,
        false => HaltStatus::Yielded,
    };
    println!("arb-replay mel halt: batch count {batch_count}, {halt:?}");
    halt
}

/// Reads the two parent-chain inputs MEL extraction runs up to, and echoes them
/// so the harness can assert both ends of each call.
///
/// An input the host never set (all ones, or zero) traps rather than being used.
/// A config word with non-zero high 12 bytes traps too: it is not an address
/// the host could have padded, so truncating it would hide a host bug.
fn read_mel_inputs(oracle: &impl WavmioOracle) -> (B256, Address) {
    let target_parent_chain_block_hash = oracle.target_parent_chain_block_hash();
    let mel_config_address = oracle.mel_config_address();
    println!(
        "arb-replay mel inputs: ok (target parent-chain block hash {target_parent_chain_block_hash}, mel config {mel_config_address})"
    );
    (target_parent_chain_block_hash, mel_config_address)
}

/// Whether the global-state registers sit at the batch count; panics if they are past it.
fn is_finished(oracle: &impl WavmioOracle, batch_count: u64) -> bool {
    let (batch, pos_in_batch) = (oracle.inbox_position(), oracle.position_within_message());
    assert_batch_in_bounds(batch, pos_in_batch, batch_count);
    reached_batch_count(batch, pos_in_batch, batch_count)
}

#[cfg(test)]
mod tests {
    use alloy_primitives::keccak256;
    use arb_chain_state::Preimages;
    use arb_wavmio::HaltStatus;
    use mel_chain_storage::test_utils::{MEL_CONFIG, record_batch_count};

    use super::run_with;
    use crate::{
        assertion_end::GENESIS_TARGET_PARENT_CHAIN_BLOCK_HASH,
        exit_early::{
            EndGlobalState,
            tests::{MockOracle, fixture},
        },
    };

    const BATCH_COUNT: u64 = 3;

    impl MockOracle {
        fn starting_at(mut self, batch: u64, pos_in_batch: u64) -> Self {
            self.start = (batch, pos_in_batch);
            self
        }

        fn run(&mut self, target_state: &Preimages) -> HaltStatus {
            self.config = MEL_CONFIG;
            run_with(self, target_state)
        }

        fn wrote_nothing(&self) -> bool {
            self.last_block_hash.is_none()
                && self.send_root.is_none()
                && self.inbox_position.is_none()
                && self.position_within_message.is_none()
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
    fn run_with_yields_with_the_end_state_short_of_the_batch_count() {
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
    fn run_with_finishes_with_the_end_state_exactly_at_the_batch_count() {
        let end = end_at(BATCH_COUNT, 0);
        let (mut oracle, target_state) = standin_to(&end);

        assert_eq!(oracle.run(&target_state), HaltStatus::Finished);
        assert_wrote(&oracle, &end);
    }

    #[test]
    #[should_panic(expected = "position (3, 1) is past the target batch count 3")]
    fn run_with_traps_on_an_end_state_past_the_batch_count() {
        let (mut oracle, target_state) = standin_to(&end_at(BATCH_COUNT, 1));
        oracle.run(&target_state);
    }

    #[test]
    #[should_panic(expected = "position (4, 0) is past the target batch count 3")]
    fn run_with_traps_on_a_start_past_the_batch_count() {
        let (oracle, target_state) = standin_to(&end_at(BATCH_COUNT, 0));
        let mut oracle = oracle.starting_at(BATCH_COUNT + 1, 0);
        oracle.run(&target_state);
    }

    #[test]
    fn run_with_finishes_without_writing_when_started_at_the_batch_count() {
        let (oracle, target_state) = standin_to(&end_at(BATCH_COUNT + 1, 0));
        let mut oracle = oracle.starting_at(BATCH_COUNT, 0);

        assert_eq!(oracle.run(&target_state), HaltStatus::Finished);
        assert!(oracle.wrote_nothing());
    }

    #[test]
    fn run_with_finishes_at_genesis_without_reading_the_target_state() {
        let mut oracle = MockOracle::serving(
            GENESIS_TARGET_PARENT_CHAIN_BLOCK_HASH,
            fixture().to_bytes().to_vec(),
        )
        .starting_at(1, 0);

        assert_eq!(oracle.run(&Preimages::new()), HaltStatus::Finished);
        assert!(oracle.wrote_nothing());
    }

    #[test]
    #[should_panic(expected = "no header preimage for block")]
    fn run_with_traps_without_the_target_state() {
        let (mut oracle, _) = standin_to(&fixture());
        oracle.run(&Preimages::new());
    }
}
