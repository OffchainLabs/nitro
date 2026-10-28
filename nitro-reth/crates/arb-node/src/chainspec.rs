// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
//! Chain spec parser that constructs Nitro genesis state for Arbitrum specs.

use std::{fmt::Display, ops::Deref, sync::Arc};

use alloy_consensus::Header;
use alloy_eips::{eip1559::BaseFeeParams, eip7840::BlobParams};
use alloy_evm::eth::spec::EthExecutorSpec;
use alloy_genesis::{ChainConfig, Genesis};
use alloy_primitives::{Address, B256, U256};
use arb_chainspec::{ArbitrumChainConfig, ArbitrumChainSpec};
use eyre::{bail, ensure, eyre};
use reth_chainspec::{
    ChainSpec, DepositContract, EthChainSpec, EthereumHardfork, EthereumHardforks, ForkCondition,
    ForkFilter, ForkId, Hardfork, Hardforks, Head,
};
use reth_cli::chainspec::ChainSpecParser;
use reth_network_peers::NodeRecord;
use reth_primitives_traits::SealedHeader;
use serde::{Deserialize, Serialize};
use serde_json::Value;
use strum::{EnumString, IntoStaticStr, VariantNames};

use crate::genesis::{
    self, NitroGenesis, build_genesis, chain_spec_from_nitro_genesis, dev_chain_spec,
};

const SEPOLIA_CHAIN_INFO_NAME: &str = "sepolia-rollup";
const DEV_CHAIN_INFO_NAME: &str = "arb-dev-test";
const ARBITRUM_CHAIN_INFO: &str = include_str!(concat!(
    env!("CARGO_MANIFEST_DIR"),
    "/../../../cmd/chaininfo/arbitrum_chain_info.json"
));
const ROBINHOOD_MAINNET: &str = include_str!(concat!(
    env!("CARGO_MANIFEST_DIR"),
    "/../../genesis/robinhood-mainnet.json"
));
const ROBINHOOD_TESTNET: &str = include_str!(concat!(
    env!("CARGO_MANIFEST_DIR"),
    "/../../genesis/robinhood-testnet-chain-info.json"
));

#[derive(Clone, Debug, PartialEq, Eq)]
pub struct ArbChainSpec {
    inner: ArbChainSpecInner,
    arbitrum: ArbitrumChainConfig,
}

#[derive(Clone, Debug, Default, PartialEq, Eq)]
pub(crate) struct ParentChainGenesis {
    pub(crate) parent_chain_id: u64,
    pub(crate) bridge: Address,
    pub(crate) deployed_at: u64,
    pub(crate) has_genesis_state: bool,
}

#[derive(Clone, Debug, PartialEq, Eq)]
enum ArbChainSpecInner {
    Resolved(Box<ChainSpec>),
    Pending {
        chain_config: Box<ChainConfig>,
        parent_chain_genesis: ParentChainGenesis,
    },
}

pub fn ensure_resolved(chain_spec: &ArbChainSpec, what: &str) -> eyre::Result<()> {
    ensure!(
        !chain_spec.is_pending(),
        "chain-info without embedded genesis {what}"
    );
    Ok(())
}

