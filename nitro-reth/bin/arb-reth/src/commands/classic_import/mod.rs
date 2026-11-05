// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

mod accounts;
mod storage;

use std::path::PathBuf;

use alloy_primitives::{B256, b256};
use arb_node::{
    ArbNode,
    chainspec::ArbChainSpecParser,
    genesis::{
        ClassicImport, chain_spec_for_classic_import, classic_import_header,
        classic_tip_genesis_from_chain_data, locate_classic_chain_data, store_classic_chain_config,
    },
};
use arb_primitives::ArbPrimitives;
use arbos::types::ParsedInitMessage;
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

const ARBITRUM_ONE_CHAIN_ID: u64 = 42_161;
const ARBITRUM_ONE_CLASSIC_IMPORT_BLOCK_HASH: B256 =
    b256!("0x7d237dd685b96381544e223f8906e35645d63b89c19983f2246db48568c07986");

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

    /// Expected hash of the imported block, defaulting to the known Arbitrum One transition
    /// block. The import is not committed if the computed block differs.
    #[arg(long, value_name = "HASH")]
    expected_block_hash: Option<B256>,
}

impl ClassicImportCommand {
    fn expected_block_hash(&self, chain_id: u64) -> Option<B256> {
        self.expected_block_hash.or_else(|| {
            (chain_id == ARBITRUM_ONE_CHAIN_ID).then_some(ARBITRUM_ONE_CLASSIC_IMPORT_BLOCK_HASH)
        })
    }

    pub async fn execute(self, runtime: Runtime) -> eyre::Result<()> {
        let init =
            ClassicImport::read_init_message(&self.env.chain, &self.parent_chain_url).await?;
        self.import(runtime, init)
    }

    fn import(mut self, runtime: Runtime, init: ParsedInitMessage) -> eyre::Result<()> {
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

        let static_files = data_dir.static_files();
        if !static_files.try_exists()? {
            drop(
                self.env
                    .init::<ArbNode>(AccessRights::RW, runtime.clone())?,
            );
        }
        align_changeset_static_files(
            &static_files,
            input_chain_spec.classic_tip_or_nitro_genesis_block_number(),
        )?;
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
            parent.timestamp,
            init,
        )?;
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
        let collector = AccountCollector::collect(
            &import,
            account_sort_file_size,
            config.stages.etl.dir.clone(),
        )?;

        info!(target: "arb::classic_import", "Writing imported state");
        provider.tx_ref().clear::<tables::PlainAccountState>()?;
        provider.tx_ref().clear::<tables::PlainStorageState>()?;
        provider.tx_ref().clear::<tables::HashedAccounts>()?;
        provider.tx_ref().clear::<tables::HashedStorages>()?;
        provider.tx_ref().clear::<tables::AccountsTrie>()?;
        provider.tx_ref().clear::<tables::StoragesTrie>()?;
        let database = ClassicDatabaseImport::new(&provider, import.next_block_number);
        collector.write_chunks(|accounts| {
            insert_genesis_hashes(
                &provider,
                accounts.iter().map(|(address, account)| (address, account)),
            )?;
            database.write_accounts(accounts.iter().map(|(address, account)| (address, account)))
        })?;
        info!(target: "arb::classic_import", "Computing imported state root");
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
        ensure_expected_block_hash(
            self.expected_block_hash(chain_config.chain_id),
            block.hash(),
            state_root,
        )?;
        provider.insert_block(&block)?;
        provider
            .static_file_provider()
            .latest_writer(StaticFileSegment::Receipts)?
            .increment_block(import.next_block_number)?;
        database.seal_history()?;

        for stage in StageId::ALL {
            provider
                .save_stage_checkpoint(stage, StageCheckpoint::new(import.next_block_number))?;
        }
        store_classic_chain_config(provider.tx_ref(), &chain_config)?;
        provider.commit()?;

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

fn ensure_expected_block_hash(
    expected: Option<B256>,
    computed: B256,
    state_root: B256,
) -> eyre::Result<()> {
    if let Some(expected) = expected {
        ensure!(
            computed == expected,
            "imported block hash {computed} does not match the expected {expected} (state root {state_root}); the export may be truncated or wrong"
        );
    }
    Ok(())
}

#[cfg(test)]
mod tests {
    use std::{collections::BTreeMap, path::Path, sync::LazyLock};

