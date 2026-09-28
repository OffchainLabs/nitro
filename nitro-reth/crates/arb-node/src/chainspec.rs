// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
//! Chain spec parser that constructs Nitro genesis state for Arbitrum specs.

use std::{fmt::Display, ops::Deref, sync::Arc};

use alloy_consensus::Header;
use alloy_eips::{eip1559::BaseFeeParams, eip7840::BlobParams};
use alloy_evm::eth::spec::EthExecutorSpec;
use alloy_genesis::{ChainConfig, Genesis};
use alloy_primitives::{Address, B256, U256};
use arb_chainspec::ArbitrumChainSpec;
use eyre::{bail, ensure, eyre};
use reth_chainspec::{
    ChainSpec, DepositContract, EthChainSpec, EthereumHardfork, EthereumHardforks, ForkCondition,
    ForkFilter, ForkId, Hardfork, Hardforks, Head,
};
use reth_cli::chainspec::ChainSpecParser;
use reth_network_peers::NodeRecord;
use serde::{Deserialize, Serialize};
use serde_json::Value;

use crate::genesis::{self, NitroGenesis, build_genesis, chain_spec_from_nitro_genesis};

#[derive(Clone, Debug, PartialEq, Eq)]
pub struct ArbChainSpec {
    inner: ArbChainSpecInner,
    arbitrum: ArbitrumChainConfig,
}

#[derive(Clone, Debug, PartialEq, Eq)]
enum ArbChainSpecInner {
    Resolved(Box<ChainSpec>),
    Pending(Box<ChainConfig>),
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
}

impl ArbitrumChainConfig {
    pub(crate) fn from_chain_config(config: &ChainConfig) -> eyre::Result<Self> {
        let config = config
            .extra_fields
            .get_deserialized::<Self>("arbitrum")
            .transpose()
            .map_err(|err| eyre!("invalid arbitrum chain config: {err}"))?
            .ok_or_else(|| eyre!("chain config has no arbitrum settings"))?;
        ensure!(config.enable_arbos, "arbitrum EnableArbOS must be true");
        ensure!(
            config.initial_arbos_version != 0,
            "arbitrum InitialArbOSVersion must be greater than zero"
        );
        Ok(config)
    }
}

pub fn ensure_resolved(chain_spec: &ArbChainSpec, what: &str) -> eyre::Result<()> {
    ensure!(
        !chain_spec.is_pending(),
        "chain-info without embedded genesis {what}"
    );
    Ok(())
}

impl ArbChainSpec {
    fn from_chain_spec(chain_spec: ChainSpec) -> eyre::Result<Self> {
        let arbitrum = ArbitrumChainConfig::from_chain_config(&chain_spec.genesis.config)?;
        Ok(Self {
            inner: ArbChainSpecInner::Resolved(Box::new(chain_spec)),
            arbitrum,
        })
    }

    pub(crate) fn pending(chain_config: ChainConfig) -> eyre::Result<Self> {
        let arbitrum = ArbitrumChainConfig::from_chain_config(&chain_config)?;
        Ok(Self {
            inner: ArbChainSpecInner::Pending(Box::new(chain_config)),
            arbitrum,
        })
    }

    pub(crate) fn from_nitro_genesis(
        genesis: Genesis,
        serialized_chain_config: Vec<u8>,
        initial_l1_base_fee: U256,
        arbos_init: genesis::ArbOSInit,
    ) -> eyre::Result<Self> {
        let arbitrum = ArbitrumChainConfig::from_chain_config(&genesis.config)?;
        Ok(Self {
            inner: ArbChainSpecInner::Resolved(Box::new(ChainSpec::from_genesis(build_genesis(
                genesis,
                &arbitrum,
                serialized_chain_config,
                initial_l1_base_fee,
                arbos_init,
            )?))),
            arbitrum,
        })
    }

    pub fn is_pending(&self) -> bool {
        matches!(self.inner, ArbChainSpecInner::Pending(_))
    }

