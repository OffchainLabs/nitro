// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
//! Nitro genesis construction and ArbOS state initialization.

mod arbos;
mod classic;
mod database;
mod document;
mod parent_chain;

use std::{collections::BTreeMap, fmt, sync::Arc};

use ::arbos::{
    header::compute_arbos_mixhash,
    l2_pricing::{GETH_BLOCK_GAS_LIMIT, INITIAL_BASE_FEE_WEI},
    types::{DEFAULT_INITIAL_L1_BASE_FEE, ParsedInitMessage},
};
use alloy_consensus::Header;
use alloy_genesis::{ChainConfig, Genesis, GenesisAccount};
use alloy_primitives::{Address, B64, B256, Bytes, U256, address, utils::Unit};
use arb_chainspec::ArbitrumChainConfig;
pub use arbos::{
    ArbOSInit, DEFAULT_CHAIN_OWNER, INITIAL_ARBOS_VERSION, apply_cached_init,
    initialize_arbos_state, is_arbos_initialized,
};
pub use classic::{
    ClassicImport, classic_tip_genesis, classic_tip_genesis_from_chain_data,
    locate_classic_chain_data,
};
use database::{
    best_block_number, resolve_chain_spec_from_database, store_supplied_classic_chain_config,
};
pub use database::{chain_spec_for_classic_import, store_classic_chain_config};
pub use document::NitroGenesis;
pub(crate) use document::chain_spec_from_nitro_genesis;
use document::resolve_chain_spec_from_genesis_file;
use eyre::{WrapErr, ensure, eyre};
use parent_chain::resolve_chain_spec_from_parent_chain_initialize_message;
use reth_db::mdbx::DatabaseArguments;
use reth_node_core::dirs::{ChainPath, DataDirPath};
use reth_storage_api::BlockNumReader;
use reth_tasks::Runtime;
use revm::database::{EmptyDB, State, StateBuilder};
use revm_database::states::bundle_state::BundleRetention;

use crate::{
    args::RollupArgs,
    chainspec::{ArbChainSpec, ensure_chain_config_compatible},
};

const DEV_ACCOUNT: Address = address!("0x3f1Eae7D46d88F08fc2F8ed27FCb2AB183EB2d0E");
const DEV_ACCOUNT_BALANCE_ETHER: u64 = 1000;
const DEV_SERIALIZED_CHAIN_CONFIG: &str = r#"{"chainId":412346,"homesteadBlock":0,"daoForkSupport":true,"eip150Block":0,"eip155Block":0,"eip158Block":0,"byzantiumBlock":0,"constantinopleBlock":0,"petersburgBlock":0,"istanbulBlock":0,"muirGlacierBlock":0,"berlinBlock":0,"londonBlock":0,"depositContractAddress":"0x0000000000000000000000000000000000000000","clique":{"period":0,"epoch":0},"arbitrum":{"EnableArbOS":true,"AllowDebugPrecompiles":true,"DataAvailabilityCommittee":false,"InitialArbOSVersion":59,"InitialChainOwner":"0x0000000000000000000000000000000000000000","GenesisBlockNum":0}}"#;

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum GenesisSource {
    Database,
    GenesisFile,
    ChainSpec,
    ParentChain,
}

impl fmt::Display for GenesisSource {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.write_str(match self {
            Self::Database => "database",
            Self::GenesisFile => "genesis-file",
            Self::ChainSpec => "chain-spec",
            Self::ParentChain => "parent-chain",
        })
    }
}

#[derive(Debug)]
pub struct ChainSpecResolution {
    pub chain_spec: Arc<ArbChainSpec>,
    pub source: GenesisSource,
    pub ignored_genesis_file: bool,
}

fn validate_initialization_sources(
    chain_spec: &ArbChainSpec,
    rollup_args: &RollupArgs,
) -> eyre::Result<()> {
    ensure!(
        rollup_args.genesis.is_none() || chain_spec.is_pending(),
        "--genesis can only be used with chain-info that has no embedded genesis"
    );
    Ok(())
}

