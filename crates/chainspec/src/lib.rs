// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
//! Arbitrum chain specification and ArbOS version constants.
//!
//! Defines the ArbOS version progression, hardfork timestamps, and the
//! [`ArbitrumChainSpec`] trait for version-gated EVM spec selection.

use alloy_genesis::ChainConfig;
use alloy_primitives::Address;
use reth_chainspec::ChainSpec;
pub use reth_chainspec::EthChainSpec;
use revm::primitives::{eip170::MAX_CODE_SIZE, hardfork::SpecId};
use serde::Deserialize;
use thiserror::Error;
use tracing::warn;

pub const ARBITRUM_ONE_CHAIN_ID: u64 = 42161;
pub const ARBITRUM_SEPOLIA_CHAIN_ID: u64 = 421614;
pub const ARBITRUM_ONE_NITRO_GENESIS_BLOCK: u64 = 22_207_817;

pub const ARBITRUM_SEPOLIA_SHANGHAI_TIMESTAMP: u64 = 1_706_634_000;
pub const ARBITRUM_SEPOLIA_CANCUN_TIMESTAMP: u64 = 1_709_229_600;
pub const ARBITRUM_SEPOLIA_PRAGUE_TIMESTAMP: u64 = 1_746_543_285;

/// ArbOS version constants.
///
/// These map to EVM spec upgrades gated by the ArbOS version
/// stored in the block header's mix_hash.
pub mod arbos_version {
    pub const ARBOS_VERSION_2: u64 = 2;
    pub const ARBOS_VERSION_3: u64 = 3;
    pub const ARBOS_VERSION_4: u64 = 4;
    pub const ARBOS_VERSION_5: u64 = 5;
    pub const ARBOS_VERSION_6: u64 = 6;
    pub const ARBOS_VERSION_7: u64 = 7;
    pub const ARBOS_VERSION_8: u64 = 8;
    pub const ARBOS_VERSION_9: u64 = 9;
    /// Legacy CollectTips encoding (pre-v10 mix_hash layout).
    pub const ARBOS_VERSION_COLLECT_TIPS_OLD: u64 = ARBOS_VERSION_9;
    pub const ARBOS_VERSION_10: u64 = 10;
    /// ArbOS version 11 — Shanghai EVM rules (PUSH0, etc.).
    pub const ARBOS_VERSION_11: u64 = 11;
    /// Gas for scheduled retry txs is subtracted from parent tx gas used.
    pub const ARBOS_VERSION_FIX_REDEEM_GAS: u64 = ARBOS_VERSION_11;
    /// ArbOS version 20 — Cancun EVM rules (transient storage, blob base fee).
    pub const ARBOS_VERSION_20: u64 = 20;
    /// ArbOS version 30 — Stylus support.
    pub const ARBOS_VERSION_30: u64 = 30;
    pub const ARBOS_VERSION_STYLUS: u64 = ARBOS_VERSION_30;
    /// ArbOS version 31 — Stylus fixes (return data cost check, etc.).
    pub const ARBOS_VERSION_31: u64 = 31;
    pub const ARBOS_VERSION_STYLUS_FIXES: u64 = ARBOS_VERSION_31;
    /// ArbOS version 32 — Stylus charging fixes.
    pub const ARBOS_VERSION_32: u64 = 32;
    pub const ARBOS_VERSION_STYLUS_CHARGING_FIXES: u64 = ARBOS_VERSION_32;
    /// ArbOS version 40 — Prague EVM rules.
    pub const ARBOS_VERSION_40: u64 = 40;
    pub const ARBOS_VERSION_STYLUS_LAST_CODE_CACHE_FIX: u64 = ARBOS_VERSION_40;
    pub const ARBOS_VERSION_41: u64 = 41;
    /// ArbOS version 50 — Dia upgrade.
    pub const ARBOS_VERSION_50: u64 = 50;
    pub const ARBOS_VERSION_DIA: u64 = ARBOS_VERSION_50;
    /// Maximum ArbOS version supported by this node.
    pub const MAX_ARBOS_VERSION_SUPPORTED: u64 = ARBOS_VERSION_61;
    /// ArbOS version 51 — multi-constraint fix.
    pub const ARBOS_VERSION_MULTI_CONSTRAINT_FIX: u64 = 51;
    pub const ARBOS_VERSION_51: u64 = 51;
    pub const ARBOS_VERSION_59: u64 = 59;
    /// ArbOS version 60 — multi-gas constraints + Stylus contract limit + transaction filtering.
    pub const ARBOS_VERSION_60: u64 = 60;
    pub const ARBOS_VERSION_STYLUS_CONTRACT_LIMIT: u64 = ARBOS_VERSION_60;
    pub const ARBOS_VERSION_TRANSACTION_FILTERING: u64 = ARBOS_VERSION_60;
    pub const ARBOS_VERSION_61: u64 = 61;
    /// ArbOS version 70 changes L1 batch pricing for the Glamsterdam fork.
    pub const ARBOS_VERSION_70: u64 = 70;
    pub const ARBOS_VERSION_AMSTERDAM: u64 = ARBOS_VERSION_70;
}