    use alloy_genesis::{ChainConfig, GenesisAccount};
    use alloy_primitives::{Address, Bytes, U256, keccak256};
    use alloy_trie::{
        TrieAccount,
        root::{state_root_ref_unhashed, state_root_unhashed, storage_root_unhashed},
    };
    use arb_chainspec::ARBITRUM_ONE_NITRO_GENESIS_BLOCK;
    use arb_node::{
        args::RollupArgs,
        chainspec::{ArbChainSpec, ChainInfo},
        genesis::{GenesisSource, classic_tip_genesis, resolve_chain_spec, resolve_chain_spec_at},
    };
    use reth::CliRunner;
    use reth_chainspec::MAINNET;
    use reth_cli::chainspec::ChainSpecParser;
    use reth_db::mdbx::DatabaseArguments;
    use reth_db_common::init::init_genesis_with_settings;
    use reth_provider::{
        AccountReader, BlockHashReader, MetadataProvider, ProviderError, PruneCheckpointReader,
        StageCheckpointReader, StateProviderFactory, StorageSettings,
        providers::BlockchainProvider,
        test_utils::{
            create_test_provider_factory, create_test_provider_factory_with_chain_spec_and_db_args,
        },
    };
    use reth_prune::PruneSegment;
    use serde_json::json;

    use super::*;

    const EXPORTED_ACCOUNT: Address = Address::repeat_byte(0x11);
    const EXPORTED_CONTRACT: Address = Address::repeat_byte(0x12);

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

    #[test]
    fn expected_block_hash_defaults_to_the_arbitrum_one_transition() {
        let parse = |extra: &[&str]| {
            let mut args = vec![
                "arb-reth",
                "--chain",
                arb_one_chain_info(),
                "--state-import-file",
                "state/index.json",
                "--parent-chain-url",
                "http://localhost:8545",
            ];
            args.extend_from_slice(extra);
            ClassicImportCommand::try_parse_from(args).expect("parse classic-import flags")
        };

        assert_eq!(
            parse(&[]).expected_block_hash(42_161),
            Some(ARBITRUM_ONE_CLASSIC_IMPORT_BLOCK_HASH)
        );
        assert_eq!(parse(&[]).expected_block_hash(421_614), None);
        let override_hash = B256::repeat_byte(0x11);
        assert_eq!(
            parse(&["--expected-block-hash", &override_hash.to_string()])
                .expected_block_hash(42_161),
            Some(override_hash)
        );
    }

    #[test]
    fn expected_block_hash_rejects_a_different_import() {
        let expected = B256::repeat_byte(0x7d);
        let state_root = B256::repeat_byte(0x7f);

        ensure_expected_block_hash(None, B256::repeat_byte(0x01), state_root)
            .expect("no expected hash accepts any block");
        ensure_expected_block_hash(Some(expected), expected, state_root)
            .expect("the expected block is accepted");
        let error = ensure_expected_block_hash(Some(expected), B256::repeat_byte(0x01), state_root)
            .expect_err("a different block must be rejected");
        assert!(
            error.to_string().contains("does not match the expected"),
            "{error}"
        );
    }

    fn arb_one_chain_info() -> &'static str {
        static CHAIN_INFO: LazyLock<String> =
            LazyLock::new(|| classic_chain_info(ARBITRUM_ONE_CHAIN_ID, 1, 15447158).to_string());
        &CHAIN_INFO
    }