pub async fn resolve_chain_spec(
    chain_spec: &Arc<ArbChainSpec>,
    rollup_args: &RollupArgs,
    data_dir: &ChainPath<DataDirPath>,
    database_args: DatabaseArguments,
    runtime: Runtime,
) -> eyre::Result<ChainSpecResolution> {
    let resolution = resolve_chain_spec_at(
        chain_spec,
        rollup_args,
        data_dir,
        database_args.clone(),
        runtime,
        best_block_number,
    )
    .await?;
    store_supplied_classic_chain_config(chain_spec, data_dir, database_args)?;
    Ok(resolution)
}

pub async fn resolve_chain_spec_at(
    chain_spec: &Arc<ArbChainSpec>,
    rollup_args: &RollupArgs,
    data_dir: &ChainPath<DataDirPath>,
    database_args: DatabaseArguments,
    runtime: Runtime,
    compatibility_block: impl FnOnce(&dyn BlockNumReader) -> eyre::Result<u64>,
) -> eyre::Result<ChainSpecResolution> {
    validate_initialization_sources(chain_spec, rollup_args)?;

    if let Some(resolved) = resolve_chain_spec_from_database(
        chain_spec,
        data_dir,
        database_args,
        runtime,
        compatibility_block,
    )
    .wrap_err_with(|| {
        format!(
            "resolve genesis from database at {}",
            data_dir.db().display()
        )
    })? && chain_spec.is_pending()
    {
        return Ok(ChainSpecResolution {
            chain_spec: resolved,
            source: GenesisSource::Database,
            ignored_genesis_file: rollup_args.genesis.is_some(),
        });
    }

    if let Some(genesis_path) = &rollup_args.genesis {
        return Ok(ChainSpecResolution {
            chain_spec: resolve_chain_spec_from_genesis_file(chain_spec, genesis_path)?,
            source: GenesisSource::GenesisFile,
            ignored_genesis_file: false,
        });
    }

    if !chain_spec.is_pending() {
        return Ok(ChainSpecResolution {
            chain_spec: Arc::clone(chain_spec),
            source: GenesisSource::ChainSpec,
            ignored_genesis_file: false,
        });
    }

    Ok(ChainSpecResolution {
        chain_spec: resolve_chain_spec_from_parent_chain_initialize_message(
            chain_spec,
            rollup_args.parent_chain_url.as_deref(),
        )
        .await?,
        source: GenesisSource::ParentChain,
        ignored_genesis_file: false,
    })
}

fn chain_spec_from_init_message(
    chain_config: ChainConfig,
    mut genesis: Genesis,
    init_message: ParsedInitMessage,
    arbos_init: ArbOSInit,
) -> eyre::Result<Arc<ArbChainSpec>> {
    ensure!(
        !init_message.serialized_chain_config.is_empty(),
        "serializedChainConfig is empty"
    );
    let serialized_config: ChainConfig =
        serde_json::from_slice(&init_message.serialized_chain_config)
            .map_err(|err| eyre!("invalid serializedChainConfig: {err}"))?;
    ensure!(
        chain_config.chain_id == serialized_config.chain_id,
        "--chain id {} does not match initialization chain id {}",
        chain_config.chain_id,
        serialized_config.chain_id
    );
    ensure!(
        init_message.chain_id == U256::from(serialized_config.chain_id),
        "initialization message chain id {} does not match serializedChainConfig chain id {}",
        init_message.chain_id,
        serialized_config.chain_id
    );
    let chain_arbitrum = ArbitrumChainConfig::from_chain_config(&chain_config)
        .map_err(|err| eyre!("invalid --chain Arbitrum config: {err}"))?;
    let genesis_arbitrum = ArbitrumChainConfig::from_chain_config(&serialized_config)
        .map_err(|err| eyre!("invalid initialization Arbitrum config: {err}"))?;
    ensure!(
        chain_arbitrum.initial_arbos_version == genesis_arbitrum.initial_arbos_version,
        "--chain ArbOS version {} does not match initialization ArbOS version {}",
        chain_arbitrum.initial_arbos_version,
        genesis_arbitrum.initial_arbos_version
    );
    ensure_chain_config_compatible(&serialized_config, &chain_config, 0, 0)
        .wrap_err("--chain config is incompatible with initialization serializedChainConfig")?;

    genesis.config = chain_config;
    ArbChainSpec::from_nitro_genesis(
        genesis,
        init_message.serialized_chain_config,
        init_message.initial_l1_base_fee,
        arbos_init,
    )
    .map(Arc::new)
}

