// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
use std::sync::Arc;

use alloy_primitives::{B256, map::B256Map};
use arb_primitives::ArbPrimitives;
use parking_lot::Mutex;
use reth_chain_state::BlockState;
use reth_execution_cache::ExecutionCache;
use revm::{bytecode::Bytecode, database::BundleState};

struct CachedExecution {
    parent_hash: B256,
    cache: ExecutionCache,
}

struct CachedContracts {
    parent_hash: B256,
    contracts: Arc<B256Map<Bytecode>>,
}

pub(crate) struct BlockCaches {
    cross_block_cache_size: usize,
    execution: Mutex<Option<CachedExecution>>,
    contracts: Mutex<Option<CachedContracts>>,
}

impl BlockCaches {
    pub(crate) fn new(cross_block_cache_size: usize) -> Self {
        Self {
            cross_block_cache_size,
            execution: Mutex::new(None),
            contracts: Mutex::new(None),
        }
    }

    pub(crate) fn execution_cache(&self, parent_hash: B256) -> ExecutionCache {
        let mut guard = self.execution.lock();
        if let Some(cached) = guard.as_ref()
            && cached.parent_hash == parent_hash
        {
            return cached.cache.clone();
        }
        let cache = ExecutionCache::new(self.cross_block_cache_size);
        *guard = Some(CachedExecution {
            parent_hash,
            cache: cache.clone(),
        });
        cache
    }

    pub(crate) fn unflushed_contracts(
        &self,
        parent_hash: B256,
        head_state: Option<&BlockState<ArbPrimitives>>,
    ) -> Arc<B256Map<Bytecode>> {
        let mut cache = self.contracts.lock();
        if let Some(cached) = cache.as_ref()
            && cached.parent_hash == parent_hash
        {
            return cached.contracts.clone();
        }
        let mut contracts: B256Map<Bytecode> = Default::default();
        if let Some(head_state) = head_state {
            for block_state in head_state.chain() {
                let execution_output = &block_state.block().execution_output;
                for (hash, code) in &execution_output.state.contracts {
                    contracts.entry(*hash).or_insert_with(|| code.clone());
                }
            }
        }
        let contracts = Arc::new(contracts);
        *cache = Some(CachedContracts {
            parent_hash,
            contracts: contracts.clone(),
        });
        contracts
    }

    pub(crate) fn advance(&self, new_block_hash: B256, bundle: &BundleState) {
        {
            let mut guard = self.execution.lock();
            if let Some(cached) = guard.as_mut() {
                if cached.cache.insert_state(bundle).is_err() {
                    *guard = None;
                } else {
                    cached.parent_hash = new_block_hash;
                }
            }
        }
        let mut cache = self.contracts.lock();
        let mut contracts = cache
            .take()
            .map(|cached| Arc::unwrap_or_clone(cached.contracts))
            .unwrap_or_default();
        for (hash, code) in &bundle.contracts {
            contracts.entry(*hash).or_insert_with(|| code.clone());
        }
        *cache = Some(CachedContracts {
            parent_hash: new_block_hash,
            contracts: Arc::new(contracts),
        });
    }

    pub(crate) fn invalidate_unflushed_contracts(&self) {
        *self.contracts.lock() = None;
    }

    pub(crate) fn invalidate(&self) {
        *self.execution.lock() = None;
        self.invalidate_unflushed_contracts();
    }
}
