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
use serde::Deserialize;
use serde_json::Value;

use crate::genesis::{self, NitroGenesis, build_genesis, chain_spec_from_nitro_genesis};

/// Default initial L1 base fee when no override is provided (50 gwei).
const DEFAULT_INITIAL_L1_BASE_FEE_WEI: u64 = 50_000_000_000;

#[derive(Clone, Debug, PartialEq, Eq)]
pub struct ArbChainSpec {
    chain_spec: ChainSpec,
    arbitrum: ArbitrumChainConfig,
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

impl ArbChainSpec {
    pub(crate) fn from_nitro_genesis(
        genesis: Genesis,
        serialized_chain_config: Vec<u8>,
        initial_l1_base_fee: U256,
        arbos_init: genesis::ArbOSInit,
    ) -> eyre::Result<Self> {
        let arbitrum = ArbitrumChainConfig::from_chain_config(&genesis.config)?;
        Ok(Self {
            chain_spec: ChainSpec::from_genesis(build_genesis(
                genesis,
                &arbitrum,
                serialized_chain_config,
                initial_l1_base_fee,
                arbos_init,
            )?),
            arbitrum,
        })
    }

    pub(crate) fn allow_debug_precompiles(&self) -> bool {
        self.arbitrum.allow_debug_precompiles
    }
}

impl TryFrom<ChainSpec> for ArbChainSpec {
    type Error = eyre::Report;

    fn try_from(chain_spec: ChainSpec) -> Result<Self, Self::Error> {
        Ok(Self {
            arbitrum: ArbitrumChainConfig::from_chain_config(&chain_spec.genesis.config)?,
            chain_spec,
        })
    }
}

impl Deref for ArbChainSpec {
    type Target = ChainSpec;

    fn deref(&self) -> &Self::Target {
        &self.chain_spec
    }
}

impl EthChainSpec for ArbChainSpec {
    type Header = Header;

    fn chain(&self) -> reth_chainspec::Chain {
        EthChainSpec::chain(&self.chain_spec)
    }

    fn base_fee_params_at_timestamp(&self, timestamp: u64) -> BaseFeeParams {
        EthChainSpec::base_fee_params_at_timestamp(&self.chain_spec, timestamp)
    }

    fn blob_params_at_timestamp(&self, timestamp: u64) -> Option<BlobParams> {
        EthChainSpec::blob_params_at_timestamp(&self.chain_spec, timestamp)
    }

    fn deposit_contract(&self) -> Option<&DepositContract> {
        EthChainSpec::deposit_contract(&self.chain_spec)
    }

    fn genesis_hash(&self) -> B256 {
        EthChainSpec::genesis_hash(&self.chain_spec)
    }

    fn prune_delete_limit(&self) -> usize {
        EthChainSpec::prune_delete_limit(&self.chain_spec)
    }

    fn display_hardforks(&self) -> Box<dyn Display> {
        EthChainSpec::display_hardforks(&self.chain_spec)
    }

    fn genesis_header(&self) -> &Header {
        EthChainSpec::genesis_header(&self.chain_spec)
    }

    fn genesis(&self) -> &Genesis {
        EthChainSpec::genesis(&self.chain_spec)
    }

    fn bootnodes(&self) -> Option<Vec<NodeRecord>> {
        EthChainSpec::bootnodes(&self.chain_spec)
    }

    fn is_optimism(&self) -> bool {
        EthChainSpec::is_optimism(&self.chain_spec)
    }

    fn final_paris_total_difficulty(&self) -> Option<U256> {
        EthChainSpec::final_paris_total_difficulty(&self.chain_spec)
    }
}

impl Hardforks for ArbChainSpec {
    fn fork<H: Hardfork>(&self, fork: H) -> ForkCondition {
        Hardforks::fork(&self.chain_spec, fork)
    }

    fn forks_iter(&self) -> impl Iterator<Item = (&dyn Hardfork, ForkCondition)> {
        Hardforks::forks_iter(&self.chain_spec)
    }

    fn fork_id(&self, head: &Head) -> ForkId {
        Hardforks::fork_id(&self.chain_spec, head)
    }

    fn latest_fork_id(&self) -> ForkId {
        Hardforks::latest_fork_id(&self.chain_spec)
    }

