// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

//! Built-in chain configs for known chains, for when ArbOS state does not store one.

use alloy_genesis::ChainConfig;
use serde::Deserialize;

const DEFAULT_CHAINS_INFO: &str =
    include_str!("../../../../cmd/chaininfo/arbitrum_chain_info.json");

#[derive(Deserialize)]
struct ChainInfo {
    #[serde(rename = "chain-config")]
    chain_config: ChainConfig,
}

/// The built-in config for `chain_id`, if there is one. Its `GenesisBlockNum` is
/// replaced by `genesis_block_num`, the value read from ArbOS state.
pub fn default_chain_config(chain_id: u64, genesis_block_num: u64) -> Option<ChainConfig> {
    let chains: Vec<ChainInfo> =
        serde_json::from_str(DEFAULT_CHAINS_INFO).expect("the compiled-in chain info parses");
    let mut config = chains
        .into_iter()
        .map(|chain| chain.chain_config)
        .find(|config| config.chain_id == chain_id)?;
    set_genesis_block_num(&mut config, genesis_block_num);
    Some(config)
}

fn set_genesis_block_num(config: &mut ChainConfig, genesis_block_num: u64) {
    config
        .extra_fields
        .get_mut("arbitrum")
        .and_then(serde_json::Value::as_object_mut)
        .expect("every built-in config has arbitrum settings")
        .insert("GenesisBlockNum".into(), genesis_block_num.into());
}

#[cfg(test)]
mod tests {
    use arb_chainspec::{ARBITRUM_ONE_CHAIN_ID, ArbitrumChainConfig};

    use super::*;

    #[test]
    fn overrides_genesis_block_num() {
        let config = default_chain_config(ARBITRUM_ONE_CHAIN_ID, 7).expect("arb1 is built in");
        assert_eq!(config.chain_id, ARBITRUM_ONE_CHAIN_ID);
        let arbitrum = ArbitrumChainConfig::from_chain_config(&config).expect("arbitrum settings");
        assert_eq!(arbitrum.genesis_block_num, 7);
    }

    #[test]
    fn unknown_chain_is_none() {
        assert_eq!(default_chain_config(1, 0), None);
    }

    #[test]
    fn built_in_configs_are_valid() {
        let chains: Vec<ChainInfo> =
            serde_json::from_str(DEFAULT_CHAINS_INFO).expect("the compiled-in chain info parses");
        for chain in chains {
            ArbitrumChainConfig::from_chain_config(&chain.chain_config)
                .unwrap_or_else(|err| panic!("chain {}: {err}", chain.chain_config.chain_id));
        }
    }
}