pub(crate) fn ensure_chain_config_compatible(
    existing: &ChainConfig,
    new: &ChainConfig,
    head_block: u64,
    head_timestamp: u64,
) -> eyre::Result<()> {
    ensure!(
        existing.chain_id == new.chain_id,
        "chain id {} does not match {}",
        new.chain_id,
        existing.chain_id
    );

    let existing_arbitrum = ArbitrumChainConfig::from_chain_config(existing)?;
    let new_arbitrum = ArbitrumChainConfig::from_chain_config(new)?;
    ensure!(
        existing_arbitrum.genesis_block_num == new_arbitrum.genesis_block_num,
        "incompatible arbitrum GenesisBlockNum: existing {}, new {}",
        existing_arbitrum.genesis_block_num,
        new_arbitrum.genesis_block_num
    );
    ensure!(
        existing_arbitrum.max_uncompressed_batch_size == new_arbitrum.max_uncompressed_batch_size,
        "incompatible arbitrum MaxUncompressedBatchSize: existing {}, new {}",
        existing_arbitrum.max_uncompressed_batch_size,
        new_arbitrum.max_uncompressed_batch_size
    );

    for (name, existing_fork, new_fork) in [
        ("Homestead", existing.homestead_block, new.homestead_block),
        ("DAO", existing.dao_fork_block, new.dao_fork_block),
        ("EIP-150", existing.eip150_block, new.eip150_block),
        ("EIP-155", existing.eip155_block, new.eip155_block),
        ("EIP-158", existing.eip158_block, new.eip158_block),
        ("Byzantium", existing.byzantium_block, new.byzantium_block),
        (
            "Constantinople",
            existing.constantinople_block,
            new.constantinople_block,
        ),
        ("Istanbul", existing.istanbul_block, new.istanbul_block),
        (
            "Muir Glacier",
            existing.muir_glacier_block,
            new.muir_glacier_block,
        ),
        ("Berlin", existing.berlin_block, new.berlin_block),
        ("London", existing.london_block, new.london_block),
        (
            "Arrow Glacier",
            existing.arrow_glacier_block,
            new.arrow_glacier_block,
        ),
        (
            "Gray Glacier",
            existing.gray_glacier_block,
            new.gray_glacier_block,
        ),
        (
            "Merge netsplit",
            existing.merge_netsplit_block,
            new.merge_netsplit_block,
        ),
    ] {
        ensure_fork_compatible(name, existing_fork, new_fork, head_block)?;
    }

    if existing
        .dao_fork_block
        .is_some_and(|fork| fork <= head_block)
    {
        ensure!(
            existing.dao_fork_support == new.dao_fork_support,
            "incompatible DAO fork support flag"
        );
    }

    if fork_is_incompatible(existing.petersburg_block, new.petersburg_block, head_block)
        && fork_is_incompatible(
            existing.constantinople_block,
            new.petersburg_block,
            head_block,
        )
    {
        bail!(
            "incompatible Petersburg fork block: existing {:?}, new {:?}",
            existing.petersburg_block,
            new.petersburg_block
        );
    }

    let existing_ubt = extra_fork_time(existing, "ubtTime")?;
    let new_ubt = extra_fork_time(new, "ubtTime")?;
    let existing_bogota = extra_fork_time(existing, "bogotaTime")?;
    let new_bogota = extra_fork_time(new, "bogotaTime")?;
    for (name, existing_fork, new_fork) in [
        ("Shanghai", existing.shanghai_time, new.shanghai_time),
        ("Cancun", existing.cancun_time, new.cancun_time),
        ("Prague", existing.prague_time, new.prague_time),
        ("Osaka", existing.osaka_time, new.osaka_time),
        ("UBT", existing_ubt, new_ubt),
        ("BPO1", existing.bpo1_time, new.bpo1_time),
        ("BPO2", existing.bpo2_time, new.bpo2_time),
        ("BPO3", existing.bpo3_time, new.bpo3_time),
        ("BPO4", existing.bpo4_time, new.bpo4_time),
        ("BPO5", existing.bpo5_time, new.bpo5_time),
        ("Amsterdam", existing.amsterdam_time, new.amsterdam_time),
        ("Bogota", existing_bogota, new_bogota),
    ] {
        ensure_fork_compatible(name, existing_fork, new_fork, head_timestamp)?;
    }

    Ok(())
}

fn extra_fork_time(config: &ChainConfig, field: &str) -> eyre::Result<Option<u64>> {
    config
        .extra_fields
        .get_deserialized::<Option<u64>>(field)
        .transpose()
        .map(Option::flatten)
        .map_err(|err| eyre!("invalid {field}: {err}"))
}

fn ensure_fork_compatible(
    name: &str,
    existing: Option<u64>,
    new: Option<u64>,
    head: u64,
) -> eyre::Result<()> {
    ensure!(
        !fork_is_incompatible(existing, new, head),
        "incompatible {name} fork: existing {existing:?}, new {new:?}"
    );
    Ok(())
}

fn fork_is_incompatible(existing: Option<u64>, new: Option<u64>, head: u64) -> bool {
    (existing.is_some_and(|fork| fork <= head) || new.is_some_and(|fork| fork <= head))
        && existing != new
}

impl ArbChainSpec {
    fn from_chain_spec(chain_spec: ChainSpec) -> eyre::Result<Self> {
        let arbitrum = ArbitrumChainConfig::from_chain_config(&chain_spec.genesis.config)?;
        Ok(Self {
            inner: ArbChainSpecInner::Resolved(Box::new(chain_spec)),
            arbitrum,
        })
    }

