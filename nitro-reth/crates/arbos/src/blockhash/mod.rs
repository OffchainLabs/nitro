// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
mod error;

use std::{array::from_fn, sync::LazyLock};

use alloy_primitives::{B256, U256, keccak256};
use arb_storage::{
    ARBOS_STATE_ADDRESS, Storage, StorageBackedUint64, StorageBackend, SystemStateBackend,
    layout::{BLOCKHASHES_SUBSPACE, subspace_slot},
};
pub use error::BlockhashesError;
use revm::Database;

use crate::header::{SlotReader, read_storage_hash, read_storage_u64_be};

/// The L1 block number this subspace tracks, at its first slot.
pub const L1_BLOCK_NUMBER_OFFSET: u64 = 0;

/// How many L1 block hashes the ring buffer keeps.
const RING_SIZE: u64 = 256;

/// The ring-buffer offset holding L1 block `number`'s hash, if the buffer still holds
/// it. `l1_block_number` is the stored counter: one past the last recorded L1 block.
fn ring_offset(l1_block_number: u64, number: u64) -> Option<u64> {
    let in_window = number < l1_block_number && number.saturating_add(RING_SIZE) >= l1_block_number;
    in_window.then_some(1 + number % RING_SIZE)
}

fn ring_slot(offset: u64) -> U256 {
    static SLOTS: LazyLock<[U256; 1 + RING_SIZE as usize]> =
        LazyLock::new(|| from_fn(|offset| subspace_slot(BLOCKHASHES_SUBSPACE, offset as u64)));
    SLOTS[offset as usize]
}

pub fn l1_block_hash<R: SlotReader>(reader: &R, number: u64) -> Result<Option<B256>, R::Error> {
    let counter_slot = ring_slot(L1_BLOCK_NUMBER_OFFSET);
    let l1_block_number =
        read_storage_u64_be(reader, ARBOS_STATE_ADDRESS, counter_slot)?.unwrap_or(0);
    let Some(offset) = ring_offset(l1_block_number, number) else {
        return Ok(None);
    };
    let hash = read_storage_hash(reader, ARBOS_STATE_ADDRESS, ring_slot(offset))?;
    Ok(Some(hash.unwrap_or(B256::ZERO)))
}

pub struct Blockhashes<'a, D> {
    backing_storage: Storage<'a, D>,
    l1_block_number: StorageBackedUint64,
}

pub fn initialize_blockhashes<D: Database>(_backing_storage: &Storage<'_, D>) {
    // no-op: next_block_number is already zero
}

pub fn open_blockhashes<D>(backing_storage: Storage<'_, D>) -> Blockhashes<'_, D> {
    let l1_block_number =
        StorageBackedUint64::new(backing_storage.base_key(), L1_BLOCK_NUMBER_OFFSET);
    Blockhashes {
        backing_storage,
        l1_block_number,
    }
}

impl<D: Database> Blockhashes<'_, D> {
    pub fn l1_block_number<B: SystemStateBackend>(
        &self,
        backend: &mut B,
    ) -> Result<u64, BlockhashesError> {
        Ok(self.l1_block_number.get(backend)?)
    }

    pub fn block_hash<B: SystemStateBackend>(
        &self,
        backend: &mut B,
        number: u64,
    ) -> Result<Option<B256>, BlockhashesError> {
        let current_number = self.l1_block_number.get(backend)?;
        let Some(offset) = ring_offset(current_number, number) else {
            return Ok(None);
        };
        let hash = self.backing_storage.get_by_uint64(offset)?;
        Ok(Some(hash))
    }

    pub fn record_new_l1_block<B: StorageBackend>(
        &self,
        backend: &mut B,
        number: u64,
        block_hash: B256,
        arbos_version: u64,
    ) -> Result<(), BlockhashesError> {
        let mut next_number = self.l1_block_number.get(backend)?;

        if number < next_number {
            return Ok(());
        }

        if next_number + 256 < number {
            next_number = number - 256;
        }

        while next_number + 1 < number {
            next_number += 1;

            let mut next_num_buf = [0u8; 8];
            if arbos_version >= 8 {
                next_num_buf.copy_from_slice(&next_number.to_le_bytes());
            }

            let mut combined = Vec::with_capacity(40);
            combined.extend_from_slice(block_hash.as_slice());
            combined.extend_from_slice(&next_num_buf);
            let fill = keccak256(&combined);

            self.backing_storage
                .set_by_uint64(1 + (next_number % 256), fill)?;
        }

        self.backing_storage
            .set_by_uint64(1 + (number % 256), block_hash)?;
        Ok(self.l1_block_number.set(backend, number + 1)?)
    }
}

#[cfg(test)]
mod tests {
    use std::collections::HashMap;

    use alloy_primitives::{Address, U256};

    use super::*;

    fn reader(slots: HashMap<U256, U256>) -> impl SlotReader<Error = core::convert::Infallible> {
        move |address: Address, slot: B256| {
            assert_eq!(
                address, ARBOS_STATE_ADDRESS,
                "the ring buffer lives in ArbOS state"
            );
            Ok(slots.get(&U256::from_be_bytes(slot.0)).copied())
        }
    }

    /// The slots `record_new_l1_block` leaves behind: the counter, then one hash per block.
    fn recorded(counter: u64, hashes: &[(u64, B256)]) -> HashMap<U256, U256> {
        let mut slots = HashMap::new();
        slots.insert(
            subspace_slot(BLOCKHASHES_SUBSPACE, L1_BLOCK_NUMBER_OFFSET),
            U256::from(counter),
        );
        for (number, hash) in hashes {
            slots.insert(
                subspace_slot(BLOCKHASHES_SUBSPACE, 1 + number % RING_SIZE),
                U256::from_be_bytes(hash.0),
            );
        }
        slots
    }

    #[test]
    fn the_window_is_the_256_blocks_before_the_counter() {
        assert_eq!(ring_offset(500, 499), Some(1 + 499 % 256));
        assert_eq!(ring_offset(500, 244), Some(1 + 244));
        assert_eq!(ring_offset(500, 243), None);
        assert_eq!(ring_offset(500, 500), None);
        assert_eq!(ring_offset(0, 0), None);
        assert_eq!(ring_offset(1, 0), Some(1));
    }

    #[test]
    fn reads_the_recorded_hash_for_a_block_in_the_window() {
        let hash = B256::repeat_byte(0xab);
        let reader = reader(recorded(501, &[(500, hash)]));
        assert_eq!(l1_block_hash(&reader, 500).unwrap(), Some(hash));
    }

    #[test]
    fn blocks_outside_the_window_have_no_hash() {
        let reader = reader(recorded(501, &[(500, B256::repeat_byte(0xab))]));
        assert_eq!(l1_block_hash(&reader, 501).unwrap(), None);
        assert_eq!(l1_block_hash(&reader, 244).unwrap(), None);
    }

    #[test]
    fn an_unwritten_slot_inside_the_window_reads_as_the_zero_hash() {
        let reader = reader(recorded(10, &[]));
        assert_eq!(l1_block_hash(&reader, 9).unwrap(), Some(B256::ZERO));
    }

    #[test]
    fn an_uninitialized_state_has_no_hashes() {
        let reader = reader(HashMap::new());
        assert_eq!(l1_block_hash(&reader, 0).unwrap(), None);
    }
}