    pub(crate) fn chain_config(&self) -> &ChainConfig {
        match &self.inner {
            ArbChainSpecInner::Resolved(chain_spec) => &chain_spec.genesis.config,
            ArbChainSpecInner::Pending(chain_config) => chain_config,
        }
    }

    pub(crate) fn allow_debug_precompiles(&self) -> bool {
        self.arbitrum.allow_debug_precompiles
    }

    fn resolved_chain_spec(&self) -> &ChainSpec {
        match &self.inner {
            ArbChainSpecInner::Resolved(chain_spec) => chain_spec,
            ArbChainSpecInner::Pending(_) => {
                panic!("chain-info must be resolved before the chain spec is used")
            }
        }
    }
}

impl TryFrom<ChainSpec> for ArbChainSpec {
    type Error = eyre::Report;

    fn try_from(chain_spec: ChainSpec) -> Result<Self, Self::Error> {
        Self::from_chain_spec(chain_spec)
    }
}

impl Deref for ArbChainSpec {
    type Target = ChainSpec;

    fn deref(&self) -> &Self::Target {
        self.resolved_chain_spec()
    }
}

impl EthChainSpec for ArbChainSpec {
    type Header = Header;

    fn chain(&self) -> reth_chainspec::Chain {
        self.chain_config().chain_id.into()
    }

    fn base_fee_params_at_timestamp(&self, timestamp: u64) -> BaseFeeParams {
        EthChainSpec::base_fee_params_at_timestamp(self.resolved_chain_spec(), timestamp)
    }

    fn blob_params_at_timestamp(&self, timestamp: u64) -> Option<BlobParams> {
        EthChainSpec::blob_params_at_timestamp(self.resolved_chain_spec(), timestamp)
    }

    fn deposit_contract(&self) -> Option<&DepositContract> {
        EthChainSpec::deposit_contract(self.resolved_chain_spec())
    }

    fn genesis_hash(&self) -> B256 {
        EthChainSpec::genesis_hash(self.resolved_chain_spec())
    }

    fn prune_delete_limit(&self) -> usize {
        EthChainSpec::prune_delete_limit(self.resolved_chain_spec())
    }

    fn display_hardforks(&self) -> Box<dyn Display> {
        EthChainSpec::display_hardforks(self.resolved_chain_spec())
    }

    fn genesis_header(&self) -> &Header {
        EthChainSpec::genesis_header(self.resolved_chain_spec())
    }

    fn genesis(&self) -> &Genesis {
        EthChainSpec::genesis(self.resolved_chain_spec())
    }

    fn bootnodes(&self) -> Option<Vec<NodeRecord>> {
        EthChainSpec::bootnodes(self.resolved_chain_spec())
    }

    fn is_optimism(&self) -> bool {
        EthChainSpec::is_optimism(self.resolved_chain_spec())
    }

    fn final_paris_total_difficulty(&self) -> Option<U256> {
        EthChainSpec::final_paris_total_difficulty(self.resolved_chain_spec())
    }
}

impl Hardforks for ArbChainSpec {
    fn fork<H: Hardfork>(&self, fork: H) -> ForkCondition {
        Hardforks::fork(self.resolved_chain_spec(), fork)
    }

    fn forks_iter(&self) -> impl Iterator<Item = (&dyn Hardfork, ForkCondition)> {
        Hardforks::forks_iter(self.resolved_chain_spec())
    }

    fn fork_id(&self, head: &Head) -> ForkId {
        Hardforks::fork_id(self.resolved_chain_spec(), head)
    }

    fn latest_fork_id(&self) -> ForkId {
        Hardforks::latest_fork_id(self.resolved_chain_spec())
    }

    fn fork_filter(&self, head: Head) -> ForkFilter {
        Hardforks::fork_filter(self.resolved_chain_spec(), head)
    }
}