/// Trait for Arbitrum chain specifications.
///
/// Provides the chain ID and version-gated spec ID mapping
/// needed by the EVM configuration layer.
pub trait ArbitrumChainSpec {
    /// Returns the chain ID.
    fn chain_id(&self) -> u64;

    /// Maps a timestamp to the appropriate SpecId.
    fn spec_id_by_timestamp(&self, timestamp: u64) -> SpecId;

    /// Maps an ArbOS version to the appropriate SpecId.
    fn spec_id_by_arbos_version(&self, arbos_version: u64) -> SpecId;

    /// Largest contract code size from the chain config.
    fn code_size_limit(&self) -> usize;

    /// Largest contract init code size from the chain config.
    fn init_code_size_limit(&self) -> usize;
}

#[derive(Clone, Debug, Deserialize, PartialEq, Eq)]
#[serde(rename_all = "PascalCase")]
pub struct ArbitrumChainConfig {
    #[serde(rename = "EnableArbOS")]
    pub enable_arbos: bool,
    #[serde(rename = "InitialArbOSVersion")]
    pub initial_arbos_version: u64,
    pub initial_chain_owner: Address,
    #[serde(default)]
    pub genesis_block_num: u64,
    #[serde(default)]
    pub allow_debug_precompiles: bool,
    #[serde(default)]
    pub max_uncompressed_batch_size: u64,
    #[serde(default)]
    max_code_size: u64,
    #[serde(default)]
    max_init_code_size: u64,
}

#[derive(Debug, Error)]
pub enum ArbitrumChainConfigError {
    #[error("chain config has no arbitrum settings")]
    Missing,
    #[error("invalid arbitrum chain config: {0}")]
    Invalid(#[from] serde_json::Error),
    #[error("arbitrum EnableArbOS must be true")]
    ArbOsDisabled,
    #[error("arbitrum InitialArbOSVersion must be greater than zero")]
    ZeroInitialArbOsVersion,
}

impl ArbitrumChainConfig {
    pub fn from_chain_config(config: &ChainConfig) -> Result<Self, ArbitrumChainConfigError> {
        let config: Self = config
            .extra_fields
            .get_deserialized("arbitrum")
            .ok_or(ArbitrumChainConfigError::Missing)??;
        if !config.enable_arbos {
            return Err(ArbitrumChainConfigError::ArbOsDisabled);
        }
        if config.initial_arbos_version == 0 {
            return Err(ArbitrumChainConfigError::ZeroInitialArbOsVersion);
        }
        Ok(config)
    }

    pub fn code_size_limit(&self) -> usize {
        match self.max_code_size {
            0 => MAX_CODE_SIZE,
            size => size as usize,
        }
    }