pub(crate) fn dev_chain_spec(chain_config: ChainConfig) -> eyre::Result<Arc<ArbChainSpec>> {
    let genesis = Genesis::default().extend_accounts([(
        DEV_ACCOUNT,
        GenesisAccount::default()
            .with_balance(Unit::ETHER.wei() * U256::from(DEV_ACCOUNT_BALANCE_ETHER)),
    )]);
    let init_message = ParsedInitMessage {
        chain_id: U256::from(chain_config.chain_id),
        initial_l1_base_fee: U256::from(DEFAULT_INITIAL_L1_BASE_FEE),
        serialized_chain_config: DEV_SERIALIZED_CHAIN_CONFIG.as_bytes().to_vec(),
    };
    chain_spec_from_init_message(
        chain_config,
        genesis,
        init_message,
        ArbOSInit {
            additional_chain_owner: Some(DEV_ACCOUNT),
            ..Default::default()
        },
    )
}

pub fn classic_import_header(
    parent_hash: B256,
    number: u64,
    timestamp: u64,
    state_root: B256,
    arbos_version: u64,
) -> Header {
    Header {
        parent_hash,
        state_root,
        number,
        timestamp,
        ..nitro_genesis_header(arbos_version)
    }
}

fn nitro_genesis_header(arbos_version: u64) -> Header {
    Header {
        difficulty: U256::from(1),
        gas_limit: GETH_BLOCK_GAS_LIMIT,
        extra_data: Bytes::from_static(&[0; 32]),
        mix_hash: compute_arbos_mixhash(0, 0, arbos_version, false),
        nonce: B64::from(1u64.to_be_bytes()),
        base_fee_per_gas: Some(INITIAL_BASE_FEE_WEI),
        ..Default::default()
    }
}

pub(crate) fn build_genesis(
    mut genesis: Genesis,
    arbitrum: &ArbitrumChainConfig,
    serialized_chain_config: Vec<u8>,
    initial_l1_base_fee: U256,
    arbos_init: ArbOSInit,
) -> eyre::Result<Genesis> {
    ensure!(
        !serialized_chain_config.is_empty(),
        "serialized chain config is empty"
    );
    let chain_id = genesis.config.chain_id;
    ensure!(chain_id != 0, "arbitrum chain id must be greater than zero");
    ensure!(
        arbitrum.genesis_block_num == 0,
        "fresh genesis construction requires arbitrum GenesisBlockNum to be zero, got {}",
        arbitrum.genesis_block_num
    );
    let supplied_alloc = std::mem::take(&mut genesis.alloc);

    // Initialize ArbOS state.
    let mut state: State<EmptyDB> = StateBuilder::new().with_bundle_update().build();
    initialize_arbos_state(
        &mut state,
        &ParsedInitMessage {
            chain_id: U256::from(chain_id),
            initial_l1_base_fee,
            serialized_chain_config,
        },
        chain_id,
        arbitrum.genesis_block_num,
        arbitrum.initial_arbos_version,
        arbitrum.initial_chain_owner,
        arbos_init,
    )
    .map_err(|err| eyre!("initialize_arbos_state: {err}"))?;

    state.merge_transitions(BundleRetention::PlainState);
    // Convert generated accounts.
    genesis.alloc.extend(bundle_to_alloc(&state.take_bundle()));

    // Apply supplied accounts over generated ArbOS state.
    for (address, mut supplied) in supplied_alloc {
        let Some(generated) = genesis.alloc.remove(&address) else {
            genesis.alloc.insert(address, supplied);
            continue;
        };

        let mut storage = generated.storage.unwrap_or_default();
        storage.extend(supplied.storage.take().into_iter().flatten());
        supplied.storage = (!storage.is_empty()).then_some(storage);

        genesis.alloc.insert(address, supplied);
    }

    // Set canonical header fields.
    let header = nitro_genesis_header(arbitrum.initial_arbos_version);
    Ok(Genesis {
        nonce: header.nonce.into(),
        extra_data: header.extra_data,
        mix_hash: header.mix_hash,
        difficulty: header.difficulty,
        gas_limit: header.gas_limit,
        base_fee_per_gas: header.base_fee_per_gas.map(u128::from),
        coinbase: header.beneficiary,
        ..genesis
    })
}

