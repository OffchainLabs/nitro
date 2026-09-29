// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
//! Not asking the host twice for the same preimage.
//!
//! Every walk starts at a trie's root, so the nodes near the top are on the
//! path of every account and every slot, and each fetch costs the host one
//! call per 32 bytes. Preimages are content-addressed, so what a hash serves
//! can never change and remembering it needs no invalidation: the cache lives
//! as long as its resolver, one block, and is dropped with it.
//!
//! Sits at the resolver boundary so every walk shares it and the walk itself
//! stays a pure function of its resolver.

use std::{cell::RefCell, collections::HashMap};

use alloy_primitives::B256;
use mel0_chain_storage::{PreimageError, PreimageResolver, PreimageType};

/// A [`PreimageResolver`] that remembers every preimage it has served.
#[derive(Debug)]
pub struct CachingResolver<R> {
    inner: R,
    seen: RefCell<HashMap<(PreimageType, B256), Vec<u8>>>,
}

impl<R> CachingResolver<R> {
    pub fn new(inner: R) -> Self {
        Self {
            inner,
            seen: RefCell::new(HashMap::new()),
        }
    }

    /// The resolver a miss is forwarded to.
    pub fn inner(&self) -> &R {
        &self.inner
    }

    pub fn into_inner(self) -> R {
        self.inner
    }
}

impl<R: PreimageResolver> PreimageResolver for CachingResolver<R> {
    /// Misses are not remembered: on the host one traps, and natively a
    /// resolver may be filled between calls.
    fn resolve_typed_preimage(
        &self,
        preimage_type: PreimageType,
        hash: B256,
    ) -> Result<Vec<u8>, PreimageError> {
        if let Some(bytes) = self.seen.borrow().get(&(preimage_type, hash)) {
            return Ok(bytes.clone());
        }
        let bytes = self.inner.resolve_typed_preimage(preimage_type, hash)?;
        self.seen
            .borrow_mut()
            .insert((preimage_type, hash), bytes.clone());
        Ok(bytes)
    }
}

#[cfg(test)]
mod tests {
    use std::collections::HashSet;

    use alloy_primitives::{B256, keccak256};
    use mel0_chain_storage::{
        PreimageError, PreimageResolver, PreimageType, Preimages, record_preimage,
        test_utils::{keccak_bucket, walk_recorded},
    };
    use revm::Database;

    use super::*;
    use crate::{BlockStateDb, test_support::*};

    const HASH: B256 = B256::repeat_byte(0x11);

    fn one_preimage() -> Preimages {
        let mut preimages = Preimages::new();
        record_preimage(&mut preimages, PreimageType::Keccak256, HASH, vec![1, 2, 3]);
        record_preimage(&mut preimages, PreimageType::Sha2_256, HASH, vec![4, 5, 6]);
        preimages
    }

    #[test]
    fn a_repeated_resolution_is_served_without_asking_again() {
        let preimages = one_preimage();
        let cache = CachingResolver::new(CountingResolver::new(&preimages));

        let first = cache
            .resolve_typed_preimage(PreimageType::Keccak256, HASH)
            .unwrap();
        let asked = cache.inner().calls.get();
        let second = cache
            .resolve_typed_preimage(PreimageType::Keccak256, HASH)
            .unwrap();

        assert_eq!(first, vec![1, 2, 3]);
        assert_eq!(second, first);
        assert_eq!(cache.inner().calls.get(), asked, "served from the cache");
    }

    #[test]
    fn the_cache_is_keyed_by_hashing_scheme_as_well_as_hash() {
        let preimages = one_preimage();
        let cache = CachingResolver::new(CountingResolver::new(&preimages));

        assert_eq!(
            cache
                .resolve_typed_preimage(PreimageType::Keccak256, HASH)
                .unwrap(),
            vec![1, 2, 3]
        );
        assert_eq!(
            cache
                .resolve_typed_preimage(PreimageType::Sha2_256, HASH)
                .unwrap(),
            vec![4, 5, 6]
        );
        assert_eq!(cache.inner().calls.get(), 2);
    }

    #[test]
    fn a_miss_is_reported_and_not_remembered() {
        let preimages = Preimages::new();
        let cache = CachingResolver::new(CountingResolver::new(&preimages));

        for _ in 0..2 {
            assert_eq!(
                cache
                    .resolve_typed_preimage(PreimageType::Keccak256, HASH)
                    .unwrap_err(),
                PreimageError::NotFound {
                    preimage_type: PreimageType::Keccak256,
                    hash: HASH,
                }
            );
        }
        assert_eq!(
            cache.inner().calls.get(),
            2,
            "each miss reaches the inner resolver"
        );
    }

    /// Two accounts share the top of the state trie. Through the cache, the
    /// host is asked for each distinct node exactly once.
    #[test]
    fn walks_through_the_cache_fetch_each_distinct_node_once() {
        let (preimages, last) = recorded(9);
        let nodes = keccak_bucket(&preimages);
        let state_root = fixture().state_root();
        let distinct: HashSet<B256> = [ALICE, BOB]
            .iter()
            .flat_map(|address| {
                walk_recorded(&nodes, state_root, keccak256(address)).expect("recorded")
            })
            .map(|node| keccak256(&node))
            .collect();

        let cache = CachingResolver::new(CountingResolver::new(&preimages));
        let mut db = BlockStateDb::open(cache, last).unwrap();
        let opened = db.resolver().inner().calls.get();
        db.basic(ALICE).unwrap();
        db.basic(BOB).unwrap();

        assert_eq!(
            db.resolver().inner().calls.get() - opened,
            distinct.len(),
            "one host fetch per distinct node on the two paths"
        );
    }
}
