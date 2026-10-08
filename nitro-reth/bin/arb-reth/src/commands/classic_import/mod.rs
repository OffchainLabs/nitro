// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

mod accounts;
mod storage;

use std::path::PathBuf;

use arb_node::{
    ArbNode,
    chainspec::ArbChainSpecParser,
    genesis::{
        ClassicImport, chain_spec_for_classic_import, classic_import_header,
        classic_tip_genesis_from_chain_data, locate_classic_chain_data, store_classic_chain_config,
    },
};
use arb_primitives::ArbPrimitives;
use clap::Parser;
use eyre::{ensure, eyre};
use reth_chainspec::EthChainSpec;
use reth_cli_commands::common::{AccessRights, Environment, EnvironmentArgs};
use reth_db::{tables, transaction::DbTxMut};
use reth_db_common::init::insert_genesis_hashes;
use reth_primitives_traits::{NodePrimitives, SealedBlock, SealedHeader};
use reth_provider::{
    BlockNumReader, BlockWriter, DBProvider, DatabaseProviderFactory, HeaderProvider,
    StageCheckpointWriter, StaticFileProviderFactory, StaticFileWriter,
};
use reth_stages_types::{StageCheckpoint, StageId};
use reth_static_file_types::StaticFileSegment;
use reth_tasks::Runtime;
use tracing::info;

use self::{
    accounts::AccountCollector,
    storage::{ClassicDatabaseImport, align_changeset_static_files},
};

/// Import an Arbitrum Classic state-transfer snapshot as the first Nitro block.
#[derive(Debug, Parser)]
#[command(name = "classic-import", bin_name = "arb-reth classic-import")]
pub struct ClassicImportCommand {
    #[command(flatten)]
    env: EnvironmentArgs<ArbChainSpecParser>,

    /// Path to the state-transfer index.json file.
    #[arg(long, value_name = "PATH")]
    state_import_file: PathBuf,

    /// Parent-chain RPC used to read the chain Initialize message.
    #[arg(long, value_name = "URL")]
    parent_chain_url: String,
}

