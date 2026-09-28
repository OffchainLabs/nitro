// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
//! The database itself: a pinned state root, and every read a walk from it.

use std::collections::HashMap;

use alloy_primitives::{Address, B256};
use mel0_chain_storage::{PreimageResolver, resolve_header};

use crate::error::BlockStateError;

/// A revm `Database` over the preimages of one block's state.
///
/// Opened on the last executed block's hash, it serves that block's state:
/// the execution of the next block reads from here and writes into revm's
/// cache above. Nothing is written back; the database is discarded with the
/// block.
#[derive(Debug)]
pub struct BlockStateDb<R> {
    resolver: R,
    state_root: B256,
    last_number: u64,
    /// Block hashes walking back from the last block: `ancestors[i]` is the
    /// hash of block `last_number - i`. Grown on demand by `block_hash`.
    ancestors: Vec<B256>,
    /// Storage roots already walked to, so a second slot of the same account
    /// skips the state-trie walk. Sound for the life of the database because
    /// the state root never changes.
    storage_roots: HashMap<Address, B256>,
}

impl<R: PreimageResolver> BlockStateDb<R> {
    /// Resolves the last block's header and pins its state root.
    pub fn open(resolver: R, last_block_hash: B256) -> Result<Self, BlockStateError> {
        let last = resolve_header(&resolver, last_block_hash)?;
        Ok(Self {
            resolver,
            state_root: last.state_root,
            last_number: last.number,
            ancestors: vec![last_block_hash],
            storage_roots: HashMap::new(),
        })
    }

    /// The state root every read is walked from.
    pub fn state_root(&self) -> B256 {
        self.state_root
    }

    /// The number of the block whose state this is.
    pub fn last_block_number(&self) -> u64 {
        self.last_number
    }

    pub fn resolver(&self) -> &R {
        &self.resolver
    }
}

#[cfg(test)]
mod tests {
    use alloy_primitives::B256;
    use mel0_chain_storage::{PreimageError, PreimageType, Preimages, StorageReadError};

    use super::*;
    use crate::test_support::*;

    #[test]
    fn open_pins_the_last_headers_state_root_and_number() {
        let (preimages, last) = recorded(9);
        let db = BlockStateDb::open(preimages, last).expect("last header is recorded");
        assert_eq!(db.state_root(), fixture().state_root());
        assert_eq!(db.last_block_number(), 9);
    }

    #[test]
    fn open_fails_when_the_last_header_is_not_recorded() {
        let missing = B256::repeat_byte(0x11);
        let err = BlockStateDb::open(Preimages::default(), missing).unwrap_err();
        assert_eq!(
            err,
            BlockStateError::Read(StorageReadError::HeaderUnresolved {
                block_hash: missing,
                source: PreimageError::NotFound {
                    preimage_type: PreimageType::Keccak256,
                    hash: missing,
                },
            })
        );
    }
}