fn bundle_to_alloc(
    bundle: &revm_database::states::bundle_state::BundleState,
) -> BTreeMap<Address, GenesisAccount> {
    let mut alloc = BTreeMap::new();
    for (address, account) in &bundle.state {
        let Some(info) = &account.info else {
            continue;
        };
        let storage = account
            .storage
            .iter()
            .filter(|(_, value)| !value.present_value.is_zero())
            .map(|(slot, value)| {
                (
                    B256::from(slot.to_be_bytes::<32>()),
                    B256::from(value.present_value.to_be_bytes::<32>()),
                )
            })
            .collect::<BTreeMap<_, _>>();
        alloc.insert(
            *address,
            GenesisAccount {
                balance: info.balance,
                nonce: Some(info.nonce),
                code: info
                    .code
                    .as_ref()
                    .filter(|code| !code.original_bytes().is_empty())
                    .map(|code| code.original_bytes()),
                storage: (!storage.is_empty()).then_some(storage),
                private_key: None,
            },
        );
    }
    alloc
}

#[cfg(test)]
mod tests {
    use std::str::FromStr;

    use alloy_genesis::GenesisAccount;
    use arb_chainspec::ARBITRUM_ONE_NITRO_GENESIS_BLOCK;
    use arb_storage::ARBOS_STATE_ADDRESS;
    use reth_chainspec::ChainSpec;
    use serde_json::json;

    use super::*;

    #[test]
    fn classic_import_header_matches_arbitrum_one_transition() {
        let header = classic_import_header(
            B256::from_str("0xa903d86321a537beab1a892c387c3198a6dd75dbd4a68346b04642770d20d8fe")
                .unwrap(),
            ARBITRUM_ONE_NITRO_GENESIS_BLOCK,
            0x630f70f6,
            B256::from_str("0x7f2bfc4481d02bfcfc606ebb949384ef78d03a0f30a2dc9cccd652eb80926ae1")
                .unwrap(),
            6,
        );
        assert_eq!(
            header.hash_slow(),
            B256::from_str("0x7d237dd685b96381544e223f8906e35645d63b89c19983f2246db48568c07986")
                .unwrap()
        );
    }

    fn serialized_chain_config(genesis_block_num: u64) -> String {
        json!({
            "chainId": 421614,
            "arbitrum": {
                "EnableArbOS": true,
                "InitialArbOSVersion": 32,
                "InitialChainOwner": Address::ZERO,
                "GenesisBlockNum": genesis_block_num
            }
        })
        .to_string()
    }

    fn genesis(serialized_chain_config: &str) -> Genesis {
        Genesis {
            config: serde_json::from_str(serialized_chain_config).expect("parse chain config"),
            ..Default::default()
        }
    }

    fn arbitrum(serialized_chain_config: &str) -> eyre::Result<ArbitrumChainConfig> {
        Ok(ArbitrumChainConfig::from_chain_config(
            &genesis(serialized_chain_config).config,
        )?)
    }

    fn build(
        serialized_chain_config: String,
        initial_l1_base_fee: u64,
        arbos_init: ArbOSInit,
    ) -> eyre::Result<Genesis> {
        build_genesis(
            genesis(&serialized_chain_config),
            &arbitrum(&serialized_chain_config)?,
            serialized_chain_config.into_bytes(),
            U256::from(initial_l1_base_fee),
            arbos_init,
        )
    }

