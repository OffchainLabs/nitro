// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
mod error;

use alloy_primitives::{B256, U256, keccak256};
use arb_storage::{Storage, StorageBackedUint64, StorageBackend, SystemStateBackend};
pub use error::MerkleAccumulatorError;
use revm::Database;

/// The number of leaves the accumulator holds, at its first slot.
pub const SIZE_OFFSET: u64 = 0;
/// Where the per-level partial hashes begin; level `n` lives at
/// `PARTIALS_BASE_OFFSET + n`.
pub const PARTIALS_BASE_OFFSET: u64 = 2;

/// Event emitted when a Merkle tree node is updated during append.
#[derive(Debug, Clone)]
pub struct MerkleTreeNodeEvent {
    pub level: u64,
    pub num_leaves: u64,
    pub hash: B256,
}

/// Storage-backed Merkle accumulator.
pub struct MerkleAccumulator<'a, D> {
    backing_storage: Storage<'a, D>,
    size: StorageBackedUint64,
}

pub fn initialize_merkle_accumulator<D: Database>(_sto: &Storage<'_, D>) {
    // no-op
}

pub fn open_merkle_accumulator<D>(sto: Storage<'_, D>) -> MerkleAccumulator<'_, D> {
    let size = StorageBackedUint64::new(sto.base_key(), SIZE_OFFSET);
    MerkleAccumulator {
        backing_storage: sto,
        size,
    }
}

/// Returns the number of partial tree hashes needed for a given size.
/// This is the bit-length of `size` (i.e. floor(log2(size)) + 1).
pub fn calc_num_partials(size: u64) -> u64 {
    if size == 0 {
        return 0;
    }
    64 - size.leading_zeros() as u64
}

impl<D> MerkleAccumulator<'_, D> {
    fn partial_slot(&self, level: u64) -> U256 {
        self.backing_storage.new_slot(PARTIALS_BASE_OFFSET + level)
    }

    fn read_partial<B: SystemStateBackend>(
        &self,
        backend: &mut B,
        level: u64,
    ) -> Result<B256, MerkleAccumulatorError> {
        let slot = self.partial_slot(level);
        let value = backend
            .sload_system(self.backing_storage.account(), slot)
            .map_err(Into::into)?;
        Ok(B256::from(value.to_be_bytes::<32>()))
    }

    fn write_partial<B: StorageBackend>(
        &self,
        backend: &mut B,
        level: u64,
        val: B256,
    ) -> Result<(), MerkleAccumulatorError> {
        let slot = self.partial_slot(level);
        backend
            .sstore(
                self.backing_storage.account(),
                slot,
                U256::from_be_bytes(val.0),
            )
            .map_err(Into::into)?;
        Ok(())
    }

    pub fn append<B: StorageBackend>(
        &self,
        backend: &mut B,
        item_hash: B256,
    ) -> Result<Vec<MerkleTreeNodeEvent>, MerkleAccumulatorError> {
        let current_size = self.size.get(backend)?;
        let new_size = current_size + 1;
        self.size.set(backend, new_size)?;

        let mut events = Vec::new();
        let mut level = 0u64;
        let mut so_far = keccak256(item_hash.as_slice());

        loop {
            if level == calc_num_partials(current_size) {
                self.write_partial(backend, level, so_far)?;
                return Ok(events);
            }

            let this_level = self.read_partial(backend, level)?;
            if this_level == B256::ZERO {
                self.write_partial(backend, level, so_far)?;
                return Ok(events);
            }

            let mut combined = Vec::with_capacity(64);
            combined.extend_from_slice(this_level.as_slice());
            combined.extend_from_slice(so_far.as_slice());
            so_far = keccak256(&combined);

            self.write_partial(backend, level, B256::ZERO)?;

            level += 1;
            events.push(MerkleTreeNodeEvent {
                level,
                num_leaves: new_size - 1,
                hash: so_far,
            });
        }
    }

    pub fn size<B: SystemStateBackend>(
        &self,
        backend: &mut B,
    ) -> Result<u64, MerkleAccumulatorError> {
        Ok(self.size.get(backend)?)
    }

    /// Read a single partial hash without re-reading the accumulator size.
    pub fn partial_at<B: SystemStateBackend>(
        &self,
        backend: &mut B,
        level: u64,
    ) -> Result<B256, MerkleAccumulatorError> {
        self.read_partial(backend, level)
    }

    pub fn root<B: SystemStateBackend>(
        &self,
        backend: &mut B,
    ) -> Result<B256, MerkleAccumulatorError> {
        let size = self.size.get(backend)?;
        if size == 0 {
            return Ok(B256::ZERO);
        }

        let mut hash_so_far: Option<B256> = None;
        let mut capacity_in_hash = 0u64;
        let mut capacity = 1u64;

        for level in 0..calc_num_partials(size) {
            let partial = self.read_partial(backend, level)?;
            if partial != B256::ZERO {
                if let Some(ref mut current) = hash_so_far {
                    while capacity_in_hash < capacity {
                        let mut combined = Vec::with_capacity(64);
                        combined.extend_from_slice(current.as_slice());
                        combined.extend_from_slice(&[0u8; 32]);
                        *current = keccak256(&combined);
                        capacity_in_hash *= 2;
                    }

                    let mut combined = Vec::with_capacity(64);
                    combined.extend_from_slice(partial.as_slice());
                    combined.extend_from_slice(current.as_slice());
                    *current = keccak256(&combined);
                    capacity_in_hash = 2 * capacity;
                } else {
                    hash_so_far = Some(partial);
                    capacity_in_hash = capacity;
                }
            }
            capacity *= 2;
        }

        Ok(hash_so_far.unwrap_or(B256::ZERO))
    }

    pub fn get_partials<B: SystemStateBackend>(
        &self,
        backend: &mut B,
    ) -> Result<Vec<B256>, MerkleAccumulatorError> {
        let size = self.size.get(backend)?;
        let num = calc_num_partials(size);
        let mut partials = Vec::with_capacity(num as usize);
        for i in 0..num {
            partials.push(self.read_partial(backend, i)?);
        }
        Ok(partials)
    }

    pub fn state_for_export<B: SystemStateBackend>(
        &self,
        backend: &mut B,
    ) -> Result<(u64, B256, Vec<B256>), MerkleAccumulatorError> {
        let root = self.root(backend)?;
        let size = self.size.get(backend)?;
        let partials = self.get_partials(backend)?;
        Ok((size, root, partials))
    }
}