impl EthereumHardforks for ArbChainSpec {
    fn ethereum_fork_activation(&self, fork: EthereumHardfork) -> ForkCondition {
        EthereumHardforks::ethereum_fork_activation(self.resolved_chain_spec(), fork)
    }
}

impl EthExecutorSpec for ArbChainSpec {
    fn deposit_contract_address(&self) -> Option<Address> {
        self.resolved_chain_spec()
            .deposit_contract
            .map(|deposit_contract| deposit_contract.address)
    }
}

impl ArbitrumChainSpec for ArbChainSpec {
    fn chain_id(&self) -> u64 {
        self.chain_config().chain_id
    }

    fn spec_id_by_timestamp(&self, timestamp: u64) -> revm::primitives::hardfork::SpecId {
        ArbitrumChainSpec::spec_id_by_timestamp(self.resolved_chain_spec(), timestamp)
    }

    fn spec_id_by_arbos_version(&self, arbos_version: u64) -> revm::primitives::hardfork::SpecId {
        ArbitrumChainSpec::spec_id_by_arbos_version(self.resolved_chain_spec(), arbos_version)
    }
}

#[derive(Debug, Clone, Default)]
#[non_exhaustive]
pub struct ArbChainSpecParser;

#[derive(Debug, Default, Deserialize, Serialize)]
#[serde(rename_all = "kebab-case")]
pub struct ChainInfo {
    #[serde(default)]
    pub parent_chain_id: u64,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub parent_chain_is_arbitrum: Option<bool>,
    #[serde(default)]
    pub chain_name: String,
    #[serde(default)]
    pub has_genesis_state: bool,
    pub chain_config: ChainConfig,
    #[serde(default)]
    pub rollup: RollupAddresses,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub genesis: Option<NitroGenesis>,
}

impl ChainInfo {
    pub fn new(chain_config: ChainConfig) -> Self {
        Self {
            chain_config,
            ..Default::default()
        }
    }
}

#[derive(Debug, Default, Deserialize, Serialize)]
#[serde(default, rename_all = "kebab-case")]
pub struct RollupAddresses {
    pub bridge: Address,
    pub inbox: Address,
    pub sequencer_inbox: Address,
    pub rollup: Address,
    pub native_token: Address,
    pub upgrade_executor: Address,
    pub validator_utils: Address,
    pub validator_wallet_creator: Address,
    pub stake_token: Address,
    pub deployed_at: u64,
}

impl ChainSpecParser for ArbChainSpecParser {
    type ChainSpec = ArbChainSpec;

    // TODO(NIT-5780): add builtin chain specs (arb1, sepolia, etc).
    const SUPPORTED_CHAINS: &'static [&'static str] = &[];

    fn parse(s: &str) -> eyre::Result<Arc<ArbChainSpec>> {
        // TODO(NIT-5779): support `--dev`, which clap passes through as `--chain dev`.
        if s == "dev" {
            bail!("--dev is not supported yet, pass an Arbitrum chain spec file with --chain");
        }
        let raw = if matches!(s.trim_start().as_bytes().first(), Some(b'{' | b'[')) {
            s.to_owned()
        } else {
            std::fs::read_to_string(s).map_err(|err| eyre!("read chain spec {s}: {err}"))?
        };

        let value: Value = serde_json::from_str(&raw)
            .map_err(|err| eyre!("parse chain specification JSON: {err}"))?;

        let chain_info = match &value {
            Value::Array(_) => {
                let mut entries: Vec<ChainInfo> = serde_json::from_str(&raw)
                    .map_err(|err| eyre!("parse chain info JSON: {err}"))?;
                ensure!(
                    entries.len() == 1,
                    "--chain must contain exactly one chain info entry"
                );
                Some(entries.pop().expect("length checked above"))
            }
            Value::Object(fields) if fields.contains_key("chain-config") => Some(
                serde_json::from_str(&raw).map_err(|err| eyre!("parse chain info JSON: {err}"))?,
            ),
            Value::Object(fields) if fields.contains_key("config") => None,
            Value::Object(_) => {
                bail!(
                    "unknown --chain document: expected a chain-info object with `chain-config` or a genesis object with `config`"
                )
            }
            _ => bail!("--chain document must be a JSON object or array"),
        };

        if let Some(chain_info) = chain_info {
            return match chain_info.genesis {
                Some(genesis) => chain_spec_from_nitro_genesis(chain_info.chain_config, genesis),
                None => ArbChainSpec::pending(chain_info.chain_config).map(Arc::new),
            };
        }

        if value.pointer("/config/arbitrum").is_some() {
            bail!(
                "legacy Arbitrum genesis is not supported through --chain; use chain-info with --genesis or embedded genesis"
            );
        }

        bail!("chain config has no arbitrum settings")
    }
}