    #[test]
    fn builds_canonical_nitro_genesis() {
        let serialized_chain_config = serialized_chain_config(0);
        let genesis = build_genesis(
            Genesis {
                nonce: u64::MAX,
                extra_data: Bytes::from_static(&[0x12, 0x34]),
                mix_hash: B256::repeat_byte(0x11),
                difficulty: U256::from(0x99),
                gas_limit: 2,
                base_fee_per_gas: Some(2),
                coinbase: Address::repeat_byte(0x22),
                ..genesis(&serialized_chain_config)
            },
            &arbitrum(&serialized_chain_config).expect("Arbitrum config"),
            serialized_chain_config.into_bytes(),
            U256::from(1),
            ArbOSInit::default(),
        )
        .expect("build genesis");
        let chain_spec = ChainSpec::from_genesis(genesis.clone());
        let expected_mix_hash = compute_arbos_mixhash(0, 0, 32, false);

        assert_eq!(genesis.config.chain_id, 421614);
        assert_eq!(genesis.nonce, 1);
        assert_eq!(genesis.extra_data, Bytes::from_static(&[0; 32]));
        assert_eq!(genesis.mix_hash, expected_mix_hash);
        assert_eq!(genesis.difficulty, U256::from(1));
        assert_eq!(genesis.gas_limit, GETH_BLOCK_GAS_LIMIT);
        assert_eq!(
            genesis.base_fee_per_gas,
            Some(u128::from(INITIAL_BASE_FEE_WEI))
        );
        assert_eq!(genesis.coinbase, Address::ZERO);
        assert!(!genesis.alloc.is_empty());
        assert_eq!(chain_spec.genesis_header().mix_hash, expected_mix_hash);
        assert_ne!(chain_spec.genesis_header().state_root, B256::ZERO);
    }

    #[test]
    fn consumes_initial_l1_base_fee() {
        let build = |initial_l1_base_fee| {
            build(
                serialized_chain_config(0),
                initial_l1_base_fee,
                ArbOSInit::default(),
            )
            .expect("build genesis")
        };

        let first = ChainSpec::from_genesis(build(1));
        let second = ChainSpec::from_genesis(build(2));
        assert_ne!(
            first.genesis_header().state_root,
            second.genesis_header().state_root
        );
    }

    #[test]
    fn consumes_arbos_init_flags() {
        let build = |native_token_supply_management_enabled| {
            build(
                serialized_chain_config(0),
                1,
                ArbOSInit {
                    native_token_supply_management_enabled,
                    ..Default::default()
                },
            )
            .expect("build genesis")
        };

        let disabled = ChainSpec::from_genesis(build(false));
        let enabled = ChainSpec::from_genesis(build(true));
        assert_ne!(
            disabled.genesis_header().state_root,
            enabled.genesis_header().state_root
        );
    }

    #[test]
    fn preserves_serialized_chain_config_bytes() {
        let compact = serialized_chain_config(0);
        let spaced = compact.replace(',', ", ");
        let build = |serialized_chain_config| {
            build(serialized_chain_config, 1, ArbOSInit::default()).expect("build genesis")
        };

        let compact = ChainSpec::from_genesis(build(compact));
        let spaced = ChainSpec::from_genesis(build(spaced));
        assert_ne!(
            compact.genesis_header().state_root,
            spaced.genesis_header().state_root
        );
    }

