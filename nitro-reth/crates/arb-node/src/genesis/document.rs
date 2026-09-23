use std::sync::Arc;

use alloy_genesis::{ChainConfig, Genesis};
use alloy_primitives::U256;
use eyre::{ensure, eyre};
use serde::Deserialize;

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

#[derive(Debug, Deserialize)]
#[serde(rename_all = "camelCase")]
struct GenesisArbOSInit {
    initial_l1_base_fee: U256,
    #[serde(default)]
    native_token_supply_management_enabled: bool,
    #[serde(default)]
    transaction_filtering_enabled: bool,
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
    let chain_arbitrum = ArbitrumChainConfig::from_chain_config(&chain_config)?;
    let serialized_arbitrum = ArbitrumChainConfig::from_chain_config(&serialized_config)?;
    ensure!(
        chain_arbitrum == serialized_arbitrum,
        "chain-info Arbitrum config does not match serializedChainConfig"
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