    fn fork_filter(&self, head: Head) -> ForkFilter {
        Hardforks::fork_filter(&self.chain_spec, head)
    }
}

impl EthereumHardforks for ArbChainSpec {
    fn ethereum_fork_activation(&self, fork: EthereumHardfork) -> ForkCondition {
        EthereumHardforks::ethereum_fork_activation(&self.chain_spec, fork)
    }
}

impl EthExecutorSpec for ArbChainSpec {
    fn deposit_contract_address(&self) -> Option<Address> {
        self.chain_spec
            .deposit_contract
            .map(|deposit_contract| deposit_contract.address)
    }
}

impl ArbitrumChainSpec for ArbChainSpec {
    fn chain_id(&self) -> u64 {
        ArbitrumChainSpec::chain_id(&self.chain_spec)
    }

    fn spec_id_by_timestamp(&self, timestamp: u64) -> revm::primitives::hardfork::SpecId {
        ArbitrumChainSpec::spec_id_by_timestamp(&self.chain_spec, timestamp)
    }

    fn spec_id_by_arbos_version(&self, arbos_version: u64) -> revm::primitives::hardfork::SpecId {
        ArbitrumChainSpec::spec_id_by_arbos_version(&self.chain_spec, arbos_version)
    }
}

#[derive(Debug, Clone, Default)]
#[non_exhaustive]
pub struct ArbChainSpecParser;

#[derive(Debug, Deserialize)]
#[serde(rename_all = "kebab-case")]
pub struct ChainInfo {
    #[serde(default)]
    pub parent_chain_id: u64,
    #[serde(default)]
    pub parent_chain_is_arbitrum: Option<bool>,
    #[serde(default)]
    pub chain_name: String,
    #[serde(default)]
    pub has_genesis_state: bool,
    pub chain_config: ChainConfig,
    #[serde(default)]
    pub rollup: RollupAddresses,
    #[serde(default)]
    pub genesis: Option<NitroGenesis>,
}

#[derive(Debug, Default, Deserialize)]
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
            let genesis = chain_info.genesis.ok_or_else(|| {
                eyre!("chain-info must contain embedded genesis in this configuration")
            })?;
            return chain_spec_from_nitro_genesis(chain_info.chain_config, genesis);
        }

        let config = value
            .pointer("/config")
            .filter(|config| config.get("arbitrum").is_some())
            .ok_or_else(|| {
                eyre!(
                    "chain spec has no config.arbitrum section; Nitro chains require \
                     EnableArbOS, InitialArbOSVersion, and InitialChainOwner"
                )
            })?;
        let serialized_chain_config = serialize_chain_config_go_style(config);
        let arbos_init = parse_arbos_init(&value);
        let genesis: Genesis = serde_json::from_value(value)
            .map_err(|err| eyre!("parse chain spec genesis: {err}"))?;
        ArbChainSpec::from_nitro_genesis(
            genesis,
            serialized_chain_config,
            U256::from(DEFAULT_INITIAL_L1_BASE_FEE_WEI),
            arbos_init,
        )
        .map(Arc::new)
    }
}

fn parse_arbos_init(value: &Value) -> genesis::ArbOSInit {
    let native = value
        .pointer("/config/arbitrum/ArbOSInit/nativeTokenSupplyManagementEnabled")
        .or_else(|| value.pointer("/config/arbitrum/nativeTokenSupplyManagementEnabled"))
        .and_then(Value::as_bool)
        .unwrap_or(false);
    let filtering = value
        .pointer("/config/arbitrum/ArbOSInit/transactionFilteringEnabled")
        .or_else(|| value.pointer("/config/arbitrum/transactionFilteringEnabled"))
        .and_then(Value::as_bool)
        .unwrap_or(false);
    genesis::ArbOSInit {
        native_token_supply_management_enabled: native,
        transaction_filtering_enabled: filtering,
    }
}