    #[test]
    fn supplied_alloc_overlays_generated_accounts() {
        let precompile = alloy_primitives::address!("0000000000000000000000000000000000000064");
        let overridden_precompile =
            alloy_primitives::address!("0000000000000000000000000000000000000065");
        let precompile_slot = B256::repeat_byte(0xff);
        let value = B256::repeat_byte(0x11);
        let private_key = B256::repeat_byte(0x22);
        let serialized_chain_config = serialized_chain_config(0);
        let generated = build(serialized_chain_config.clone(), 1, ArbOSInit::default())
            .expect("build generated genesis");
        let generated_slot = *generated
            .alloc
            .get(&ARBOS_STATE_ADDRESS)
            .and_then(|account| account.storage.as_ref())
            .and_then(|storage| storage.keys().next())
            .expect("generated ArbOS storage");
        let mut genesis = genesis(&serialized_chain_config);
        genesis.alloc.insert(
            ARBOS_STATE_ADDRESS,
            GenesisAccount {
                balance: U256::from(123),
                nonce: None,
                code: None,
                storage: Some(BTreeMap::from([(generated_slot, value)])),
                private_key: Some(private_key),
            },
        );
        genesis.alloc.insert(
            precompile,
            GenesisAccount {
                balance: U256::ZERO,
                nonce: None,
                code: None,
                storage: Some(BTreeMap::from([(precompile_slot, value)])),
                private_key: None,
            },
        );
        genesis.alloc.insert(
            overridden_precompile,
            GenesisAccount {
                balance: U256::from(456),
                nonce: Some(7),
                code: Some(Bytes::from_static(&[0xaa])),
                storage: None,
                private_key: None,
            },
        );
        let genesis = build_genesis(
            genesis,
            &arbitrum(&serialized_chain_config).expect("Arbitrum config"),
            serialized_chain_config.into_bytes(),
            U256::ZERO,
            ArbOSInit::default(),
        )
        .expect("build genesis");
        let account = genesis
            .alloc
            .get(&ARBOS_STATE_ADDRESS)
            .expect("ArbOS state account");

        assert_eq!(account.balance, U256::from(123));
        assert_eq!(account.nonce, None);
        assert_eq!(account.code, None);
        assert_eq!(account.private_key, Some(private_key));
        assert_eq!(
            account.storage.as_ref().unwrap().get(&generated_slot),
            Some(&value)
        );
        assert!(account.storage.as_ref().unwrap().len() > 1);

        let account = genesis.alloc.get(&precompile).expect("ArbOS precompile");
        assert_eq!(account.nonce, None);
        assert_eq!(account.code, None);
        assert_eq!(
            account.storage.as_ref().unwrap().get(&precompile_slot),
            Some(&value)
        );

        let account = genesis
            .alloc
            .get(&overridden_precompile)
            .expect("overridden ArbOS precompile");
        assert_eq!(account.balance, U256::from(456));
        assert_eq!(account.nonce, Some(7));
        assert_eq!(account.code, Some(Bytes::from_static(&[0xaa])));
    }

    #[test]
    fn rejects_empty_serialized_chain_config() {
        let serialized_chain_config = serialized_chain_config(0);
        let error = build_genesis(
            genesis(&serialized_chain_config),
            &arbitrum(&serialized_chain_config).expect("Arbitrum config"),
            Vec::new(),
            U256::ZERO,
            ArbOSInit::default(),
        )
        .expect_err("empty serialized chain config must be rejected");
        assert_eq!(error.to_string(), "serialized chain config is empty");
    }

    #[test]
    fn rejects_nonzero_genesis_block_number() {
        let error = build(serialized_chain_config(1), 1, ArbOSInit::default())
            .expect_err("nonzero genesis block number must be rejected");
        assert!(error.to_string().contains("GenesisBlockNum to be zero"));
    }

    #[test]
    fn rejects_zero_chain_id() {
        let serialized_chain_config = json!({
            "chainId": 0,
            "arbitrum": {
                "EnableArbOS": true,
                "InitialArbOSVersion": 32,
                "InitialChainOwner": Address::ZERO
            }
        })
        .to_string();
        let error = build(serialized_chain_config, 1, ArbOSInit::default())
            .expect_err("zero chain id must be rejected");
        assert_eq!(
            error.to_string(),
            "arbitrum chain id must be greater than zero"
        );
    }

