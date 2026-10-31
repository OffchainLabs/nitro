use std::sync::Arc;

use alloy_consensus::Header;
use alloy_genesis::ChainConfig;
use alloy_primitives::{Address, B256, U256, keccak256};
use arb_primitives::ArbPrimitives;
use arb_storage::{
    DatabaseError, StorageBackedBigUint, StorageBackedBytes, StorageError, SystemStateBackend,
    layout::{CHAIN_CONFIG_SUBSPACE, CHAIN_ID_OFFSET},
};
use eyre::{WrapErr, ensure, eyre};
use reth_db::{
    Database,
    mdbx::DatabaseArguments,
    open_db, open_db_read_only, tables,
    transaction::{DbTx, DbTxMut},
};
use reth_node_core::dirs::{ChainPath, DataDirPath};
use reth_node_types::NodeTypesWithDBAdapter;
use reth_primitives_traits::SealedHeader;
use reth_provider::{
    HeaderProvider, MetadataProvider, StateProviderFactory,
    providers::{BlockchainProvider, ProviderFactory, RocksDBBuilder, StaticFileProviderBuilder},
};
use reth_prune::PruneSegment;
use reth_stages_api::StageId;
use reth_storage_api::{BlockNumReader, PruneCheckpointReader, StateProvider};
use reth_tasks::Runtime;

use crate::{
    ArbNode,
    chainspec::{ArbChainSpec, ensure_chain_config_compatible},
};

const CLASSIC_CHAIN_CONFIG_KEY: &str = "arbitrum_chain_config";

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

pub fn store_classic_chain_config<T: DbTxMut>(
    transaction: &T,
    chain_config: &ChainConfig,
) -> eyre::Result<()> {
    transaction.put::<tables::Metadata>(
        CLASSIC_CHAIN_CONFIG_KEY.to_string(),
        serde_json::to_vec(chain_config)?,
    )?;
    Ok(())
}

pub fn chain_spec_for_classic_import(
    chain_spec: &ArbChainSpec,
    data_dir: &ChainPath<DataDirPath>,
    database_args: DatabaseArguments,
) -> eyre::Result<Option<Arc<ArbChainSpec>>> {
    if !chain_spec.is_pending() {
        return Err(eyre!("classic import requires unresolved chain-info"));
    }
    if !database_is_initialized(data_dir, database_args)? {
        return Ok(None);
    }
    let header = stored_genesis_header(chain_spec, data_dir)?;
    ArbChainSpec::from_stored_genesis(chain_spec.chain_config().clone(), header).map(Some)
}

fn database_is_initialized(
    data_dir: &ChainPath<DataDirPath>,
    database_args: DatabaseArguments,
) -> eyre::Result<bool> {
    let db_path = data_dir.db();
    if !db_path
        .join("mdbx.dat")
        .try_exists()
        .wrap_err("check whether the MDBX database exists")?
    {
        return Ok(false);
    }
    let database = open_db_read_only(&db_path, database_args)?;
    let transaction = database.tx()?;
    Ok(transaction
        .get::<tables::StageCheckpoints>(StageId::Headers.to_string())?
        .is_some())
}

fn stored_genesis_header(
    chain_spec: &ArbChainSpec,
    data_dir: &ChainPath<DataDirPath>,
) -> eyre::Result<SealedHeader<Header>> {
    let number = chain_spec.classic_tip_or_nitro_genesis_block_number();
    StaticFileProviderBuilder::read_only(data_dir.static_files())
        .with_genesis_block_number(number)
        .build::<ArbPrimitives>()?
        .sealed_header(number)?
        .ok_or_else(|| eyre!("initialized database has no genesis header at block {number}"))
}

pub(super) fn best_block_number(provider: &dyn BlockNumReader) -> eyre::Result<u64> {
    Ok(provider.best_block_number()?)
}