    fn classic_chain_info(
        chain_id: u64,
        parent_chain_id: u64,
        deployed_at: u64,
    ) -> serde_json::Value {
        json!({
            "chain-config": {
                "chainId": chain_id,
                "arbitrum": {
                    "EnableArbOS": true,
                    "InitialArbOSVersion": 6,
                    "InitialChainOwner": Address::ZERO,
                    "GenesisBlockNum": ARBITRUM_ONE_NITRO_GENESIS_BLOCK
                }
            },
            "parent-chain-id": parent_chain_id,
            "has-genesis-state": true,
            "rollup": {
                "bridge": Address::repeat_byte(0x11),
                "deployed-at": deployed_at
            }
        })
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

        let error = command
            .import(runner.runtime(), init_message(arb_one_chain_info()))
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
                number: ARBITRUM_ONE_NITRO_GENESIS_BLOCK - 1,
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
        assert_eq!(
            provider.last_block_number().unwrap(),
            ARBITRUM_ONE_NITRO_GENESIS_BLOCK - 1
        );
        assert_eq!(
            provider
                .block_hash(ARBITRUM_ONE_NITRO_GENESIS_BLOCK - 1)
                .unwrap(),
            Some(tip_hash)
        );
        assert_eq!(
            provider
                .header_by_number(ARBITRUM_ONE_NITRO_GENESIS_BLOCK - 1)
                .unwrap()
                .map(|header| header.timestamp),
            Some(0x630f70f6)
        );
        drop(provider);
        drop(provider_factory);

        align_changeset_static_files(
            &data_dir.static_files(),
            ARBITRUM_ONE_NITRO_GENESIS_BLOCK - 1,
        )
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
                Some(ARBITRUM_ONE_NITRO_GENESIS_BLOCK - 1),
                "{segment:?} must be indexed at the genesis block"
            );
        }
        drop(provider_factory);

        let stored =
            chain_spec_for_classic_import(&pending, &data_dir, command.env.db.database_args())
                .expect("read stored genesis")
                .expect("database is initialized");
        assert_eq!(stored.genesis_hash(), tip_hash);
        assert_eq!(
            stored.genesis_header().number,
            ARBITRUM_ONE_NITRO_GENESIS_BLOCK - 1
        );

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
    fn imports_the_export_into_a_genesis_left_unaligned_by_a_failed_run() {
        let dir = tempfile::tempdir().expect("temporary directory");
        let datadir = dir.path().join("datadir");
        let index = write_export(&dir.path().join("export"));
        let command = |extra: &[&str]| {
            let mut args = vec![
                "arb-reth",
                "--chain",
                test_chain_info(),
                "--datadir",
                datadir.to_str().expect("UTF-8 temporary path"),
                "--state-import-file",
                index.to_str().expect("UTF-8 temporary path"),
                "--parent-chain-url",
                "http://127.0.0.1:1",
            ];
            args.extend_from_slice(extra);
            ClassicImportCommand::try_parse_from(args).expect("parse classic-import flags")
        };
        let mut genesis_run = command(&[]);
        let pending = genesis_run.env.chain.clone();
        let data_dir = genesis_run
            .env
            .datadir
            .clone()
            .resolve_datadir(pending.chain());
        let tip_hash = B256::repeat_byte(0xa9);
        genesis_run.env.chain = classic_tip_genesis(
            &pending,
            SealedHeader::new(
                alloy_consensus::Header {
                    number: ARBITRUM_ONE_NITRO_GENESIS_BLOCK - 1,
                    timestamp: 0x630f70f6,
                    ..Default::default()
                },
                tip_hash,
            ),
        )
        .expect("Classic tip genesis");
        let runner = CliRunner::try_default_runtime().expect("create runtime");
        drop(
            genesis_run
                .env
                .init::<ArbNode>(AccessRights::RW, runner.runtime())
                .expect("commit the Classic tip as genesis"),
        );

        let error = command(&[
            "--expected-block-hash",
            &B256::repeat_byte(0x11).to_string(),
        ])
        .import(runner.runtime(), init_message(test_chain_info()))
        .expect_err("a different expected block must abort the import");
        assert!(
            format!("{error:#}").contains("does not match the expected"),
            "{error:#}"
        );
        command(&[])
            .import(runner.runtime(), init_message(test_chain_info()))
            .expect("import the Classic export");
        let error = command(&[])
            .import(runner.runtime(), init_message(test_chain_info()))
            .expect_err("the import block is already committed");
        assert!(
            format!("{error:#}").contains(&format!(
                "requires canonical parent block {}",
                ARBITRUM_ONE_NITRO_GENESIS_BLOCK - 1
            )),
            "{error:#}"
        );

        let mut env = command(&[]).env;
        let resolution = runner
            .block_on(resolve_chain_spec(
                &pending,
                &RollupArgs::default(),
                &data_dir,
                env.db.database_args(),
                runner.runtime(),
            ))
            .expect("resolve the imported chain spec");
        assert_eq!(resolution.source, GenesisSource::Database);
        env.chain = resolution.chain_spec;
        assert_eq!(env.chain.genesis_hash(), tip_hash);
        let Environment {
            provider_factory, ..
        } = env
            .init::<ArbNode>(AccessRights::RO, runner.runtime())
            .expect("reopen the imported database");
        let provider = provider_factory.provider().expect("provider");
        assert_eq!(
            provider.last_block_number().unwrap(),
            ARBITRUM_ONE_NITRO_GENESIS_BLOCK
        );
        let header = provider
            .sealed_header(ARBITRUM_ONE_NITRO_GENESIS_BLOCK)
            .unwrap()
            .expect("imported header");
        assert_eq!(header.parent_hash, tip_hash);
        assert_eq!(header.state_root, expected_state_root(&pending, &index));
        assert_eq!(
            provider
                .get_stage_checkpoint(StageId::Finish)
                .unwrap()
                .map(|checkpoint| checkpoint.block_number),
            Some(ARBITRUM_ONE_NITRO_GENESIS_BLOCK)
        );
        assert_eq!(
            provider
                .basic_account(&EXPORTED_ACCOUNT)
                .unwrap()
                .map(|account| account.balance),
            Some(U256::from(7))
        );
        let latest = provider_factory.latest().expect("latest state");
        assert_eq!(
            latest
                .basic_account(&EXPORTED_CONTRACT)
                .unwrap()
                .map(|account| account.balance),
            Some(U256::from(42))
        );
        assert_eq!(
            latest
                .storage(EXPORTED_CONTRACT, B256::repeat_byte(0x22))
                .unwrap(),
            Some(U256::from_be_bytes(B256::repeat_byte(0x33).0))
        );
        assert_eq!(
            latest
                .account_code(&EXPORTED_CONTRACT)
                .unwrap()
                .map(|code| code.original_bytes()),
            Some(Bytes::from_static(&[1, 2, 3]))
        );
        for segment in [
            StaticFileSegment::AccountChangeSets,
            StaticFileSegment::StorageChangeSets,
        ] {
            assert_eq!(
                provider_factory
                    .static_file_provider()
                    .get_highest_static_file_block(segment),
                Some(ARBITRUM_ONE_NITRO_GENESIS_BLOCK),
                "{segment:?} must reach the import block"
            );
        }
        let error = BlockchainProvider::new(provider_factory.clone())
            .expect("blockchain provider")
            .history_by_block_number(ARBITRUM_ONE_NITRO_GENESIS_BLOCK - 1)
            .expect("historical provider")
            .basic_account(&EXPORTED_ACCOUNT)
            .expect_err("Classic-era state must be reported as pruned");
        assert!(
            matches!(
                error,
                ProviderError::InsufficientChangesets {
                    requested,
                    ref available,
                } if requested == ARBITRUM_ONE_NITRO_GENESIS_BLOCK - 1
                    && *available == (ARBITRUM_ONE_NITRO_GENESIS_BLOCK..=ARBITRUM_ONE_NITRO_GENESIS_BLOCK)
            ),
            "{error}"
        );
    }

    fn import_classic_export(datadir: &Path, export: &Path, runner: &CliRunner) {
        let index = write_export(export);
        let mut command = ClassicImportCommand::try_parse_from([
            "arb-reth",
            "--chain",
            test_chain_info(),
            "--datadir",
            datadir.to_str().expect("UTF-8 temporary path"),
            "--state-import-file",
            index.to_str().expect("UTF-8 temporary path"),
            "--parent-chain-url",
            "http://127.0.0.1:1",
        ])
        .expect("parse classic-import flags");
        let pending = command.env.chain.clone();
        let tip = SealedHeader::new(
            alloy_consensus::Header {
                number: ARBITRUM_ONE_NITRO_GENESIS_BLOCK - 1,
                timestamp: 0x630f70f6,
                ..Default::default()
            },
            B256::repeat_byte(0xa9),
        );
        command.env.chain = classic_tip_genesis(&pending, tip).expect("Classic tip genesis");
        drop(
            command
                .env
                .init::<ArbNode>(AccessRights::RW, runner.runtime())
                .expect("commit the Classic tip as genesis"),
        );
        command.env.chain = pending;
        command
            .import(runner.runtime(), init_message(test_chain_info()))
            .expect("import the Classic export");
    }

    #[test]
    fn re_execute_resolves_the_classic_genesis_from_the_datadir() {
        let dir = tempfile::tempdir().expect("temporary directory");
        let datadir = dir.path().join("datadir");
        let runner = CliRunner::try_default_runtime().expect("create runtime");
        import_classic_export(&datadir, &dir.path().join("export"), &runner);

        let command = crate::commands::re_execute::Command::<ArbChainSpecParser>::try_parse_from([
            "arb-reth",
            "--chain",
            test_chain_info(),
            "--datadir",
            datadir.to_str().expect("UTF-8 temporary path"),
        ])
        .expect("parse re-execute flags");
        let error = runner
            .block_on(command.execute::<ArbNode>(arb_node::cli_components, runner.runtime()))
            .expect_err("the import block is the head, so there is nothing to re-execute");
        assert!(
            format!("{error:#}").contains(&format!(
                "--from ({}) is beyond --to ({ARBITRUM_ONE_NITRO_GENESIS_BLOCK})",
                ARBITRUM_ONE_NITRO_GENESIS_BLOCK + 1
            )),
            "{error:#}"
        );
    }

    #[test]
    fn checking_at_an_unwind_target_keeps_the_stored_classic_chain_config() {
        let dir = tempfile::tempdir().expect("temporary directory");
        let datadir = dir.path().join("datadir");
        let index = write_export(&dir.path().join("export"));
        let mut command = ClassicImportCommand::try_parse_from([
            "arb-reth",
            "--chain",
            test_chain_info(),
            "--datadir",
            datadir.to_str().expect("UTF-8 temporary path"),
            "--state-import-file",
            index.to_str().expect("UTF-8 temporary path"),
            "--parent-chain-url",
            "http://127.0.0.1:1",
        ])
        .expect("parse classic-import flags");
        let pending = command.env.chain.clone();
        let data_dir = command.env.datadir.clone().resolve_datadir(pending.chain());
        let database_args = command.env.db.database_args();
        let runner = CliRunner::try_default_runtime().expect("create runtime");
        let tip = SealedHeader::new(
            alloy_consensus::Header {
                number: ARBITRUM_ONE_NITRO_GENESIS_BLOCK - 1,
                timestamp: 0x630f70f6,
                ..Default::default()
            },
            B256::repeat_byte(0xa9),
        );
        command.env.chain = classic_tip_genesis(&pending, tip).expect("Classic tip genesis");
        drop(
            command
                .env
                .init::<ArbNode>(AccessRights::RW, runner.runtime())
                .expect("commit the Classic tip as genesis"),
        );
        command.env.chain = pending;
        command
            .import(runner.runtime(), init_message(test_chain_info()))
            .expect("import the Classic export");

        let mut moved_fork = classic_chain_info(412346, 1337, 1);
        moved_fork["chain-config"]["berlinBlock"] = ARBITRUM_ONE_NITRO_GENESIS_BLOCK.into();
        let moved_fork = ArbChainSpecParser::parse(&moved_fork.to_string())
            .expect("parse chain-info with a moved fork");
        let start_with_moved_fork = || {
            runner
                .block_on(resolve_chain_spec(
                    &moved_fork,
                    &RollupArgs::default(),
                    &data_dir,
                    database_args.clone(),
                    runner.runtime(),
                ))
                .expect_err("a fork moved below the head must be rejected")
        };

        let error = start_with_moved_fork();
        assert!(
            format!("{error:#}").contains("incompatible Berlin fork"),
            "{error:#}"
        );

        runner
            .block_on(resolve_chain_spec_at(
                &moved_fork,
                &RollupArgs::default(),
                &data_dir,
                database_args.clone(),
                runner.runtime(),
                |_| Ok(ARBITRUM_ONE_NITRO_GENESIS_BLOCK - 1),
            ))
            .expect("the moved fork is compatible at the unwind target");

        let error = start_with_moved_fork();
        assert!(
            format!("{error:#}").contains("incompatible Berlin fork"),
            "{error:#}"
        );
    }

    fn test_chain_info() -> &'static str {
        static CHAIN_INFO: LazyLock<String> =
            LazyLock::new(|| classic_chain_info(412346, 1337, 1).to_string());
        &CHAIN_INFO
    }

    fn init_message(chain_info: &str) -> ParsedInitMessage {
        let chain_info: serde_json::Value =
            serde_json::from_str(chain_info).expect("parse chain-info");
        let chain_config = &chain_info["chain-config"];
        ParsedInitMessage {
            chain_id: U256::from(chain_config["chainId"].as_u64().expect("chain id")),
            initial_l1_base_fee: U256::ZERO,
            serialized_chain_config: serde_json::to_vec(chain_config)
                .expect("serialize chain config"),
        }
    }

    fn write_export(dir: &Path) -> PathBuf {
        std::fs::create_dir_all(dir).expect("create export directory");
        let index = dir.join("index.json");
        std::fs::write(
            &index,
            serde_json::to_vec(&json!({
                "NextBlockNumber": ARBITRUM_ONE_NITRO_GENESIS_BLOCK,
                "AddressTableContentsPath": "addresses.json",
                "RetryableDataPath": "retryables.json",
                "AccountsPath": "accounts.json"
            }))
            .expect("serialize index"),
        )
        .expect("write index");
        std::fs::write(dir.join("addresses.json"), b"").expect("write address table");
        std::fs::write(dir.join("retryables.json"), b"").expect("write retryables");
        let accounts = [
            json!({
                "Addr": EXPORTED_ACCOUNT,
                "Nonce": 1,
                "Balance": "7",
                "ContractInfo": null
            }),
            json!({
                "Addr": EXPORTED_CONTRACT,
                "Nonce": 1,
                "Balance": "42",
                "ContractInfo": {
                    "Code": "AQID",
                    "ContractStorage": { B256::repeat_byte(0x22).to_string(): B256::repeat_byte(0x33) }
                }
            }),
        ]
        .iter()
        .map(|account| serde_json::to_string(account).expect("serialize account"))
        .collect::<Vec<_>>()
        .join("\n");
        std::fs::write(dir.join("accounts.json"), accounts).expect("write accounts");
        index
    }

    fn expected_state_root(chain_spec: &ArbChainSpec, index: &Path) -> B256 {
        let import = ClassicImport::prepare(
            chain_spec,
            index,
            0x630f70f6,
            init_message(test_chain_info()),
        )
        .expect("prepare Classic import");
        let mut alloc = BTreeMap::new();
        import
            .read_accounts(|address, account| {
                alloc.insert(address, account);
                Ok(())
            })
            .expect("read Classic accounts");
        state_root_ref_unhashed(&alloc)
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
        for segment in [PruneSegment::AccountHistory, PruneSegment::StorageHistory] {
            assert_eq!(
                provider
                    .get_prune_checkpoint(segment)
                    .unwrap()
                    .and_then(|checkpoint| checkpoint.block_number),
                Some(1),
                "{segment:?} history must be sealed at the import block"
            );
        }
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
        let init = runner
            .block_on(ClassicImport::read_init_message(
                &chain_spec,
                &parent_chain_url,
            ))
            .expect("read the Initialize message");
        let import = ClassicImport::prepare(&chain_spec, &state_import_file, 0x630f70f6, init)
            .expect("prepare Classic import");
        assert_eq!(import.next_block_number, ARBITRUM_ONE_NITRO_GENESIS_BLOCK);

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
        assert_eq!(header.hash_slow(), ARBITRUM_ONE_CLASSIC_IMPORT_BLOCK_HASH);
    }
}