/// Serialize a chain-config JSON object the way Go's `json.Marshal` of
/// `params.ChainConfig` would. Field order, address casing, and which
/// fields are emitted (vs. dropped via `omitempty`) match Go's encoder so
/// the resulting bytes are byte-identical to what ArbOS init stores in the
/// `chain_config` subspace at genesis.
pub fn serialize_chain_config_go_style(config: &Value) -> Vec<u8> {
    let mut out = Vec::with_capacity(512);
    out.push(b'{');
    let mut writer = JsonWriter::new(&mut out);

    let cfg = config.as_object();

    // Mirror the field order of `params.ChainConfig`. Number-typed fork
    // toggles map to `*big.Int` in Go, so any non-null JSON number (incl.
    // `0`) decodes to a non-nil pointer and is emitted.
    writer.write_required_chain_id(cfg);

    for (name, json_key) in BIG_INT_BLOCK_FIELDS {
        writer.write_optional_big_int(cfg, json_key, name);
    }

    if let Some(map) = cfg
        && map.get("daoForkSupport").and_then(Value::as_bool) == Some(true)
    {
        writer.write_bool_field("daoForkSupport", true);
    }

    for (name, json_key) in BIG_INT_BLOCK_FIELDS_AFTER_DAO {
        writer.write_optional_big_int(cfg, json_key, name);
    }

    for (name, json_key) in TIME_FIELDS {
        writer.write_optional_uint64(cfg, json_key, name);
    }

    writer.write_optional_big_int(cfg, "terminalTotalDifficulty", "terminalTotalDifficulty");

    // Fixed-size arrays don't trigger Go's omitempty, so this slot always
    // appears even when the address is all zeros.
    writer.write_address_field(
        cfg,
        "depositContractAddress",
        "depositContractAddress",
        true,
    );

    if let Some(map) = cfg
        && map.get("enableVerkleAtGenesis").and_then(Value::as_bool) == Some(true)
    {
        writer.write_bool_field("enableVerkleAtGenesis", true);
    }

    // Ethash and Clique are pointer types in Go, so their slots only appear
    // when present in the input. Clique always has period+epoch (no
    // omitempty); BlobScheduleConfig is omitted for ArbOS chains.
    if let Some(eth) = cfg.and_then(|m| m.get("ethash")).filter(|v| v.is_object()) {
        writer.write_raw_object("ethash", eth);
    }
    if let Some(clique) = cfg.and_then(|m| m.get("clique")).filter(|v| v.is_object()) {
        writer.write_clique("clique", clique);
    }

    // ArbitrumChainParams is a value type in Go, so the field is always
    // emitted (even if every sub-field is zero).
    let arbitrum = cfg
        .and_then(|m| m.get("arbitrum"))
        .filter(|v| v.is_object());
    writer.write_arbitrum(arbitrum);

    out.push(b'}');
    out
}

/// Big-int (block number) fields emitted before `daoForkSupport`.
const BIG_INT_BLOCK_FIELDS: &[(&str, &str)] = &[
    ("homesteadBlock", "homesteadBlock"),
    ("daoForkBlock", "daoForkBlock"),
];

/// Big-int (block number) fields emitted after `daoForkSupport`.
const BIG_INT_BLOCK_FIELDS_AFTER_DAO: &[(&str, &str)] = &[
    ("eip150Block", "eip150Block"),
    ("eip155Block", "eip155Block"),
    ("eip158Block", "eip158Block"),
    ("byzantiumBlock", "byzantiumBlock"),
    ("constantinopleBlock", "constantinopleBlock"),
    ("petersburgBlock", "petersburgBlock"),
    ("istanbulBlock", "istanbulBlock"),
    ("muirGlacierBlock", "muirGlacierBlock"),
    ("berlinBlock", "berlinBlock"),
    ("londonBlock", "londonBlock"),
    ("arrowGlacierBlock", "arrowGlacierBlock"),
    ("grayGlacierBlock", "grayGlacierBlock"),
    ("mergeNetsplitBlock", "mergeNetsplitBlock"),
];

/// Timestamp-typed fork fields, emitted only when present in the input.
const TIME_FIELDS: &[(&str, &str)] = &[
    ("shanghaiTime", "shanghaiTime"),
    ("cancunTime", "cancunTime"),
    ("pragueTime", "pragueTime"),
    ("osakaTime", "osakaTime"),
    ("bpo1Time", "bpo1Time"),
    ("bpo2Time", "bpo2Time"),
    ("bpo3Time", "bpo3Time"),
    ("bpo4Time", "bpo4Time"),
    ("bpo5Time", "bpo5Time"),
    ("amsterdamTime", "amsterdamTime"),
    ("verkleTime", "verkleTime"),
];

/// Order-preserving JSON-fragment writer scoped to a single object body.
struct JsonWriter<'a> {
    buf: &'a mut Vec<u8>,
    first: bool,
}

impl<'a> JsonWriter<'a> {
    fn new(buf: &'a mut Vec<u8>) -> Self {
        Self { buf, first: true }
    }

    fn comma(&mut self) {
        if self.first {
            self.first = false;
        } else {
            self.buf.push(b',');
        }
    }