    pub(crate) fn pending(
        chain_config: ChainConfig,
        parent_chain_genesis: ParentChainGenesis,
    ) -> eyre::Result<Self> {
        let arbitrum = ArbitrumChainConfig::from_chain_config(&chain_config)?;
        Ok(Self {
            inner: ArbChainSpecInner::Pending {
                chain_config: Box::new(chain_config),
                parent_chain_genesis,
            },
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
        matches!(self.inner, ArbChainSpecInner::Pending { .. })
    }

    /// The first Nitro block, which carries message index zero.
    pub fn nitro_genesis_block_number(&self) -> u64 {
        self.arbitrum.genesis_block_num
    }

    pub(crate) fn arbitrum_config(&self) -> &ArbitrumChainConfig {
        &self.arbitrum
    }

    pub fn classic_tip_or_nitro_genesis_block_number(&self) -> u64 {
        self.arbitrum.genesis_block_num.saturating_sub(1)
    }

    pub(crate) fn chain_config(&self) -> &ChainConfig {
        match &self.inner {
            ArbChainSpecInner::Resolved(chain_spec) => &chain_spec.genesis.config,
            ArbChainSpecInner::Pending { chain_config, .. } => chain_config,
        }
    }

    pub(crate) fn parent_chain_genesis(&self) -> Option<&ParentChainGenesis> {
        match &self.inner {
            ArbChainSpecInner::Pending {
                parent_chain_genesis,
                ..
            } => Some(parent_chain_genesis),
            ArbChainSpecInner::Resolved(_) => None,
        }
    }

    pub(crate) fn allow_debug_precompiles(&self) -> bool {
        self.arbitrum.allow_debug_precompiles
    }

    pub(crate) fn from_stored_genesis(
        chain_config: ChainConfig,
        genesis_header: SealedHeader<Header>,
    ) -> eyre::Result<Arc<Self>> {
        let arbitrum = ArbitrumChainConfig::from_chain_config(&chain_config)?;
        let mut chain_spec = ChainSpec::from_genesis(Genesis {
            config: chain_config,
            number: Some(genesis_header.number),
            timestamp: genesis_header.timestamp,
            ..Default::default()
        });
        chain_spec.genesis_header = genesis_header;
        Ok(Arc::new(Self {
            inner: ArbChainSpecInner::Resolved(Box::new(chain_spec)),
            arbitrum,
        }))
    }

    fn resolved_chain_spec(&self) -> &ChainSpec {
        match &self.inner {
            ArbChainSpecInner::Resolved(chain_spec) => chain_spec,
            ArbChainSpecInner::Pending { .. } => {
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

    fn code_size_limit(&self) -> usize {
        self.arbitrum.code_size_limit()
    }

    fn init_code_size_limit(&self) -> usize {
        self.arbitrum.init_code_size_limit()
    }
}

#[derive(Debug, Clone, Default)]
#[non_exhaustive]
pub struct ArbChainSpecParser;

#[derive(Clone, Copy, Debug, PartialEq, Eq, EnumString, IntoStaticStr, VariantNames)]
#[strum(serialize_all = "kebab-case")]
enum BuiltinChain {
    Arb1,
    Nova,
    Sepolia,
    Robinhood,
    RobinhoodTestnet,
    Dev,
}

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

    const SUPPORTED_CHAINS: &'static [&'static str] = BuiltinChain::VARIANTS;

    fn default_value() -> Option<&'static str> {
        None
    }

    fn parse(s: &str) -> eyre::Result<Arc<ArbChainSpec>> {
        let raw = match s.parse::<BuiltinChain>().ok() {
            Some(BuiltinChain::Dev) => {
                return dev_chain_spec(builtin_chain_info(DEV_CHAIN_INFO_NAME)?.chain_config);
            }
            Some(BuiltinChain::Arb1 | BuiltinChain::Nova) => {
                return chain_spec_from_chain_info(builtin_chain_info(s)?);
            }
            Some(BuiltinChain::Sepolia) => {
                return chain_spec_from_chain_info(builtin_chain_info(SEPOLIA_CHAIN_INFO_NAME)?);
            }
            Some(BuiltinChain::Robinhood) => ROBINHOOD_MAINNET.to_owned(),
            Some(BuiltinChain::RobinhoodTestnet) => ROBINHOOD_TESTNET.to_owned(),
            None if matches!(s.trim_start().as_bytes().first(), Some(b'{' | b'[')) => s.to_owned(),
            None => {
                std::fs::read_to_string(s).map_err(|err| eyre!("read chain spec {s}: {err}"))?
            }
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
            return chain_spec_from_chain_info(chain_info);
        }

        if value.pointer("/config/arbitrum").is_some() {
            bail!(
                "legacy Arbitrum genesis is not supported through --chain; use chain-info with --genesis or embedded genesis"
            );
        }

        bail!("chain config has no arbitrum settings")
    }
}

fn builtin_chain_info(chain_name: &str) -> eyre::Result<ChainInfo> {
    let entries: Vec<ChainInfo> = serde_json::from_str(ARBITRUM_CHAIN_INFO)
        .map_err(|err| eyre!("parse builtin chain info JSON: {err}"))?;
    entries
        .into_iter()
        .find(|entry| entry.chain_name == chain_name)
        .ok_or_else(|| eyre!("builtin chain info has no {chain_name} entry"))
}

fn chain_spec_from_chain_info(chain_info: ChainInfo) -> eyre::Result<Arc<ArbChainSpec>> {
    match chain_info.genesis {
        Some(genesis) => chain_spec_from_nitro_genesis(chain_info.chain_config, genesis),
        None => ArbChainSpec::pending(
            chain_info.chain_config,
            ParentChainGenesis {
                parent_chain_id: chain_info.parent_chain_id,
                bridge: chain_info.rollup.bridge,
                deployed_at: chain_info.rollup.deployed_at,
                has_genesis_state: chain_info.has_genesis_state,
            },
        )
        .map(Arc::new),
    }
}

#[cfg(test)]
mod tests {
    use std::path::Path;

    use alloy_primitives::{address, b256};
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
        let source = spec.parent_chain_genesis().expect("parent-chain metadata");
        assert_eq!(source.parent_chain_id, 1);
        assert_eq!(source.bridge, Address::repeat_byte(0x11));
        assert_eq!(source.deployed_at, 1);
    }

    #[test]
    fn builtin_chains_without_embedded_genesis_are_pending() {
        for (chain, chain_id, parent_chain_id, bridge, deployed_at, has_genesis_state) in [
            (
                BuiltinChain::Arb1,
                42161,
                1,
                address!("0x8315177ab297ba92a06054ce80a67ed4dbd7ed3a"),
                15411056,
                true,
            ),
            (
                BuiltinChain::Nova,
                42170,
                1,
                address!("0xc1ebd02f738644983b6c4b2d440b8e77dde276bd"),
                15016829,
                false,
            ),
            (
                BuiltinChain::Sepolia,
                421614,
                11155111,
                address!("0x38f918D0E9F1b721EDaA41302E399fa1B79333a9"),
                4139226,
                false,
            ),
            (
                BuiltinChain::RobinhoodTestnet,
                46630,
                11155111,
                address!("0x96295BDad104eaD97cC08797b3dC68efF59CcF30"),
                10204516,
                false,
            ),
        ] {
            let name: &str = chain.into();
            let spec = ArbChainSpecParser::parse(name).expect("parse builtin chain");
            assert!(spec.is_pending(), "{name}");
            assert_eq!(spec.chain(), chain_id, "{name}");
            let source = spec.parent_chain_genesis().expect("parent-chain metadata");
            assert_eq!(source.parent_chain_id, parent_chain_id, "{name}");
            assert_eq!(source.bridge, bridge, "{name}");
            assert_eq!(source.deployed_at, deployed_at, "{name}");
            assert_eq!(source.has_genesis_state, has_genesis_state, "{name}");
        }
    }

    #[test]
    fn builtin_robinhood_resolves_embedded_genesis() {
        let spec = ArbChainSpecParser::parse(BuiltinChain::Robinhood.into())
            .expect("parse builtin robinhood");
        assert!(!spec.is_pending());
        assert_eq!(spec.chain(), 4663);
        assert_eq!(
            spec.genesis_hash(),
            b256!("0xaad15f3d702aaea00caf3e9bb56395efe9127bc3b31b24921abf1eee3409305c")
        );
    }

    #[test]
    fn builtin_dev_matches_nitro_geth_dev_genesis() {
        let spec = ArbChainSpecParser::parse(BuiltinChain::Dev.into()).expect("parse builtin dev");
        assert!(!spec.is_pending());
        assert_eq!(spec.chain(), 412346);
        assert_eq!(
            spec.genesis_header().state_root,
            b256!("0xb8e0247c3a44642d574f91f8e2493863d8268d7c85cac07d6ebb3dca61c30a2f")
        );
        assert_eq!(
            spec.genesis_hash(),
            b256!("0x91d25fc61240927ab960347f3ede23305bcea43d9123601d6d0534df47170daa")
        );
    }

    #[test]
    fn every_supported_chain_parses() {
        for name in ArbChainSpecParser::SUPPORTED_CHAINS {
            ArbChainSpecParser::parse(name).expect("parse supported chain");
        }
        assert_eq!(ArbChainSpecParser::default_value(), None);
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
        serialized_config["londonBlock"] = json!(0);
        chain_info["genesis"]["serializedChainConfig"] = serialized_config.to_string().into();
        let error = ArbChainSpecParser::parse(&chain_info.to_string())
            .expect_err("mismatched fork config must be rejected");
        assert!(error.to_string().contains("config is incompatible"));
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

    #[test]
    fn stored_chain_spec_uses_canonical_header() {
        let chain_config = serde_json::from_value(embedded_chain_info()["chain-config"].clone())
            .expect("chain config");
        let header = SealedHeader::seal_slow(Header {
            state_root: B256::repeat_byte(0x44),
            ..Default::default()
        });
        let expected_hash = header.hash();

        let resolved =
            ArbChainSpec::from_stored_genesis(chain_config, header).expect("stored chain spec");

        assert_eq!(resolved.genesis_hash(), expected_hash);
        assert_eq!(
            resolved.genesis_header().state_root,
            B256::repeat_byte(0x44)
        );
    }

    #[test]
    fn representational_chain_config_differences_are_compatible() {
        let path = Path::new(env!("CARGO_MANIFEST_DIR"))
            .join("../../../cmd/chaininfo/arbitrum_chain_info.json");
        let raw = std::fs::read_to_string(path).expect("read Go chain-info");
        let entries: Value = serde_json::from_str(&raw).expect("parse Go chain-info JSON");
        let official: ChainConfig = serde_json::from_value(entries[0]["chain-config"].clone())
            .expect("parse official Arb1 chain config");

        let mut go_marshaled = serde_json::to_value(&official).expect("serialize chain config");
        let fields = go_marshaled.as_object_mut().expect("chain config object");
        assert!(fields.shift_remove("eip150Hash").is_some());
        fields.insert(
            "depositContractAddress".into(),
            Value::String(Address::ZERO.to_string()),
        );
        let go_marshaled = serde_json::from_value(go_marshaled).expect("Go-style chain config");

        ensure_chain_config_compatible(&official, &go_marshaled, u64::MAX, u64::MAX)
            .expect("representational differences must be ignored");
    }

    #[test]
    fn future_fork_changes_are_compatible_until_activation() {
        let existing =
            ArbChainSpecParser::parse(&embedded_chain_info().to_string()).expect("chain-info");
        let mut new = existing.chain_config().clone();
        new.cancun_time = Some(100);

        ensure_chain_config_compatible(existing.chain_config(), &new, 0, 99)
            .expect("future fork change");
        let error = ensure_chain_config_compatible(existing.chain_config(), &new, 0, 100)
            .expect_err("active fork change must be rejected");
        assert!(error.to_string().contains("Cancun"));
    }

    #[test]
    fn parsed_future_fork_changes_are_compatible_until_activation() {
        let existing =
            ArbChainSpecParser::parse(&embedded_chain_info().to_string()).expect("chain-info");

        for (field, name) in [
            ("ubtTime", "UBT"),
            ("amsterdamTime", "Amsterdam"),
            ("bogotaTime", "Bogota"),
        ] {
            let mut json = serde_json::to_value(existing.chain_config()).expect("serialize");
            json[field] = 100u64.into();
            let new: ChainConfig = serde_json::from_value(json).expect("parse chain config");

            ensure_chain_config_compatible(existing.chain_config(), &new, 0, 99)
                .expect("future fork change");
            let error = ensure_chain_config_compatible(existing.chain_config(), &new, 0, 100)
                .expect_err("active fork change must be rejected");
            assert!(
                error.to_string().contains(name),
                "expected {name} in error: {error}"
            );
        }
    }
}
