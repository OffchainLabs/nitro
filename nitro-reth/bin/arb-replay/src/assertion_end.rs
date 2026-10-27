// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

//! Whether a MEL run has executed every batch the Bridge held at its target block.

use alloy_primitives::{Address, B256, b256};
use arb_chain_state::PreimageResolver;
use mel_chain_storage::{AccumulatorRequest, ParentChainState, ReadError};

/// `keccak256("genesis")`, the genesis assertion's target; it names no block.
pub const GENESIS_TARGET_PARENT_CHAIN_BLOCK_HASH: B256 =
    b256!("11f1efd0825aa3c737ce7a3831438f918cc83545afbed69e69fddee7e6fd5811");

pub fn batch_count_at_target<R: PreimageResolver>(
    resolver: R,
    target: B256,
    config: Address,
) -> Result<u64, ReadError> {
    let state = ParentChainState::open(resolver, target, config)?;
    Ok(AccumulatorRequest::default().read(&state)?.batch_count)
}

/// Exact, not a threshold: a finished batch moves the run to the start of the next one.
pub fn reached_batch_count(batch: u64, pos_in_batch: u64, batch_count: u64) -> bool {
    batch == batch_count && pos_in_batch == 0
}

/// Panics, which traps the machine, if the position is past the start of batch `batch_count`:
/// no correct run reaches a batch the target block does not hold.
pub fn assert_batch_in_bounds(batch: u64, pos_in_batch: u64, batch_count: u64) {
    assert!(
        batch < batch_count || (batch == batch_count && pos_in_batch == 0),
        "position ({batch}, {pos_in_batch}) is past the target batch count {batch_count}"
    );
}

#[cfg(test)]
mod tests {
    use alloy_primitives::keccak256;
    use arb_chain_state::StorageReadError;
    use mel_chain_storage::test_utils::{MEL_CONFIG, record_batch_count};

    use super::*;

    #[test]
    fn genesis_target_parent_chain_block_hash_is_the_contracts_constant() {
        assert_eq!(GENESIS_TARGET_PARENT_CHAIN_BLOCK_HASH, keccak256("genesis"));
    }

    #[test]
    fn batch_count_at_target_reads_the_bridge_sequencer_batch_count() {
        let (preimages, target) = record_batch_count(3);
        assert_eq!(
            batch_count_at_target(&preimages, target, MEL_CONFIG).unwrap(),
            3
        );
    }

    #[test]
    fn batch_count_at_target_errors_without_the_target_header() {
        let (preimages, _) = record_batch_count(3);
        let missing = B256::repeat_byte(0x70);
        assert!(matches!(
            batch_count_at_target(&preimages, missing, MEL_CONFIG),
            Err(ReadError::Storage(StorageReadError::HeaderUnresolved { block_hash, .. }))
                if block_hash == missing
        ));
    }

    #[test]
    fn reached_batch_count_only_at_the_start_of_the_batch_past_the_last() {
        for (batch, pos, count, want) in [
            (3, 0, 3, true),
            (0, 0, 0, true),
            (2, 0, 3, false),
            (2, 5, 3, false),
            (3, 1, 3, false),
            (4, 0, 3, false),
        ] {
            assert_eq!(
                reached_batch_count(batch, pos, count),
                want,
                "({batch}, {pos}) against {count}"
            );
        }
    }

    #[test]
    fn assert_batch_in_bounds_accepts_positions_up_to_the_batch_count() {
        for (batch, pos) in [(0, 0), (2, 7), (3, 0)] {
            assert_batch_in_bounds(batch, pos, 3);
        }
    }

    #[test]
    #[should_panic(expected = "position (3, 1) is past the target batch count 3")]
    fn assert_batch_in_bounds_rejects_a_position_inside_the_batch_at_the_count() {
        assert_batch_in_bounds(3, 1, 3);
    }

    #[test]
    #[should_panic(expected = "position (4, 0) is past the target batch count 3")]
    fn assert_batch_in_bounds_rejects_a_batch_past_the_count() {
        assert_batch_in_bounds(4, 0, 3);
    }
}