#[cfg(test)]
mod tests {
    use serde_json::json;

    use super::*;

    fn embedded_chain_info() -> Value {
        let chain_config = json!({
            "chainId": 4663,
            "arbitrum": {
                "EnableArbOS": true,
                "InitialArbOSVersion": 32,
                "InitialChainOwner": Address::ZERO
            }
        });
        json!({
            "parent-chain-id": 1,
            "parent-chain-is-arbitrum": false,
            "chain-name": "Test Chain",
            "chain-config": chain_config,
            "rollup": {
                "bridge": "0x1111111111111111111111111111111111111111",
                "deployed-at": 1
            },
            "genesis": {
                "serializedChainConfig": chain_config.to_string(),
                "arbOSInit": { "initialL1BaseFee": 1 },
                "alloc": {}
            }
        })
    }

    #[test]
    fn parses_embedded_chain_info_object_and_array() {
        let chain_info = embedded_chain_info();
        let object = ArbChainSpecParser::parse(&chain_info.to_string())
            .expect("parse object-form chain-info");
        let array = ArbChainSpecParser::parse(&json!([chain_info]).to_string())
            .expect("parse array-form chain-info");

        assert_eq!(object.chain(), 4663);
        assert_eq!(object.genesis_hash(), array.genesis_hash());
        assert_ne!(object.genesis_header().state_root, B256::ZERO);
    }

    #[test]
    fn generated_initialization_documents_round_trip() {
        let chain_config = embedded_chain_info()["chain-config"].clone();
        let serialized_chain_config = chain_config.to_string();
        let mut chain_info =
            ChainInfo::new(serde_json::from_value(chain_config).expect("deserialize chain config"));
        chain_info.genesis = Some(NitroGenesis::new(
            Genesis::default(),
            serialized_chain_config,
            U256::from(1),
        ));

        let raw = serde_json::to_string(&chain_info).expect("serialize chain-info");
        let spec = ArbChainSpecParser::parse(&raw).expect("parse generated chain-info");
        assert_eq!(spec.chain(), 4663);
    }

    #[test]
    fn chain_info_array_requires_exactly_one_entry() {
        for entries in [
            json!([]),
            json!([embedded_chain_info(), embedded_chain_info()]),
        ] {
            let error = ArbChainSpecParser::parse(&entries.to_string())
                .expect_err("invalid chain-info array length must be rejected");
            assert!(error.to_string().contains("exactly one"));
        }
    }

    #[test]
    fn malformed_chain_info_does_not_fall_back_to_genesis() {
        let error = ArbChainSpecParser::parse(
            &json!({ "chain-config": { "chainId": "wrong" } }).to_string(),
        )
        .expect_err("malformed chain-info must be rejected");
        assert!(error.to_string().contains("parse chain info JSON"));

        let error =
            ArbChainSpecParser::parse(&json!({ "chain-confg": { "chainId": 4663 } }).to_string())
                .expect_err("unknown document must be rejected");
        assert!(error.to_string().contains("unknown --chain document"));
    }