pub(super) fn resolve_chain_spec_from_database(
    chain_spec: &ArbChainSpec,
    data_dir: &ChainPath<DataDirPath>,
    database_args: DatabaseArguments,
    runtime: Runtime,
    compatibility_block: impl FnOnce(&dyn BlockNumReader) -> eyre::Result<u64>,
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
    if database
        .tx()?
        .get::<tables::StageCheckpoints>(StageId::Headers.to_string())?
        .is_none()
    {
        return Ok(None);
    }

    let static_files_path = data_dir.static_files();
    ensure!(
        static_files_path.try_exists()?,
        "initialized database has no genesis header"
    );
    let genesis_block_number = chain_spec.classic_tip_or_nitro_genesis_block_number();
    let static_files = StaticFileProviderBuilder::read_only(static_files_path)
        .with_genesis_block_number(genesis_block_number)
        .build::<ArbPrimitives>()?;
    let header = static_files
        .sealed_header(genesis_block_number)?
        .ok_or_else(|| {
            eyre!("initialized database has no genesis header at block {genesis_block_number}")
        })?;
    let provisional = ArbChainSpec::from_stored_genesis(chain_spec.chain_config().clone(), header)?;
    let is_classic = chain_spec.nitro_genesis_block_number() > 0;
    {
        let provider = ProviderFactory::<NodeTypesWithDBAdapter<ArbNode, _>>::new(
            database,
            Arc::clone(&provisional),
            static_files,
            RocksDBBuilder::new(data_dir.rocksdb())
                .with_default_tables()
                .with_read_only(true)
                .build()?,
            runtime,
        )?
        .with_read_only_sync(false);
        let block_number = compatibility_block(&provider)?.min(provider.best_block_number()?);
        let stored_chain_config: Option<ChainConfig> = if is_classic {
            let serialized = provider
                .get_metadata(CLASSIC_CHAIN_CONFIG_KEY)?
                .ok_or_else(|| eyre!("initialized Classic database has no stored chain config"))?;
            Some(
                serde_json::from_slice(&serialized)
                    .map_err(|err| eyre!("invalid chain config stored in database: {err}"))?,
            )
        } else {
            let pruned_before = provider
                .provider()?
                .get_prune_checkpoint(PruneSegment::StorageHistory)?
                .and_then(|checkpoint| checkpoint.block_number);
            if let Some(pruned_before) = pruned_before {
                ensure!(
                    block_number >= pruned_before,
                    "cannot read the ArbOS chain config at block {block_number}: state history before block {pruned_before} is pruned"
                );
            }
            let state =
                BlockchainProvider::new(provider.clone())?.history_by_block_number(block_number)?;
            let mut backend = StateProviderBackend(state.as_ref());
            let chain_id =
                StorageBackedBigUint::new(B256::ZERO, CHAIN_ID_OFFSET).get(&mut backend)?;
            ensure!(
                chain_id == U256::from(chain_spec.chain_config().chain_id),
                "attempted to launch node with chain ID {} on ArbOS state with chain ID {chain_id}",
                chain_spec.chain_config().chain_id
            );
            let serialized =
                StorageBackedBytes::new(keccak256(CHAIN_CONFIG_SUBSPACE)).get(&mut backend)?;
            if serialized.is_empty() {
                None
            } else {
                Some(
                    serde_json::from_slice(&serialized)
                        .map_err(|err| eyre!("invalid ArbOS chain config in database: {err}"))?,
                )
            }
        };
        if let Some(stored_chain_config) = stored_chain_config {
            let header = provider.header_by_number(block_number)?.ok_or_else(|| {
                eyre!("initialized database has no header at block {block_number}")
            })?;
            ensure_chain_config_compatible(
                &stored_chain_config,
                chain_spec.chain_config(),
                block_number,
                header.timestamp,
            )
            .wrap_err(
                "--chain config is incompatible with the chain config stored in the database",
            )?;
        }
    }

    Ok(Some(provisional))
}