/// In-memory (non-persistent) Merkle accumulator for export/import and testing.
pub struct InMemoryMerkleAccumulator {
    size: u64,
    partials: Vec<B256>,
}

impl InMemoryMerkleAccumulator {
    pub fn new() -> Self {
        Self {
            size: 0,
            partials: Vec::new(),
        }
    }

    pub fn from_partials(partials: Vec<B256>) -> Self {
        let mut size = 0u64;
        let mut level_size = 1u64;
        for p in &partials {
            if *p != B256::ZERO {
                size += level_size;
            }
            level_size *= 2;
        }
        Self { size, partials }
    }

    pub fn size(&self) -> u64 {
        self.size
    }

    fn get_partial(&self, level: u64) -> B256 {
        self.partials
            .get(level as usize)
            .copied()
            .unwrap_or(B256::ZERO)
    }

    fn set_partial(&mut self, level: u64, val: B256) {
        let idx = level as usize;
        if idx >= self.partials.len() {
            self.partials.resize(idx + 1, B256::ZERO);
        }
        self.partials[idx] = val;
    }

    pub fn append(&mut self, item_hash: B256) -> Vec<MerkleTreeNodeEvent> {
        let current_size = self.size;
        self.size += 1;
        let new_size = self.size;

        let mut events = Vec::new();
        let mut level = 0u64;
        let mut so_far = keccak256(item_hash.as_slice());

        loop {
            if level == calc_num_partials(current_size) {
                self.set_partial(level, so_far);
                return events;
            }

            let this_level = self.get_partial(level);
            if this_level == B256::ZERO {
                self.set_partial(level, so_far);
                return events;
            }

            let mut combined = Vec::with_capacity(64);
            combined.extend_from_slice(this_level.as_slice());
            combined.extend_from_slice(so_far.as_slice());
            so_far = keccak256(&combined);

            self.set_partial(level, B256::ZERO);

            level += 1;
            events.push(MerkleTreeNodeEvent {
                level,
                num_leaves: new_size - 1,
                hash: so_far,
            });
        }
    }

    pub fn root(&self) -> B256 {
        if self.size == 0 {
            return B256::ZERO;
        }

        let mut hash_so_far: Option<B256> = None;
        let mut capacity_in_hash = 0u64;
        let mut capacity = 1u64;

        for level in 0..calc_num_partials(self.size) {
            let partial = self.get_partial(level);
            if partial != B256::ZERO {
                if let Some(ref mut current) = hash_so_far {
                    while capacity_in_hash < capacity {
                        let mut combined = Vec::with_capacity(64);
                        combined.extend_from_slice(current.as_slice());
                        combined.extend_from_slice(&[0u8; 32]);
                        *current = keccak256(&combined);
                        capacity_in_hash *= 2;
                    }

                    let mut combined = Vec::with_capacity(64);
                    combined.extend_from_slice(partial.as_slice());
                    combined.extend_from_slice(current.as_slice());
                    *current = keccak256(&combined);
                    capacity_in_hash = 2 * capacity;
                } else {
                    hash_so_far = Some(partial);
                    capacity_in_hash = capacity;
                }
            }
            capacity *= 2;
        }

        hash_so_far.unwrap_or(B256::ZERO)
    }

    pub fn get_partials(&self) -> Vec<B256> {
        let num = calc_num_partials(self.size);
        let mut partials = Vec::with_capacity(num as usize);
        for i in 0..num {
            partials.push(self.get_partial(i));
        }
        partials
    }
}

impl Default for InMemoryMerkleAccumulator {
    fn default() -> Self {
        Self::new()
    }
}
