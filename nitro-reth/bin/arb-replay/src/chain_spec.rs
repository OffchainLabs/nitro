// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

//! The chain spec replay executes under, read out of ArbOS state.

use std::sync::Arc;

use alloy_genesis::{ChainConfig, Genesis};
use alloy_primitives::{Address, B256, U256, keccak256};
use arb_chain_state::{BlockStateDb, PreimageResolver};
use arb_chainspec::ArbitrumChainConfig;
use arb_inbox::DEFAULT_MAX_UNCOMPRESSED_BATCH_SIZE;
use arb_storage::{
    DatabaseError, StorageBackedBigUint, StorageBackedBytes, StorageError, SystemStateBackend,
    layout::{CHAIN_CONFIG_SUBSPACE, CHAIN_ID_OFFSET, GENESIS_BLOCK_NUM_OFFSET},
};
use reth_chainspec::ChainSpec;

use crate::chain_info::default_chain_config;

#[derive(Debug)]
pub struct ReplayChainSpec {
    pub spec: Arc<ChainSpec>,
    pub arbitrum: ArbitrumChainConfig,
}

impl ReplayChainSpec {
    pub fn read<R: PreimageResolver>(db: &BlockStateDb<R>) -> Self {
        let mut backend = ParentStateBackend(db);
        let chain_id = StorageBackedBigUint::new(B256::ZERO, CHAIN_ID_OFFSET)
            .get(&mut backend)
            .expect("read the chain id");
        let genesis_block_num = StorageBackedBigUint::new(B256::ZERO, GENESIS_BLOCK_NUM_OFFSET)
            .get(&mut backend)
            .expect("read the genesis block number");
        let genesis_block_num =
            u64::try_from(genesis_block_num).expect("expected uint64 compatible value in storage");
        let stored = StorageBackedBytes::new(keccak256(CHAIN_CONFIG_SUBSPACE))
            .get(&mut backend)
            .expect("read the chain config");

        let config: ChainConfig = if stored.is_empty() {
            u64::try_from(chain_id)
                .ok()
                .and_then(|chain_id| default_chain_config(chain_id, genesis_block_num))
                .unwrap_or_else(|| panic!("unsupported chain ID {chain_id}"))
        } else {
            serde_json::from_slice(&stored)
                .unwrap_or_else(|err| panic!("error parsing chain config: {err}"))
        };
        let arbitrum = ArbitrumChainConfig::from_chain_config(&config)
            .unwrap_or_else(|err| panic!("error parsing chain config: {err}"));

        // A built-in config passes both by construction.
        assert_eq!(U256::from(config.chain_id), chain_id, "chain id mismatch");
        assert_eq!(
            arbitrum.genesis_block_num, genesis_block_num,
            "genesis block number mismatch"
        );

        let spec = Arc::new(ChainSpec::from_genesis(Genesis {
            config,
            ..Default::default()
        }));
        Self { spec, arbitrum }
    }

    pub fn max_uncompressed_batch_size(&self) -> usize {
        match self.arbitrum.max_uncompressed_batch_size {
            0 => DEFAULT_MAX_UNCOMPRESSED_BATCH_SIZE,
            size => usize::try_from(size).unwrap_or(usize::MAX),
        }
    }
}

/// ArbOS's typed storage, read straight off the preimage-backed parent state.
struct ParentStateBackend<'a, R>(&'a BlockStateDb<R>);

impl<R: PreimageResolver> SystemStateBackend for ParentStateBackend<'_, R> {
    type Error = StorageError;

    fn sload_system(&mut self, account: Address, slot: U256) -> Result<U256, Self::Error> {
        self.0
            .storage_at(account, B256::from(slot))
            .map_err(|err| StorageError::Database(DatabaseError::custom(err)))
    }
}

#[cfg(test)]
mod tests {
    use arb_chain_state::OracleResolver;
    use arb_chainspec::ArbitrumChainSpec;
    use arb_test_utils::{ChainFixture, ChainFixtureBuilder, chain::CHAIN_ID};
    use arb_wavmio::WavmioOracle;
    use serde_json::json;

    use super::*;

    fn read(chain: &ChainFixture) -> ReplayChainSpec {
        let oracle = chain.oracle();
        let db = BlockStateDb::open(
            OracleResolver::new(oracle.clone()),
            oracle.last_block_hash(),
        )
        .expect("open the parent");
        ReplayChainSpec::read(&db)
    }

    fn stored_config(chain_id: u64, genesis_block_num: u64) -> Vec<u8> {
        serde_json::to_vec(&json!({
            "chainId": chain_id,
            "arbitrum": {
                "EnableArbOS": true,
                "InitialArbOSVersion": 30,
                "InitialChainOwner": Address::ZERO,
                "GenesisBlockNum": genesis_block_num,
                "AllowDebugPrecompiles": false,
                "MaxCodeSize": 98_304,
            },
        }))
        .expect("serialize the chain config")
    }

    #[test]
    fn reads_stored_config() {
        let spec = read(
            &ChainFixtureBuilder::transfer()
                .chain_config(stored_config(CHAIN_ID, 0))
                .build(),
        );
        assert!(!spec.arbitrum.allow_debug_precompiles);
        assert_eq!(spec.spec.code_size_limit(), 98_304);
    }

    #[test]
    fn falls_back_to_built_in_config() {
        let spec = read(&ChainFixtureBuilder::transfer().build());
        assert_eq!(spec.spec.chain.id(), CHAIN_ID);
        assert!(spec.arbitrum.allow_debug_precompiles);
    }

    #[test]
    #[should_panic(expected = "chain id mismatch")]
    fn chain_id_mismatch_panics() {
        read(
            &ChainFixtureBuilder::transfer()
                .chain_config(stored_config(CHAIN_ID + 1, 0))
                .build(),
        );
    }

    #[test]
    #[should_panic(expected = "genesis block number mismatch")]
    fn genesis_block_num_mismatch_panics() {
        read(
            &ChainFixtureBuilder::transfer()
                .chain_config(stored_config(CHAIN_ID, 1))
                .build(),
        );
    }
}
