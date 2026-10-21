// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
mod error;

use alloy_primitives::{B256, keccak256};
use arb_storage::{Storage, StorageBackedUint64, StorageBackend, SystemStateBackend};
pub use error::BlockhashesError;
use revm::Database;

/// The L1 block number this subspace tracks, at its first slot.
pub const L1_BLOCK_NUMBER_OFFSET: u64 = 0;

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
        if number >= current_number || number + 256 < current_number {
            return Ok(None);
        }
        let hash = self.backing_storage.get_by_uint64(1 + (number % 256))?;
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