    #[test]
    fn resolves_pending_chain_info_from_genesis_file() {
        let serialized_chain_config = serialized_chain_config(0);
        let pending =
            ArbChainSpec::pending(genesis(&serialized_chain_config).config, Default::default())
                .expect("pending chain spec");
        let path = std::env::temp_dir().join(format!(
            "arb-node-genesis-{}-{}.json",
            std::process::id(),
            line!()
        ));
        let document =
            NitroGenesis::new(Genesis::default(), serialized_chain_config, U256::from(1));
        std::fs::write(
            &path,
            serde_json::to_vec(&document).expect("serialize genesis"),
        )
        .expect("write genesis");

        let resolved =
            resolve_chain_spec_from_genesis_file(&pending, &path).expect("resolve genesis file");
        std::fs::remove_file(path).expect("remove genesis");

        assert!(!resolved.is_pending());
        assert_eq!(resolved.chain(), 421614);
    }

    #[test]
    fn validates_explicit_genesis_source() {
        let serialized_chain_config = serialized_chain_config(0);
        let resolved = ArbChainSpec::from_nitro_genesis(
            genesis(&serialized_chain_config),
            serialized_chain_config.into_bytes(),
            U256::from(1),
            ArbOSInit::default(),
        )
        .expect("resolved chain spec");
        let error = validate_initialization_sources(
            &resolved,
            &RollupArgs {
                genesis: Some("genesis.json".into()),
                ..Default::default()
            },
        )
        .expect_err("resolved chain spec must reject external genesis");
        assert!(
            error
                .to_string()
                .contains("can only be used with chain-info")
        );

        let pending = ArbChainSpec::pending(resolved.chain_config().clone(), Default::default())
            .expect("pending spec");
        validate_initialization_sources(&pending, &RollupArgs::default())
            .expect("parent-chain resolution is the default for pending chain-info");
    }

    #[test]
    fn accepts_parent_chain_url_with_any_chain_info() {
        let serialized_chain_config = serialized_chain_config(0);
        let pending =
            ArbChainSpec::pending(genesis(&serialized_chain_config).config, Default::default())
                .expect("pending spec");
        validate_initialization_sources(
            &pending,
            &RollupArgs {
                genesis: Some("genesis.json".into()),
                parent_chain_url: Some("http://localhost:8545".into()),
                ..Default::default()
            },
        )
        .expect("parent-chain URL can accompany a genesis file");

        let resolved = ArbChainSpec::from_nitro_genesis(
            genesis(&serialized_chain_config),
            serialized_chain_config.into_bytes(),
            U256::from(1),
            ArbOSInit::default(),
        )
        .expect("resolved chain spec");
        validate_initialization_sources(
            &resolved,
            &RollupArgs {
                parent_chain_url: Some("http://localhost:8545".into()),
                ..Default::default()
            },
        )
        .expect("parent-chain URL can accompany resolved chain-info");
    }

    #[test]
    fn requires_arbitrum_initialization_fields() {
        for (arbitrum, expected) in [
            (
                json!({
                    "EnableArbOS": true,
                    "InitialChainOwner": Address::ZERO
                }),
                "missing field `InitialArbOSVersion`",
            ),
            (
                json!({
                    "EnableArbOS": true,
                    "InitialArbOSVersion": 32
                }),
                "missing field `InitialChainOwner`",
            ),
            (
                json!({
                    "EnableArbOS": false,
                    "InitialArbOSVersion": 32,
                    "InitialChainOwner": Address::ZERO
                }),
                "EnableArbOS must be true",
            ),
            (
                json!({
                    "EnableArbOS": true,
                    "InitialArbOSVersion": 0,
                    "InitialChainOwner": Address::ZERO
                }),
                "InitialArbOSVersion must be greater than zero",
            ),
        ] {
            let serialized_chain_config = json!({
                "chainId": 421614,
                "arbitrum": arbitrum
            })
            .to_string();
            let error = build(serialized_chain_config, 1, ArbOSInit::default())
                .expect_err("invalid Arbitrum settings must be rejected");
            assert!(
                error.to_string().contains(expected),
                "expected {expected:?} in error: {error}"
            );
        }
    }
}