impl ClassicImportCommand {
    pub async fn execute(mut self, runtime: Runtime) -> eyre::Result<()> {
        let input_chain_spec = self.env.chain.clone();
        let data_dir = self
            .env
            .datadir
            .clone()
            .resolve_datadir(input_chain_spec.chain());
        self.env.chain = match chain_spec_for_classic_import(
            &input_chain_spec,
            &data_dir,
            self.env.db.database_args(),
        )? {
            Some(stored) => stored,
            None => {
                info!(
                    target: "arb::classic_import",
                    block = input_chain_spec.classic_tip_or_nitro_genesis_block_number(),
                    "Storing the Classic tip block as genesis"
                );
                let chain_data = locate_classic_chain_data(&self.state_import_file).ok_or_else(|| {
                    eyre!(
                        "the database at {} is empty and no nitro/l2chaindata was found next to {}",
                        data_dir.data_dir().display(),
                        self.state_import_file.display()
                    )
                })?;
                info!(
                    target: "arb::classic_import",
                    path = %chain_data.display(),
                    "Reading the Classic tip block from the export's chain data"
                );
                classic_tip_genesis_from_chain_data(&input_chain_spec, &chain_data)?
            }
        };
        let chain_config = self.env.chain.genesis().config.clone();

        let Environment {
            config,
            provider_factory,
            ..
        } = self.env.init::<ArbNode>(AccessRights::RW, runtime)?;
        let provider = provider_factory.database_provider_rw()?;
        let parent_number = provider.last_block_number()?;
        let parent = provider
            .sealed_header(parent_number)?
            .ok_or_else(|| eyre!("canonical parent block {parent_number} has no header"))?;

        let import = ClassicImport::prepare(
            &input_chain_spec,
            &self.state_import_file,
            &self.parent_chain_url,
            parent.timestamp,
        )
        .await?;
        ensure!(
            import.next_block_number == parent_number + 1,
            "state-transfer requires canonical parent block {}, but database tip is {}",
            import.next_block_number - 1,
            parent_number
        );

        info!(
            target: "arb::classic_import",
            block = import.next_block_number,
            "Reading Classic state into the disk-backed sorter"
        );
        let account_sort_file_size = config.stages.etl.file_size;
        ensure!(
            account_sort_file_size > 0,
            "account sort file size cannot be zero"
        );
        let account_sort_dir = config.stages.etl.dir.clone();
        let collector =
            AccountCollector::collect(&import, account_sort_file_size, account_sort_dir.clone())?;

        provider.tx_ref().clear::<tables::HashedAccounts>()?;
        provider.tx_ref().clear::<tables::HashedStorages>()?;
        provider.tx_ref().clear::<tables::AccountsTrie>()?;
        provider.tx_ref().clear::<tables::StoragesTrie>()?;
        collector.write_chunks(|accounts| {
            insert_genesis_hashes(
                &provider,
                accounts.iter().map(|(address, account)| (address, account)),
            )?;
            Ok(())
        })?;
        info!(target: "arb::classic_import", "Computing imported state root");
        let database = ClassicDatabaseImport::new(&provider, import.next_block_number);
        let state_root = database.state_root()?;
        let block = SealedBlock::<<ArbPrimitives as NodePrimitives>::Block>::from_sealed_parts(
            SealedHeader::seal_slow(classic_import_header(
                parent.hash(),
                import.next_block_number,
                parent.timestamp,
                state_root,
                import.arbos_version,
            )),
            Default::default(),
        )
        .try_recover()
        .expect("empty block has no senders to recover");
        provider.insert_block(&block)?;
        provider
            .static_file_provider()
            .latest_writer(StaticFileSegment::Receipts)?
            .increment_block(import.next_block_number)?;

        info!(target: "arb::classic_import", "Writing imported state");
        provider.tx_ref().clear::<tables::PlainAccountState>()?;
        provider.tx_ref().clear::<tables::PlainStorageState>()?;
        let collector =
            AccountCollector::collect(&import, account_sort_file_size, account_sort_dir)?;
        collector.write_chunks(|accounts| {
            database.write_accounts(accounts.iter().map(|(address, account)| (address, account)))
        })?;
        database.seal_history()?;

        for stage in StageId::ALL {
            provider
                .save_stage_checkpoint(stage, StageCheckpoint::new(import.next_block_number))?;
        }
        store_classic_chain_config(provider.tx_ref(), &chain_config)?;
        provider.commit()?;
        drop(provider_factory);
        align_changeset_static_files(&data_dir.static_files(), parent_number)?;

        info!(
            target: "arb::classic_import",
            block = import.next_block_number,
            block_hash = %block.hash(),
            %state_root,
            "Classic state import complete"
        );
        Ok(())
    }
}

#[cfg(test)]
mod tests {
    use std::collections::BTreeMap;

    use alloy_genesis::{ChainConfig, GenesisAccount};
    use alloy_primitives::{Address, B256, Bytes, U256, keccak256};
    use alloy_trie::{
        TrieAccount,
        root::{state_root_unhashed, storage_root_unhashed},
    };
    use arb_node::{
        args::RollupArgs,
        chainspec::ChainInfo,
        genesis::{classic_tip_genesis, resolve_chain_spec},
    };
    use reth::CliRunner;
    use reth_chainspec::MAINNET;
    use reth_cli::chainspec::ChainSpecParser;
    use reth_db::mdbx::DatabaseArguments;
    use reth_db_common::init::init_genesis_with_settings;
    use reth_provider::{
        AccountReader, BlockHashReader, MetadataProvider, ProviderError, StorageSettings,
        test_utils::{
            create_test_provider_factory, create_test_provider_factory_with_chain_spec_and_db_args,
        },
    };

    use super::*;

    #[test]
    fn parses_classic_import_command() {
        let command = ClassicImportCommand::try_parse_from([
            "arb-reth",
            "--chain",
            arb_one_chain_info(),
            "--state-import-file",
            "state/index.json",
            "--parent-chain-url",
            "http://localhost:8545",
        ])
        .expect("parse classic-import flags");

        assert_eq!(command.state_import_file, PathBuf::from("state/index.json"));
        assert_eq!(command.parent_chain_url, "http://localhost:8545");
        assert!(command.env.chain.is_pending());
    }

