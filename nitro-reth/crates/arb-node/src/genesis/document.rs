// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
use std::{path::Path, sync::Arc};

use alloy_genesis::{ChainConfig, Genesis};
use alloy_primitives::U256;
use eyre::{WrapErr, ensure, eyre};
use serde::{Deserialize, Serialize, Serializer, ser::Error as _};

use super::ArbOSInit;
use crate::chainspec::{ArbChainSpec, ArbitrumChainConfig};

#[derive(Debug, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct NitroGenesis {
    config: Option<ChainConfig>,
    #[serde(flatten)]
    genesis: Genesis,
    serialized_chain_config: String,
    #[serde(rename = "arbOSInit")]
    arbos_init: GenesisArbOSInit,
}

#[derive(Debug, Deserialize, Serialize)]
#[serde(rename_all = "camelCase")]
struct GenesisArbOSInit {
    initial_l1_base_fee: U256,
    #[serde(default)]
    native_token_supply_management_enabled: bool,
    #[serde(default)]
    transaction_filtering_enabled: bool,
}

impl NitroGenesis {
    pub fn new(
        genesis: Genesis,
        serialized_chain_config: String,
        initial_l1_base_fee: U256,
    ) -> Self {
        Self {
            config: None,
            genesis,
            serialized_chain_config,
            arbos_init: GenesisArbOSInit {
                initial_l1_base_fee,
                native_token_supply_management_enabled: false,
                transaction_filtering_enabled: false,
            },
        }
    }

    pub fn with_arbos_init(mut self, arbos_init: ArbOSInit) -> Self {
        self.arbos_init.native_token_supply_management_enabled =
            arbos_init.native_token_supply_management_enabled;
        self.arbos_init.transaction_filtering_enabled = arbos_init.transaction_filtering_enabled;
        self
    }
}

impl Serialize for NitroGenesis {
    fn serialize<S>(&self, serializer: S) -> Result<S::Ok, S::Error>
    where
        S: Serializer,
    {
        let mut genesis = serde_json::to_value(&self.genesis).map_err(S::Error::custom)?;
        let object = genesis
            .as_object_mut()
            .ok_or_else(|| S::Error::custom("genesis must serialize as an object"))?;
        object.remove("config");
        if let Some(config) = &self.config {
            object.insert(
                "config".into(),
                serde_json::to_value(config).map_err(S::Error::custom)?,
            );
        }
        object.insert(
            "serializedChainConfig".into(),
            self.serialized_chain_config.clone().into(),
        );
        object.insert(
            "arbOSInit".into(),
            serde_json::to_value(&self.arbos_init).map_err(S::Error::custom)?,
        );
        genesis.serialize(serializer)
    }
}

pub(super) fn resolve_chain_spec_from_genesis_file(
    chain_spec: &ArbChainSpec,
    genesis_path: &Path,
) -> eyre::Result<Arc<ArbChainSpec>> {
    let raw = std::fs::read_to_string(genesis_path)
        .map_err(|err| eyre!("read genesis file {}: {err}", genesis_path.display()))?;
    let genesis = serde_json::from_str(&raw)
        .map_err(|err| eyre!("parse genesis JSON {}: {err}", genesis_path.display()))?;
    chain_spec_from_nitro_genesis(chain_spec.chain_config().clone(), genesis)
        .wrap_err_with(|| format!("construct genesis from {}", genesis_path.display()))
}

pub(crate) fn chain_spec_from_nitro_genesis(
    chain_config: ChainConfig,
    nitro_genesis: NitroGenesis,
) -> eyre::Result<Arc<ArbChainSpec>> {
    let NitroGenesis {
        config,
        mut genesis,
        serialized_chain_config,
        arbos_init,
    } = nitro_genesis;
    ensure!(
        config.is_none(),
        "`config` field is deprecated and not supported; use `serializedChainConfig` instead"
    );
    ensure!(
        !serialized_chain_config.is_empty(),
        "serializedChainConfig is empty"
    );

    let serialized_config: ChainConfig = serde_json::from_str(&serialized_chain_config)
        .map_err(|err| eyre!("invalid serializedChainConfig: {err}"))?;
    ensure!(
        chain_config.chain_id == serialized_config.chain_id,
        "chain-info chain id {} does not match serializedChainConfig chain id {}",
        chain_config.chain_id,
        serialized_config.chain_id
    );
    ArbitrumChainConfig::from_chain_config(&chain_config)?;
    ArbitrumChainConfig::from_chain_config(&serialized_config)?;
    ensure!(
        chain_config == serialized_config,
        "chain-info config does not match serializedChainConfig"
    );

    genesis.config = chain_config;
    ArbChainSpec::from_nitro_genesis(
        genesis,
        serialized_chain_config.into_bytes(),
        arbos_init.initial_l1_base_fee,
        ArbOSInit {
            native_token_supply_management_enabled: arbos_init
                .native_token_supply_management_enabled,
            transaction_filtering_enabled: arbos_init.transaction_filtering_enabled,
        },
    )
    .map(Arc::new)
}