    fn write_key(&mut self, name: &str) {
        self.comma();
        self.buf.push(b'"');
        self.buf.extend_from_slice(name.as_bytes());
        self.buf.extend_from_slice(b"\":");
    }

    fn write_required_chain_id(&mut self, cfg: Option<&serde_json::Map<String, Value>>) {
        let chain_id = cfg
            .and_then(|m| m.get("chainId"))
            .map(value_to_decimal_int)
            .unwrap_or_else(|| "0".to_string());
        self.write_key("chainId");
        self.buf.extend_from_slice(chain_id.as_bytes());
    }

    fn write_optional_big_int(
        &mut self,
        cfg: Option<&serde_json::Map<String, Value>>,
        json_key: &str,
        name: &str,
    ) {
        let map = match cfg {
            Some(m) => m,
            None => return,
        };
        let v = match map.get(json_key) {
            Some(v) if !v.is_null() => v,
            _ => return,
        };
        let s = value_to_decimal_int(v);
        self.write_key(name);
        self.buf.extend_from_slice(s.as_bytes());
    }

    fn write_optional_uint64(
        &mut self,
        cfg: Option<&serde_json::Map<String, Value>>,
        json_key: &str,
        name: &str,
    ) {
        let map = match cfg {
            Some(m) => m,
            None => return,
        };
        let v = match map.get(json_key) {
            Some(v) if !v.is_null() => v,
            _ => return,
        };
        // Pointer-typed timestamps emit their value when non-nil; even a
        // value of 0 should appear so we keep parity with Go's encoder.
        let s = value_to_decimal_int(v);
        self.write_key(name);
        self.buf.extend_from_slice(s.as_bytes());
    }

    fn write_bool_field(&mut self, name: &str, val: bool) {
        self.write_key(name);
        self.buf
            .extend_from_slice(if val { b"true" } else { b"false" });
    }

    fn write_address_field(
        &mut self,
        cfg: Option<&serde_json::Map<String, Value>>,
        json_key: &str,
        name: &str,
        emit_zero: bool,
    ) {
        let addr = cfg
            .and_then(|m| m.get(json_key))
            .and_then(Value::as_str)
            .map(|s| s.trim_start_matches("0x").to_lowercase())
            .unwrap_or_default();
        let normalized = pad_address_lower(&addr);
        if !emit_zero && normalized == "0".repeat(40) {
            return;
        }
        self.write_key(name);
        self.buf.push(b'"');
        self.buf.extend_from_slice(b"0x");
        self.buf.extend_from_slice(normalized.as_bytes());
        self.buf.push(b'"');
    }

    fn write_raw_object(&mut self, name: &str, val: &Value) {
        // Used for value-stable JSON sub-objects (e.g. ethash struct
        // which has no fields). Writes `"name":{}` to match Go's encoder.
        self.write_key(name);
        if let Some(obj) = val.as_object() {
            if obj.is_empty() {
                self.buf.extend_from_slice(b"{}");
                return;
            }
            // Fall back to serde_json for unknown shapes (best-effort).
            let bytes = serde_json::to_vec(val).unwrap_or_else(|_| b"{}".to_vec());
            self.buf.extend_from_slice(&bytes);
        } else {
            self.buf.extend_from_slice(b"null");
        }
    }

    fn write_clique(&mut self, name: &str, val: &Value) {
        self.write_key(name);
        let map = val.as_object();
        let period = map
            .and_then(|m| m.get("period"))
            .map(value_to_decimal_int)
            .unwrap_or_else(|| "0".to_string());
        let epoch = map
            .and_then(|m| m.get("epoch"))
            .map(value_to_decimal_int)
            .unwrap_or_else(|| "0".to_string());
        self.buf.extend_from_slice(b"{\"period\":");
        self.buf.extend_from_slice(period.as_bytes());
        self.buf.extend_from_slice(b",\"epoch\":");
        self.buf.extend_from_slice(epoch.as_bytes());
        self.buf.push(b'}');
    }