    pub fn init_code_size_limit(&self) -> usize {
        match self.max_init_code_size {
            0 => 2 * self.code_size_limit(),
            size => size as usize,
        }
    }
}

/// Map ArbOS version to the appropriate SpecId.
pub fn spec_id_by_arbos_version(arbos_version: u64) -> SpecId {
    if arbos_version >= arbos_version::ARBOS_VERSION_50 {
        SpecId::OSAKA
    } else if arbos_version >= arbos_version::ARBOS_VERSION_40 {
        SpecId::PRAGUE
    } else if arbos_version >= arbos_version::ARBOS_VERSION_20 {
        SpecId::CANCUN
    } else if arbos_version >= arbos_version::ARBOS_VERSION_11 {
        SpecId::SHANGHAI
    } else {
        SpecId::MERGE
    }
}

/// Map timestamp to SpecId for Arbitrum Sepolia.
pub fn arbitrum_sepolia_spec_id_by_timestamp(timestamp: u64) -> SpecId {
    if timestamp >= ARBITRUM_SEPOLIA_PRAGUE_TIMESTAMP {
        SpecId::PRAGUE
    } else if timestamp >= ARBITRUM_SEPOLIA_CANCUN_TIMESTAMP {
        SpecId::CANCUN
    } else if timestamp >= ARBITRUM_SEPOLIA_SHANGHAI_TIMESTAMP {
        SpecId::SHANGHAI
    } else {
        SpecId::MERGE
    }
}

/// Blanket implementation for reth's `ChainSpec`.
impl ArbitrumChainSpec for ChainSpec {
    fn chain_id(&self) -> u64 {
        self.chain().id()
    }

    fn spec_id_by_timestamp(&self, timestamp: u64) -> SpecId {
        arbitrum_sepolia_spec_id_by_timestamp(timestamp)
    }

    fn spec_id_by_arbos_version(&self, arbos_version: u64) -> SpecId {
        spec_id_by_arbos_version(arbos_version)
    }

    fn code_size_limit(&self) -> usize {
        genesis_arbitrum_config(self).map_or(MAX_CODE_SIZE, |config| config.code_size_limit())
    }

    fn init_code_size_limit(&self) -> usize {
        genesis_arbitrum_config(self)
            .map_or(2 * MAX_CODE_SIZE, |config| config.init_code_size_limit())
    }
}

fn genesis_arbitrum_config(chain_spec: &ChainSpec) -> Option<ArbitrumChainConfig> {
    match ArbitrumChainConfig::from_chain_config(&chain_spec.genesis.config) {
        Ok(config) => Some(config),
        Err(ArbitrumChainConfigError::Missing) => None,
        Err(err) => {
            warn!(target: "arb::chainspec", %err, "ignoring the chain config's arbitrum settings");
            None
        }
    }
}

#[cfg(test)]
mod tests {
    use serde_json::json;

    use super::*;

    fn arbitrum_config(max_code_size: u64, max_init_code_size: u64) -> ArbitrumChainConfig {
        let mut chain_config = ChainConfig::default();
        chain_config.extra_fields.insert(
            "arbitrum".to_string(),
            json!({
                "EnableArbOS": true,
                "InitialArbOSVersion": 30,
                "InitialChainOwner": Address::ZERO,
                "MaxCodeSize": max_code_size,
                "MaxInitCodeSize": max_init_code_size,
            }),
        );
        ArbitrumChainConfig::from_chain_config(&chain_config).expect("arbitrum chain config")
    }

    #[test]
    fn contract_size_limits_follow_nitro_geth() {
        let configured = arbitrum_config(98_304, 100_000);
        assert_eq!(configured.code_size_limit(), 98_304);
        assert_eq!(configured.init_code_size_limit(), 100_000);

        let default_init_code = arbitrum_config(98_304, 0);
        assert_eq!(default_init_code.init_code_size_limit(), 196_608);

        let defaults = arbitrum_config(0, 0);
        assert_eq!(defaults.code_size_limit(), MAX_CODE_SIZE);
        assert_eq!(defaults.init_code_size_limit(), 2 * MAX_CODE_SIZE);
    }
}