    fn arb_one_chain_info() -> &'static str {
        r#"{"chain-config":{"chainId":42161,"arbitrum":{"EnableArbOS":true,"InitialArbOSVersion":6,"InitialChainOwner":"0x0000000000000000000000000000000000000000","GenesisBlockNum":22207817}},"parent-chain-id":1,"has-genesis-state":true,"rollup":{"bridge":"0x1111111111111111111111111111111111111111","deployed-at":15447158}}"#
    }

    #[test]
    fn empty_database_requires_the_export_chain_data() {
        let dir = tempfile::tempdir().expect("temporary directory");
        let export = dir.path().join("export");
        let index = export.join("state").join("0x152dd48").join("index.json");
        std::fs::create_dir_all(index.parent().unwrap()).unwrap();
        std::fs::write(&index, b"{}").unwrap();
        let datadir = dir.path().join("datadir");
        let command = ClassicImportCommand::try_parse_from([
            "arb-reth",
            "--chain",
            arb_one_chain_info(),
            "--datadir",
            datadir.to_str().expect("UTF-8 temporary path"),
            "--state-import-file",
            index.to_str().expect("UTF-8 temporary path"),
            "--parent-chain-url",
            "http://127.0.0.1:1",
        ])
        .expect("parse classic-import flags");
        let runner = CliRunner::try_default_runtime().expect("create runtime");

        let error = runner
            .block_on(command.execute(runner.runtime()))
            .expect_err("an export without nitro/l2chaindata must fail");

        assert!(
            error.to_string().contains("nitro/l2chaindata"),
            "error must point at the missing chain data: {error:#}"
        );
    }

    #[test]
    fn empty_database_stores_the_classic_tip_as_genesis() {
        let dir = tempfile::tempdir().expect("temporary directory");
        let datadir = dir.path().to_str().expect("UTF-8 temporary path");
        let mut command = ClassicImportCommand::try_parse_from([
            "arb-reth",
            "--chain",
            arb_one_chain_info(),
            "--datadir",
            datadir,
            "--state-import-file",
            "state/index.json",
            "--parent-chain-url",
            "http://localhost:8545",
        ])
        .expect("parse classic-import flags");
        let pending = command.env.chain.clone();
        let data_dir = command.env.datadir.clone().resolve_datadir(pending.chain());
        let tip_hash = B256::repeat_byte(0xa9);
        let tip = SealedHeader::new(
            alloy_consensus::Header {
                number: 22_207_816,
                timestamp: 0x630f70f6,
                ..Default::default()
            },
            tip_hash,
        );

        assert!(
            chain_spec_for_classic_import(&pending, &data_dir, command.env.db.database_args())
                .expect("inspect empty datadir")
                .is_none(),
            "an empty datadir has no stored genesis"
        );

        command.env.chain = classic_tip_genesis(&pending, tip).expect("Classic tip genesis");
        let runner = CliRunner::try_default_runtime().expect("create runtime");
        let Environment {
            provider_factory, ..
        } = command
            .env
            .init::<ArbNode>(AccessRights::RW, runner.runtime())
            .expect("initialize database with the Classic tip as genesis");
        let provider = provider_factory.provider().expect("provider");
        assert_eq!(provider.last_block_number().unwrap(), 22_207_816);
        assert_eq!(provider.block_hash(22_207_816).unwrap(), Some(tip_hash));
        assert_eq!(
            provider
                .header_by_number(22_207_816)
                .unwrap()
                .map(|header| header.timestamp),
            Some(0x630f70f6)
        );
        drop(provider);
        drop(provider_factory);

        align_changeset_static_files(&data_dir.static_files(), 22_207_816)
            .expect("align changeset static files");
        let Environment {
            provider_factory, ..
        } = command
            .env
            .init::<ArbNode>(AccessRights::RW, runner.runtime())
            .expect("reopen database after aligning changeset static files");
        for segment in [
            StaticFileSegment::AccountChangeSets,
            StaticFileSegment::StorageChangeSets,
        ] {
            assert_eq!(
                provider_factory
                    .static_file_provider()
                    .get_highest_static_file_block(segment),
                Some(22_207_816),
                "{segment:?} must be indexed at the genesis block"
            );
        }
        drop(provider_factory);

        let stored =
            chain_spec_for_classic_import(&pending, &data_dir, command.env.db.database_args())
                .expect("read stored genesis")
                .expect("database is initialized");
        assert_eq!(stored.genesis_hash(), tip_hash);
        assert_eq!(stored.genesis_header().number, 22_207_816);

        let error = runner
            .block_on(resolve_chain_spec(
                &pending,
                &RollupArgs::default(),
                &data_dir,
                command.env.db.database_args(),
                runner.runtime(),
            ))
            .expect_err("genesis without a stored chain config must not resolve");
        assert!(
            format!("{error:#}").contains("stored chain config"),
            "{error:#}"
        );
    }

    #[test]
    fn imported_state_is_written_in_chunks_without_classic_history() {
        let factory = create_test_provider_factory();
        init_genesis_with_settings(&factory, StorageSettings::v2()).expect("genesis");
        let provider = factory.database_provider_rw().expect("provider");
        let first = Address::repeat_byte(0x11);
        let second = Address::repeat_byte(0x22);
        let funded = GenesisAccount {
            balance: U256::from(7),
            nonce: Some(1),
            code: Some(Bytes::from_static(&[0x60, 0x00])),
            storage: Some(BTreeMap::from([(
                B256::repeat_byte(0x33),
                B256::repeat_byte(0x44),
            )])),
            private_key: None,
        };
        let plain = GenesisAccount {
            balance: U256::from(9),
            ..Default::default()
        };

        for (address, account) in [(&first, &funded), (&second, &plain)] {
            insert_genesis_hashes(&provider, std::iter::once((address, account)))
                .expect("hashed state chunk");
            ClassicDatabaseImport::new(&provider, 1)
                .write_accounts(std::iter::once((address, account)))
                .expect("state chunk");
        }
        ClassicDatabaseImport::new(&provider, 1)
            .seal_history()
            .expect("seal history");
        for stage in StageId::ALL {
            provider
                .save_stage_checkpoint(stage, StageCheckpoint::new(1))
                .expect("checkpoint");
        }
        provider.commit().expect("commit");

        let provider = factory.provider().expect("read provider");
        assert_eq!(
            provider.basic_account(&first).unwrap().map(|a| a.balance),
            Some(U256::from(7))
        );
        assert_eq!(
            provider.basic_account(&second).unwrap().map(|a| a.balance),
            Some(U256::from(9))
        );
        let static_files = factory.static_file_provider();
        for segment in [
            StaticFileSegment::AccountChangeSets,
            StaticFileSegment::StorageChangeSets,
        ] {
            assert_eq!(
                static_files.get_highest_static_file_block(segment),
                Some(1),
                "{segment:?} must reach the import block"
            );
        }
        let error = factory
            .history_by_block_number(0)
            .expect("historical provider")
            .basic_account(&first)
            .expect_err("Classic-era state must be reported as pruned");
        assert!(
            matches!(error, ProviderError::StateAtBlockPruned(1)),
            "{error}"
        );
    }

    #[test]
    fn stores_classic_chain_config() {
        let factory = create_test_provider_factory();
        let provider = factory.database_provider_rw().expect("provider");
        let chain_config = MAINNET.genesis().config.clone();
        store_classic_chain_config(provider.tx_ref(), &chain_config).expect("store chain config");
        provider.commit().expect("commit");

        let stored = factory
            .get_metadata("arbitrum_chain_config")
            .expect("read metadata")
            .expect("stored chain config");
        assert_eq!(
            serde_json::from_slice::<ChainConfig>(&stored).expect("parse chain config"),
            chain_config
        );
    }

    #[test]
    fn disk_backed_import_computes_the_expected_state_root() {
        let factory = create_test_provider_factory();
        let provider = factory.database_provider_rw().expect("provider");
        let address = Address::repeat_byte(0x11);
        let slot = B256::repeat_byte(0x22);
        let value = B256::repeat_byte(0x33);
        let code = Bytes::from_static(&[1, 2, 3]);
        let account = GenesisAccount {
            balance: U256::from(42),
            nonce: Some(7),
            code: Some(code.clone()),
            storage: Some(BTreeMap::from([(slot, value)])),
            private_key: None,
        };

        insert_genesis_hashes(&provider, std::iter::once((&address, &account)))
            .expect("insert hashes");
        let root = ClassicDatabaseImport::new(&provider, 1)
            .state_root()
            .expect("state root");
        let expected = state_root_unhashed([(
            address,
            TrieAccount {
                nonce: 7,
                balance: U256::from(42),
                storage_root: storage_root_unhashed([(slot, U256::from_be_bytes(value.0))]),
                code_hash: keccak256(code),
            },
        )]);

        assert_eq!(root, expected);
    }

    #[test]
    #[ignore = "requires the Arbitrum One Classic export and an archive L1 RPC"]
    fn real_arb_one_export_matches_the_canonical_transition() {
        let state_import_file = std::env::var_os("CLASSIC_IMPORT_FILE")
            .map(PathBuf::from)
            .expect("set CLASSIC_IMPORT_FILE to the Classic export index.json");
        let parent_chain_url = std::env::var("PARENT_CHAIN_URL")
            .expect("set PARENT_CHAIN_URL to an archive Ethereum RPC");
        let chain_info_path = concat!(
            env!("CARGO_MANIFEST_DIR"),
            "/../../../cmd/chaininfo/arbitrum_chain_info.json"
        );
        let chain_infos: Vec<ChainInfo> = serde_json::from_reader(
            std::fs::File::open(chain_info_path).expect("open Arbitrum chain-info"),
        )
        .expect("parse Arbitrum chain-info");
        let chain_info = chain_infos
            .into_iter()
            .find(|chain_info| chain_info.chain_config.chain_id == 42_161)
            .expect("Arbitrum One chain-info");
        let chain_spec = ArbChainSpecParser::parse(
            &serde_json::to_string(&chain_info).expect("serialize Arbitrum One chain-info"),
        )
        .expect("parse Arbitrum One chain-info");

        let runner = CliRunner::try_default_runtime().expect("create runtime");
        let import = runner
            .block_on(ClassicImport::prepare(
                &chain_spec,
                &state_import_file,
                &parent_chain_url,
                0x630f70f6,
            ))
            .expect("prepare Classic import");
        assert_eq!(import.next_block_number, 22_207_817);

        let factory = create_test_provider_factory_with_chain_spec_and_db_args(
            MAINNET.clone(),
            DatabaseArguments::test().with_geometry_max_size(Some(64 * 1024 * 1024 * 1024)),
        );
        let provider = factory.database_provider_rw().expect("provider");
        let collector = AccountCollector::collect(&import, 512 * 1024 * 1024, None)
            .expect("collect Classic accounts");
        collector
            .write_chunks(|accounts| {
                insert_genesis_hashes(
                    &provider,
                    accounts.iter().map(|(address, account)| (address, account)),
                )?;
                Ok(())
            })
            .expect("write hashed state");
        let state_root = ClassicDatabaseImport::new(&provider, import.next_block_number)
            .state_root()
            .expect("compute Classic state root");
        assert_eq!(
            state_root,
            "0x7f2bfc4481d02bfcfc606ebb949384ef78d03a0f30a2dc9cccd652eb80926ae1"
                .parse::<B256>()
                .unwrap()
        );
        let header = classic_import_header(
            "0xa903d86321a537beab1a892c387c3198a6dd75dbd4a68346b04642770d20d8fe"
                .parse::<B256>()
                .unwrap(),
            import.next_block_number,
            0x630f70f6,
            state_root,
            import.arbos_version,
        );
        assert_eq!(
            header.hash_slow(),
            "0x7d237dd685b96381544e223f8906e35645d63b89c19983f2246db48568c07986"
                .parse::<B256>()
                .unwrap()
        );
    }
}