    fn write_arbitrum(&mut self, arbitrum: Option<&Value>) {
        self.write_key("arbitrum");
        self.buf.push(b'{');
        let mut inner = JsonWriter::new(self.buf);
        let map = arbitrum.and_then(Value::as_object);

        // The first six fields have no `omitempty` tag, so they always
        // appear even when set to false / 0 / zero address.
        let always_bool = [
            "EnableArbOS",
            "AllowDebugPrecompiles",
            "DataAvailabilityCommittee",
        ];
        for key in always_bool {
            let v = map
                .and_then(|m| m.get(key))
                .and_then(Value::as_bool)
                .unwrap_or(false);
            inner.write_bool_field(key, v);
        }

        let initial_arbos = map
            .and_then(|m| m.get("InitialArbOSVersion"))
            .map(value_to_decimal_int)
            .unwrap_or_else(|| "0".to_string());
        inner.write_key("InitialArbOSVersion");
        inner.buf.extend_from_slice(initial_arbos.as_bytes());

        inner.write_address_field(map, "InitialChainOwner", "InitialChainOwner", true);

        let genesis_block = map
            .and_then(|m| m.get("GenesisBlockNum"))
            .map(value_to_decimal_int)
            .unwrap_or_else(|| "0".to_string());
        inner.write_key("GenesisBlockNum");
        inner.buf.extend_from_slice(genesis_block.as_bytes());

        // The remaining numeric fields use `omitempty`, so a zero value
        // is dropped to match Go's encoder.
        for json_key in ["MaxCodeSize", "MaxInitCodeSize", "MaxUncompressedBatchSize"] {
            if let Some(v) = map.and_then(|m| m.get(json_key)) {
                let n = value_to_decimal_int(v);
                if n != "0" {
                    inner.write_key(json_key);
                    inner.buf.extend_from_slice(n.as_bytes());
                }
            }
        }

        self.buf.push(b'}');
    }
}

fn value_to_decimal_int(v: &Value) -> String {
    match v {
        Value::Number(n) => {
            if let Some(u) = n.as_u64() {
                return u.to_string();
            }
            if let Some(i) = n.as_i64() {
                return i.to_string();
            }
            n.to_string()
        }
        Value::String(s) => {
            if let Some(rest) = s.strip_prefix("0x").or_else(|| s.strip_prefix("0X")) {
                return U256::from_str_radix(rest, 16)
                    .map(|x| x.to_string())
                    .unwrap_or_else(|_| "0".to_string());
            }
            s.clone()
        }
        Value::Bool(b) => (*b as u64).to_string(),
        _ => "0".to_string(),
    }
}