pub(super) fn store_supplied_classic_chain_config(
    chain_spec: &ArbChainSpec,
    data_dir: &ChainPath<DataDirPath>,
    database_args: DatabaseArguments,
) -> eyre::Result<()> {
    if chain_spec.nitro_genesis_block_number() == 0
        || !database_is_initialized(data_dir, database_args.clone())?
    {
        return Ok(());
    }
    let database = open_db(data_dir.db(), database_args)?;
    let transaction = database.tx_mut()?;
    store_classic_chain_config(&transaction, chain_spec.chain_config())?;
    transaction.commit()?;
    Ok(())
}

#[cfg(test)]
mod tests {
    use std::{collections::BTreeMap, str::FromStr};

    use alloy_genesis::{Genesis, GenesisAccount};
    use arb_storage::{ARBOS_STATE_ADDRESS, layout::subspace_slot};
    use reth_chainspec::Chain;
    use reth_db::{init_db, transaction::DbTxMut};
    use reth_db_common::init::init_genesis;
    use reth_execution_types::ExecutionOutcome;
    use reth_node_core::{args::DatadirArgs, dirs::PlatformPath};
    use reth_primitives_traits::{NodePrimitives, SealedBlock};
    use reth_provider::{BlockWriter, StageCheckpointWriter, providers::StaticFileProvider};
    use reth_prune::{PruneCheckpoint, PruneMode};
    use reth_revm::database::StateProviderDatabase;
    use reth_stages_api::StageCheckpoint;
    use reth_trie_common::{HashedPostState, KeccakKeyHasher};
    use revm::database::State;
    use revm_database::states::bundle_state::BundleRetention;
    use serde_json::json;

    use super::*;
    use crate::{
        args::RollupArgs,
        genesis::{
            ArbOSInit, GenesisSource, resolve_chain_spec as resolve_chain_spec_from_sources,
        },
    };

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
        let chain_spec =
            ArbChainSpec::pending(chain_config(0), Default::default()).expect("pending chain spec");
        let runtime = Runtime::test();

        let resolved = resolve_chain_spec_from_database(
            &chain_spec,
            &data_dir,
            DatabaseArguments::default(),
            runtime,
            best_block_number,
        )
        .expect("missing database");

