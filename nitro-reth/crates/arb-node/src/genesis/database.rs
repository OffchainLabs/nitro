use std::sync::Arc;

use alloy_genesis::ChainConfig;
use alloy_primitives::{Address, B256, U256, keccak256};
use arb_primitives::ArbPrimitives;
use arb_storage::{
    DatabaseError, StorageBackedBytes, StorageError, SystemStateBackend,
    layout::CHAIN_CONFIG_SUBSPACE,
};
use eyre::{WrapErr, eyre};
use reth_db::{Database, mdbx::DatabaseArguments, open_db_read_only, tables, transaction::DbTx};
use reth_node_core::dirs::{ChainPath, DataDirPath};
use reth_provider::{
    HeaderProvider,
    providers::{ProviderFactoryBuilder, ReadOnlyConfig, StaticFileProvider},
};
use reth_stages_api::StageId;
use reth_storage_api::{BlockNumReader, StateProvider};
use reth_tasks::Runtime;

use crate::{
    ArbNode,
    chainspec::{ArbChainSpec, ensure_chain_config_compatible},
};

struct StateProviderBackend<'a>(&'a dyn StateProvider);

impl SystemStateBackend for StateProviderBackend<'_> {
    type Error = StorageError;

    fn sload_system(&mut self, account: Address, slot: U256) -> Result<U256, Self::Error> {
        self.0
            .storage(account, B256::from(slot))
            .map(|value| value.unwrap_or_default())
            .map_err(|err| StorageError::Database(DatabaseError::custom(err)))
    }
}

pub(super) fn resolve_chain_spec(
    chain_spec: &ArbChainSpec,
    data_dir: &ChainPath<DataDirPath>,
    database_args: DatabaseArguments,
    runtime: Runtime,
) -> eyre::Result<Option<Arc<ArbChainSpec>>> {
    let db_path = data_dir.db();
    if !db_path
        .join("mdbx.dat")
        .try_exists()
        .wrap_err("check whether the MDBX database exists")?
    {
        return Ok(None);
    }

    let database = open_db_read_only(&db_path, database_args.clone())?;
    let transaction = database.tx()?;
    let initialized = transaction
        .get::<tables::StageCheckpoints>(StageId::Headers.to_string())?
        .is_some();
    drop(transaction);
    drop(database);
    if !initialized {
        return Ok(None);
    }

    let header = StaticFileProvider::<ArbPrimitives>::read_only(data_dir.static_files())?
        .sealed_header(0)?
        .ok_or_else(|| eyre!("initialized database has no genesis header"))?;
    let provisional =
        ArbChainSpec::from_stored_genesis(chain_spec.chain_config().clone(), header.clone())?;
    let provider = ProviderFactoryBuilder::<ArbNode>::default().open_read_only(
        provisional,
        ReadOnlyConfig::from_dirs(data_dir.db(), data_dir.static_files(), data_dir.rocksdb())
            .with_db_args(database_args)
            .no_watch(),
        runtime,
    )?;
    let state = provider.latest()?;
    let serialized = StorageBackedBytes::new(keccak256(CHAIN_CONFIG_SUBSPACE))
        .get(&mut StateProviderBackend(state.as_ref()))?;
    if serialized.is_empty() {
        return Err(eyre!("initialized database has no ArbOS chain config"));
    }
    let chain_config: ChainConfig = serde_json::from_slice(&serialized)
        .map_err(|err| eyre!("invalid ArbOS chain config in database: {err}"))?;
    let head_number = provider.best_block_number()?;
    let head = provider
        .header_by_number(head_number)?
        .ok_or_else(|| eyre!("initialized database has no canonical head header"))?;
    ensure_chain_config_compatible(
        &chain_config,
        chain_spec.chain_config(),
        head_number,
        head.timestamp,
    )
    .wrap_err("--chain config is incompatible with the chain config stored in the database")?;

    ArbChainSpec::from_stored_genesis(chain_config, header).map(Some)
}

#[cfg(test)]
mod tests {
    use std::str::FromStr;

    use reth_chainspec::Chain;
    use reth_node_core::{args::DatadirArgs, dirs::PlatformPath};
    use reth_tasks::{RuntimeBuilder, RuntimeConfig};
    use serde_json::json;

    use super::*;

    fn chain_config(max_uncompressed_batch_size: u64) -> ChainConfig {
        serde_json::from_value(json!({
            "chainId": 421614,
            "arbitrum": {
                "EnableArbOS": true,
                "InitialArbOSVersion": 32,
                "InitialChainOwner": Address::ZERO,
                "MaxUncompressedBatchSize": max_uncompressed_batch_size
            }
        }))
        .expect("chain config")
    }

    #[test]
    fn missing_database_is_uninitialized() {
        let temp = tempfile::tempdir().expect("temporary directory");
        let path = PlatformPath::<DataDirPath>::from_str(
            temp.path().to_str().expect("UTF-8 temporary path"),
        )
        .expect("data directory");
        let data_dir = ChainPath::new(path, Chain::from(421614), DatadirArgs::default());
        let chain_spec = ArbChainSpec::pending(chain_config(0)).expect("pending chain spec");
        let runtime = RuntimeBuilder::new(RuntimeConfig::default())
            .build()
            .expect("runtime");

        let resolved = resolve_chain_spec(
            &chain_spec,
            &data_dir,
            DatabaseArguments::default(),
            runtime,
        )
        .expect("missing database");

        assert!(resolved.is_none());
    }

    #[test]
    fn database_requires_a_compatible_chain_config() {
        let stored = chain_config(24_576);
        ensure_chain_config_compatible(&stored, &stored, 0, 0).expect("matching config");

        let error = ensure_chain_config_compatible(&stored, &chain_config(1), 0, 0)
            .expect_err("same chain id with different settings must be rejected");
        assert!(error.to_string().contains("MaxUncompressedBatchSize"));
    }
}