    #[test]
    fn chain_info_without_embedded_genesis_is_pending() {
        let mut chain_info = embedded_chain_info();
        chain_info
            .as_object_mut()
            .expect("chain-info object")
            .remove("genesis");

        let spec = ArbChainSpecParser::parse(&chain_info.to_string())
            .expect("parse chain-info without embedded genesis");
        assert!(spec.is_pending());
        assert_eq!(spec.chain(), 4663);
    }

    #[test]
    fn embedded_genesis_rejects_deprecated_config() {
        let mut chain_info = embedded_chain_info();
        chain_info["genesis"]["config"] = chain_info["chain-config"].clone();

        let error = ArbChainSpecParser::parse(&chain_info.to_string())
            .expect_err("deprecated genesis config must be rejected");
        assert!(error.to_string().contains("`config` field is deprecated"));
    }

    #[test]
    fn embedded_genesis_chain_config_must_match_chain_info() {
        let mut chain_info = embedded_chain_info();
        let serialized_config = json!({
            "chainId": 4664,
            "arbitrum": {
                "EnableArbOS": true,
                "InitialArbOSVersion": 32,
                "InitialChainOwner": Address::ZERO
            }
        });
        chain_info["genesis"]["serializedChainConfig"] = serialized_config.to_string().into();

        let error = ArbChainSpecParser::parse(&chain_info.to_string())
            .expect_err("mismatched chain ids must be rejected");
        assert!(error.to_string().contains("does not match"));

        let mut chain_info = embedded_chain_info();
        let mut serialized_config: Value = serde_json::from_str(
            chain_info["genesis"]["serializedChainConfig"]
                .as_str()
                .expect("serialized chain config"),
        )
        .expect("parse serialized chain config");
        serialized_config["londonBlock"] = json!(1);
        chain_info["genesis"]["serializedChainConfig"] = serialized_config.to_string().into();
        let error = ArbChainSpecParser::parse(&chain_info.to_string())
            .expect_err("mismatched fork config must be rejected");
        assert!(error.to_string().contains("config does not match"));
    }

    #[test]
    fn rejects_invalid_arbitrum_config() {
        let mut chain_info = embedded_chain_info();
        chain_info["chain-config"]["arbitrum"]["InitialArbOSVersion"] = json!(0);
        let raw = chain_info.to_string();

        let error = ArbChainSpecParser::parse(&raw)
            .expect_err("invalid Arbitrum config must not fall back to Ethereum parsing");
        assert!(
            error
                .to_string()
                .contains("InitialArbOSVersion must be greater than zero")
        );
    }

    #[test]
    fn chain_spec_deserializes_arbitrum_settings() {
        let mut chain_info = embedded_chain_info();
        chain_info["chain-config"]["arbitrum"]["AllowDebugPrecompiles"] = json!(true);
        chain_info["genesis"]["serializedChainConfig"] =
            chain_info["chain-config"].to_string().into();
        let spec =
            ArbChainSpecParser::parse(&chain_info.to_string()).expect("parse Arbitrum chain spec");

        assert!(spec.allow_debug_precompiles());
        assert_eq!(spec.arbitrum.initial_arbos_version, 32);
    }

    #[test]
    fn rejects_legacy_arbitrum_genesis() {
        let error = ArbChainSpecParser::parse(
            &json!({
                "config": {
                    "chainId": 4663,
                    "arbitrum": {
                        "EnableArbOS": true,
                        "InitialArbOSVersion": 32,
                        "InitialChainOwner": Address::ZERO
                    }
                },
                "alloc": {}
            })
            .to_string(),
        )
        .expect_err("legacy Arbitrum genesis must be rejected");

        assert!(error.to_string().contains("legacy Arbitrum genesis"));
    }

    #[test]
    fn rejects_ethereum_chain_spec() {
        let error = ArbChainSpecParser::parse(
            &json!({
                "config": { "chainId": 1 },
                "alloc": {}
            })
            .to_string(),
        )
        .expect_err("Ethereum chain spec must be rejected");

        assert!(error.to_string().contains("no arbitrum settings"));
    }
}