        assert!(resolved.is_none());
    }

    #[test]
    fn missing_database_has_no_classic_import_genesis() {
        let temp = tempfile::tempdir().expect("temporary directory");
        let path = PlatformPath::<DataDirPath>::from_str(
            temp.path().to_str().expect("UTF-8 temporary path"),
        )
        .expect("data directory");
        let data_dir = ChainPath::new(path, Chain::from(42161), DatadirArgs::default());
        let chain_spec =
            ArbChainSpec::pending(chain_config(0), Default::default()).expect("pending chain spec");

        let stored =
            chain_spec_for_classic_import(&chain_spec, &data_dir, DatabaseArguments::default())
                .expect("missing database");

        assert!(stored.is_none());
    }

    #[test]
    fn database_requires_a_compatible_chain_config() {
        let stored = chain_config(24_576);
        ensure_chain_config_compatible(&stored, &stored, 0, 0).expect("matching config");

        let error = ensure_chain_config_compatible(&stored, &chain_config(1), 0, 0)
            .expect_err("same chain id with different settings must be rejected");
        assert!(error.to_string().contains("MaxUncompressedBatchSize"));
    }

    #[test]
    fn missing_genesis_header_requires_uninitialized_database() {
        let runtime = Runtime::test();
        let chain_spec =
            ArbChainSpec::pending(chain_config(0), Default::default()).expect("pending chain spec");
        for has_static_files_directory in [false, true] {
            for is_genesis_initialized in [false, true] {
                let temp = tempfile::tempdir().expect("temporary directory");
                let path = PlatformPath::<DataDirPath>::from_str(
                    temp.path().to_str().expect("UTF-8 temporary path"),
                )
                .expect("data directory");
                let data_dir = ChainPath::new(path, Chain::from(421614), DatadirArgs::default());
                if has_static_files_directory {
                    std::fs::create_dir_all(data_dir.static_files())
                        .expect("static files directory");
                }
                let database_args = DatabaseArguments::default();
                let database = init_db(data_dir.db(), database_args.clone()).expect("database");
                if is_genesis_initialized {
                    let transaction = database.tx_mut().expect("write transaction");
                    transaction
                        .put::<tables::StageCheckpoints>(
                            StageId::Headers.to_string(),
                            Default::default(),
                        )
                        .expect("header stage checkpoint");
                    transaction.commit().expect("commit checkpoint");
                }
                drop(database);

                let result = resolve_chain_spec_from_database(
                    &chain_spec,
                    &data_dir,
                    database_args,
                    runtime.clone(),
                    best_block_number,
                );
                if is_genesis_initialized {
                    assert!(
                        result
                            .expect_err("missing genesis header must be rejected")
                            .to_string()
                            .contains("initialized database has no genesis header")
                    );
                } else {
                    assert!(result.expect("uninitialized database").is_none());
                }
            }
        }
    }

    #[tokio::test]
    async fn validates_chain_specs_against_initialized_database() {
        let temp = tempfile::tempdir().expect("temporary directory");
        let path = PlatformPath::<DataDirPath>::from_str(
            temp.path().to_str().expect("UTF-8 temporary path"),
        )
        .expect("data directory");
        let data_dir = ChainPath::new(path, Chain::from(421614), DatadirArgs::default());
        std::fs::create_dir_all(data_dir.db()).expect("database directory");
        std::fs::create_dir_all(data_dir.static_files()).expect("static files directory");

        let stored_config = chain_config(24_576);
        let stored_spec = Arc::new(
            ArbChainSpec::from_nitro_genesis(
                Genesis {
                    config: stored_config.clone(),
                    ..Default::default()
                },
                serde_json::to_vec(&stored_config).expect("serialize chain config"),
                U256::from(50_000_000_000u64),
                ArbOSInit::default(),
            )
            .expect("stored chain spec"),
        );
        let runtime = Runtime::test();
        let database_args = DatabaseArguments::default();
        let provider_factory = ProviderFactory::<
            NodeTypesWithDBAdapter<ArbNode, reth_db::DatabaseEnv>,
        >::new(
            init_db(data_dir.db(), database_args.clone()).expect("database"),
            stored_spec.clone(),
            StaticFileProvider::read_write(data_dir.static_files()).expect("static file provider"),
            RocksDBBuilder::new(data_dir.rocksdb())
                .with_default_tables()
                .build()
                .expect("RocksDB provider"),
            runtime.clone(),
        )
        .expect("provider factory");
        init_genesis(&provider_factory).expect("initialize genesis");
        drop(provider_factory);

        let mut supplied_config = stored_config.clone();
        supplied_config.prague_time = Some(1);
        let supplied_spec = Arc::new(
            ArbChainSpec::pending(supplied_config, Default::default()).expect("pending chain spec"),
        );
        let resolution = resolve_chain_spec_from_sources(
            &supplied_spec,
            &RollupArgs::default(),
            &data_dir,
            database_args.clone(),
            runtime.clone(),
        )
        .await
        .expect("resolve initialized database");
        assert_eq!(resolution.source, GenesisSource::Database);
        let resolved = resolution.chain_spec;

        assert_eq!(resolved.genesis_header(), stored_spec.genesis_header());
        assert_eq!(resolved.chain_config().prague_time, Some(1));

        for supplied_spec in [&stored_spec, &resolved] {
            let resolution = resolve_chain_spec_from_sources(
                supplied_spec,
                &RollupArgs::default(),
                &data_dir,
                database_args.clone(),
                runtime.clone(),
            )
            .await
            .expect("validate resolved chain spec");
            assert!(Arc::ptr_eq(&resolution.chain_spec, supplied_spec));
            assert_eq!(resolution.source, GenesisSource::ChainSpec);
        }

        let mut incompatible_fork = stored_config;
        incompatible_fork.prague_time = Some(0);
        for (config, expected_error) in [
            (chain_config(1), "MaxUncompressedBatchSize"),
            (incompatible_fork, "Prague"),
        ] {
            for is_pending in [false, true] {
                let supplied_spec = if is_pending {
                    Arc::new(
                        ArbChainSpec::pending(config.clone(), Default::default())
                            .expect("pending chain spec"),
                    )
                } else {
                    ArbChainSpec::from_stored_genesis(
                        config.clone(),
                        SealedHeader::seal_slow(stored_spec.genesis_header().clone()),
                    )
                    .expect("resolved chain spec")
                };
                let error = resolve_chain_spec_from_sources(
                    &supplied_spec,
                    &RollupArgs::default(),
                    &data_dir,
                    database_args.clone(),
                    runtime.clone(),
                )
                .await
                .expect_err("incompatible chain config must be rejected");
                assert!(format!("{error:#}").contains(expected_error));
            }
        }

        let database = init_db(data_dir.db(), database_args.clone()).expect("database");
        let transaction = database.tx_mut().expect("write transaction");
        assert!(
            transaction
                .delete::<tables::StageCheckpoints>(StageId::Headers.to_string(), None)
                .expect("delete header stage checkpoint")
        );
        transaction.commit().expect("commit checkpoint deletion");
        drop(database);

        assert!(
            resolve_chain_spec_from_database(
                &supplied_spec,
                &data_dir,
                database_args,
                runtime,
                best_block_number,
            )
            .expect("static files without initialization checkpoint")
            .is_none()
        );
    }

    #[tokio::test]
    async fn reads_the_nitro_chain_config_at_the_check_block() {
        let temp = tempfile::tempdir().expect("temporary directory");
        let path = PlatformPath::<DataDirPath>::from_str(
            temp.path().to_str().expect("UTF-8 temporary path"),
        )
        .expect("data directory");
        let data_dir = ChainPath::new(path, Chain::from(421614), DatadirArgs::default());
        std::fs::create_dir_all(data_dir.db()).expect("database directory");
        std::fs::create_dir_all(data_dir.static_files()).expect("static files directory");

        let genesis_config = chain_config(24_576);
        let changed_config = chain_config(1);
        let stored_spec = Arc::new(
            ArbChainSpec::from_nitro_genesis(
                Genesis {
                    config: genesis_config.clone(),
                    ..Default::default()
                },
                serde_json::to_vec(&genesis_config).expect("serialize chain config"),
                U256::from(50_000_000_000u64),
                ArbOSInit::default(),
            )
            .expect("stored chain spec"),
        );
        let runtime = Runtime::test();
        let database_args = DatabaseArguments::default();
        let provider_factory = ProviderFactory::<
            NodeTypesWithDBAdapter<ArbNode, reth_db::DatabaseEnv>,
        >::new(
            init_db(data_dir.db(), database_args.clone()).expect("database"),
            stored_spec.clone(),
            StaticFileProvider::read_write(data_dir.static_files()).expect("static file provider"),
            RocksDBBuilder::new(data_dir.rocksdb())
                .with_default_tables()
                .build()
                .expect("RocksDB provider"),
            runtime.clone(),
        )
        .expect("provider factory");
        init_genesis(&provider_factory).expect("initialize genesis");

        let bundle = {
            let latest = provider_factory.latest().expect("latest state");
            let mut state = State::builder()
                .with_database(StateProviderDatabase::new(
                    latest.as_ref().into_evm_state_provider(),
                ))
                .with_bundle_update()
                .build();
            StorageBackedBytes::new(keccak256(CHAIN_CONFIG_SUBSPACE))
                .set(
                    &mut state,
                    &serde_json::to_vec(&changed_config).expect("serialize chain config"),
                )
                .expect("change the ArbOS chain config");
            state.merge_transitions(BundleRetention::Reverts);
            state.take_bundle()
        };
        let hashed_state =
            HashedPostState::from_bundle_state::<KeccakKeyHasher>(bundle.state()).into_sorted();
        let block = SealedBlock::<<ArbPrimitives as NodePrimitives>::Block>::from_sealed_parts(
            SealedHeader::seal_slow(Header {
                number: 1,
                parent_hash: stored_spec.genesis_hash(),
                timestamp: 1,
                ..Default::default()
            }),
            Default::default(),
        )
        .try_recover()
        .expect("empty block has no senders to recover");
        let block_1_hash = block.hash();
        let provider = provider_factory.provider_rw().expect("write provider");
        provider
            .append_blocks_with_state(
                vec![block],
                &ExecutionOutcome::new(bundle, vec![vec![]], 1, vec![]),
                hashed_state,
            )
            .expect("append block 1");
        provider.commit().expect("commit block 1");

        let header_only_block =
            SealedBlock::<<ArbPrimitives as NodePrimitives>::Block>::from_sealed_parts(
                SealedHeader::seal_slow(Header {
                    number: 2,
                    parent_hash: block_1_hash,
                    timestamp: 2,
                    ..Default::default()
                }),
                Default::default(),
            )
            .try_recover()
            .expect("empty block has no senders to recover");
        let provider = provider_factory.provider_rw().expect("write provider");
        provider
            .insert_block(&header_only_block)
            .expect("insert block 2 without executing it");
        provider
            .save_stage_checkpoint(StageId::Finish, StageCheckpoint::new(1))
            .expect("keep execution at block 1");
        provider.commit().expect("commit block 2");
        drop(provider_factory);

        let resolve = |config: &ChainConfig, block_number: u64| {
            resolve_chain_spec_from_database(
                &ArbChainSpec::pending(config.clone(), Default::default())
                    .expect("pending chain spec"),
                &data_dir,
                database_args.clone(),
                runtime.clone(),
                |_| Ok(block_number),
            )
        };

        resolve(&genesis_config, 0).expect("block 0 has the genesis config");
        let error =
            resolve(&changed_config, 0).expect_err("block 0 does not have the changed config");
        assert!(
            format!("{error:#}").contains("MaxUncompressedBatchSize"),
            "{error:#}"
        );
        resolve(&changed_config, 1).expect("block 1 has the changed config");
        let error =
            resolve(&genesis_config, 1).expect_err("block 1 does not have the genesis config");
        assert!(
            format!("{error:#}").contains("MaxUncompressedBatchSize"),
            "{error:#}"
        );

        resolve(&changed_config, 2).expect("block 2 is not executed, so block 1 is checked");
        let error =
            resolve(&genesis_config, 2).expect_err("block 1 does not have the genesis config");
        assert!(
            format!("{error:#}").contains("MaxUncompressedBatchSize"),
            "{error:#}"
        );

        let database = init_db(data_dir.db(), database_args.clone()).expect("database");
        let transaction = database.tx_mut().expect("write transaction");
        transaction
            .put::<tables::PruneCheckpoints>(
                PruneSegment::StorageHistory,
                PruneCheckpoint {
                    block_number: Some(1),
                    tx_number: None,
                    prune_mode: PruneMode::Full,
                },
            )
            .expect("store prune checkpoint");
        transaction.commit().expect("commit prune checkpoint");
        drop(database);

        let error = resolve(&genesis_config, 0).expect_err("pruned history must be rejected");
        assert!(
            format!("{error:#}").contains("state history before block 1 is pruned"),
            "{error:#}"
        );
        resolve(&changed_config, 1).expect("the head state is never pruned");
    }

    #[tokio::test]
    async fn validates_empty_and_malformed_stored_chain_configs() {
        let runtime = Runtime::test();
        for serialized_length in [0u64, 1] {
            let temp = tempfile::tempdir().expect("temporary directory");
            let path = PlatformPath::<DataDirPath>::from_str(
                temp.path().to_str().expect("UTF-8 temporary path"),
            )
            .expect("data directory");
            let data_dir = ChainPath::new(path, Chain::from(421614), DatadirArgs::default());
            std::fs::create_dir_all(data_dir.db()).expect("database directory");
            std::fs::create_dir_all(data_dir.static_files()).expect("static files directory");

            let stored_config = chain_config(24_576);
            let stored_spec = Arc::new(
                ArbChainSpec::from_nitro_genesis(
                    Genesis {
                        config: stored_config.clone(),
                        alloc: BTreeMap::from([(
                            ARBOS_STATE_ADDRESS,
                            GenesisAccount {
                                nonce: Some(1),
                                storage: Some(BTreeMap::from([
                                    (
                                        B256::from(subspace_slot(CHAIN_CONFIG_SUBSPACE, 0)),
                                        B256::from(U256::from(serialized_length)),
                                    ),
                                    (
                                        B256::from(subspace_slot(CHAIN_CONFIG_SUBSPACE, 1)),
                                        B256::from(U256::from(b'{')),
                                    ),
                                ])),
                                ..Default::default()
                            },
                        )]),
                        ..Default::default()
                    },
                    serde_json::to_vec(&stored_config).expect("serialize chain config"),
                    U256::from(50_000_000_000u64),
                    ArbOSInit::default(),
                )
                .expect("stored chain spec"),
            );
            let database_args = DatabaseArguments::default();
            let provider_factory =
                ProviderFactory::<NodeTypesWithDBAdapter<ArbNode, reth_db::DatabaseEnv>>::new(
                    init_db(data_dir.db(), database_args.clone()).expect("database"),
                    stored_spec.clone(),
                    StaticFileProvider::read_write(data_dir.static_files())
                        .expect("static file provider"),
                    RocksDBBuilder::new(data_dir.rocksdb())
                        .with_default_tables()
                        .build()
                        .expect("RocksDB provider"),
                    runtime.clone(),
                )
                .expect("provider factory");
            init_genesis(&provider_factory).expect("initialize genesis");
            drop(provider_factory);

            let mut mismatched_chain = stored_config.clone();
            mismatched_chain.chain_id += 1;
            for (config, expected_error) in [
                (stored_config, None),
                (chain_config(1), None),
                (mismatched_chain, Some("on ArbOS state with chain ID")),
            ] {
                for is_pending in [false, true] {
                    let supplied_spec = if is_pending {
                        Arc::new(
                            ArbChainSpec::pending(config.clone(), Default::default())
                                .expect("pending chain spec"),
                        )
                    } else {
                        ArbChainSpec::from_stored_genesis(
                            config.clone(),
                            SealedHeader::seal_slow(stored_spec.genesis_header().clone()),
                        )
                        .expect("resolved chain spec")
                    };
                    let result = resolve_chain_spec_from_sources(
                        &supplied_spec,
                        &RollupArgs::default(),
                        &data_dir,
                        database_args.clone(),
                        runtime.clone(),
                    )
                    .await;
                    let expected_error = expected_error
                        .or((serialized_length != 0).then_some("invalid ArbOS chain config"));
                    if let Some(expected_error) = expected_error {
                        let error = result.expect_err("invalid database must be rejected");
                        assert!(format!("{error:#}").contains(expected_error));
                    } else {
                        let resolution = result.expect("empty stored config is valid");
                        assert_eq!(resolution.chain_spec.chain_config(), &config);
                        assert_eq!(
                            resolution.chain_spec.genesis_header(),
                            stored_spec.genesis_header()
                        );
                        if is_pending {
                            assert_eq!(resolution.source, GenesisSource::Database);
                        } else {
                            assert!(Arc::ptr_eq(&resolution.chain_spec, &supplied_spec));
                            assert_eq!(resolution.source, GenesisSource::ChainSpec);
                        }
                    }
                }
            }
        }
    }
}