fn pad_address_lower(s: &str) -> String {
    let trimmed = s.trim_start_matches("0x").to_lowercase();
    if trimmed.len() >= 40 {
        return trimmed[trimmed.len() - 40..].to_string();
    }
    let mut out = String::with_capacity(40);
    for _ in 0..(40 - trimmed.len()) {
        out.push('0');
    }
    out.push_str(&trimmed);
    out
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
    fn chain_info_requires_embedded_genesis() {
        let mut chain_info = embedded_chain_info();
        chain_info
            .as_object_mut()
            .expect("chain-info object")
            .remove("genesis");

        let error = ArbChainSpecParser::parse(&chain_info.to_string())
            .expect_err("chain-info without embedded genesis must be rejected");
        assert!(error.to_string().contains("must contain embedded genesis"));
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
    }

    #[test]
    fn rejects_invalid_arbitrum_config() {
        let raw = json!({
            "config": {
                "chainId": 421614,
                "arbitrum": {
                    "EnableArbOS": true,
                    "InitialArbOSVersion": 0,
                    "InitialChainOwner": "0x0000000000000000000000000000000000000000"
                }
            },
            "alloc": {}
        })
        .to_string();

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
        let spec = ArbChainSpecParser::parse(
            &json!({
                "config": {
                    "chainId": 421614,
                    "arbitrum": {
                        "EnableArbOS": true,
                        "InitialArbOSVersion": 32,
                        "InitialChainOwner": Address::ZERO,
                        "AllowDebugPrecompiles": true
                    }
                },
                "alloc": {}
            })
            .to_string(),
        )
        .expect("parse Arbitrum chain spec");

        assert!(spec.allow_debug_precompiles());
        assert_eq!(spec.arbitrum.initial_arbos_version, 32);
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

        assert!(error.to_string().contains("no config.arbitrum section"));
    }

    #[test]
    fn allow_debug_precompiles_defaults_to_false() {
        let spec = ArbChainSpecParser::parse(
            &json!({
                "config": {
                    "chainId": 421614,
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
        .expect("parse Arbitrum chain spec");

        assert!(!spec.allow_debug_precompiles());
    }

    #[test]
    fn serialize_chain_config_matches_v10_default_layout() {
        // The byte sequence here is what gets written to chain_config
        // slots (0x...7700+) at genesis for the v10 default spec.
        let cfg = json!({
            "chainId": 421614,
            "homesteadBlock": 0,
            "daoForkSupport": true,
            "eip150Block": 0,
            "eip155Block": 0,
            "eip158Block": 0,
            "byzantiumBlock": 0,
            "constantinopleBlock": 0,
            "petersburgBlock": 0,
            "istanbulBlock": 0,
            "muirGlacierBlock": 0,
            "berlinBlock": 0,
            "londonBlock": 0,
            "depositContractAddress": "0x0000000000000000000000000000000000000000",
            "clique": {"period": 0, "epoch": 0},
            "arbitrum": {
                "EnableArbOS": true,
                "AllowDebugPrecompiles": false,
                "DataAvailabilityCommittee": false,
                "InitialArbOSVersion": 10,
                "InitialChainOwner": "0x71B61c2E250AFa05dFc36304D6c91501bE0965D8",
                "GenesisBlockNum": 0u64,
            }
        });
        let bytes = serialize_chain_config_go_style(&cfg);
        let s = std::str::from_utf8(&bytes).unwrap();

        let expected = "{\"chainId\":421614,\"homesteadBlock\":0,\"daoForkSupport\":true,\"eip150Block\":0,\"eip155Block\":0,\"eip158Block\":0,\"byzantiumBlock\":0,\"constantinopleBlock\":0,\"petersburgBlock\":0,\"istanbulBlock\":0,\"muirGlacierBlock\":0,\"berlinBlock\":0,\"londonBlock\":0,\"depositContractAddress\":\"0x0000000000000000000000000000000000000000\",\"clique\":{\"period\":0,\"epoch\":0},\"arbitrum\":{\"EnableArbOS\":true,\"AllowDebugPrecompiles\":false,\"DataAvailabilityCommittee\":false,\"InitialArbOSVersion\":10,\"InitialChainOwner\":\"0x71b61c2e250afa05dfc36304d6c91501be0965d8\",\"GenesisBlockNum\":0}}";
        assert_eq!(s, expected, "canonical chain config bytes mismatch");
        assert_eq!(bytes.len(), 549, "expected 549-byte serialization");
    }

    #[test]
    fn serialize_skips_null_and_default_fields() {
        // Pointer-typed fields with `null` should be skipped; bool fields
        // default to `false` and are skipped via Go's omitempty for bool.
        let cfg = json!({
            "chainId": 421614,
            "homesteadBlock": 0,
            "daoForkBlock": null,
            "daoForkSupport": false,
            "eip150Block": 0,
            "arbitrum": {
                "InitialArbOSVersion": 10,
            }
        });
        let bytes = serialize_chain_config_go_style(&cfg);
        let s = std::str::from_utf8(&bytes).unwrap();
        assert!(!s.contains("daoForkBlock"));
        assert!(!s.contains("daoForkSupport"));
        // Defaults still emit the 6 required Arbitrum fields.
        assert!(s.contains("\"EnableArbOS\":false"));
        assert!(s.contains("\"GenesisBlockNum\":0"));
        assert!(s.contains("\"InitialChainOwner\":\"0x0000000000000000000000000000000000000000\""));
    }

    #[test]
    fn serialize_includes_terminal_total_difficulty_when_set() {
        let cfg = json!({
            "chainId": 421614,
            "terminalTotalDifficulty": 0,
            "arbitrum": { "InitialArbOSVersion": 10 }
        });
        let bytes = serialize_chain_config_go_style(&cfg);
        let s = std::str::from_utf8(&bytes).unwrap();
        assert!(s.contains("\"terminalTotalDifficulty\":0"));
    }

    #[test]
    fn serialize_lowercases_addresses_and_strips_prefix() {
        let cfg = json!({
            "chainId": 1,
            "depositContractAddress": "0xABCDEF0000000000000000000000000000000123",
            "arbitrum": {
                "InitialChainOwner": "0xABCDEF0000000000000000000000000000000123",
            }
        });
        let bytes = serialize_chain_config_go_style(&cfg);
        let s = std::str::from_utf8(&bytes).unwrap();
        assert!(
            s.contains("\"depositContractAddress\":\"0xabcdef0000000000000000000000000000000123\"")
        );
        assert!(s.contains("\"InitialChainOwner\":\"0xabcdef0000000000000000000000000000000123\""));
    }
}
