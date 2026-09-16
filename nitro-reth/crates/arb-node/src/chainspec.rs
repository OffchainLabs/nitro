// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
//! Chain spec parser that constructs Nitro genesis state for Arbitrum specs.

use std::{path::Path, sync::Arc};

use alloy_genesis::Genesis;
use alloy_primitives::U256;
use eyre::eyre;
use reth_chainspec::ChainSpec;
use reth_cli::chainspec::ChainSpecParser;
use reth_ethereum_cli::chainspec::EthereumChainSpecParser;
use serde_json::Value;

use crate::genesis::{self, build_genesis};

/// Default initial L1 base fee when no override is provided (50 gwei).
const DEFAULT_INITIAL_L1_BASE_FEE_WEI: u64 = 50_000_000_000;

#[derive(Debug, Clone, Default)]
#[non_exhaustive]
pub struct ArbChainSpecParser;

impl ChainSpecParser for ArbChainSpecParser {
    type ChainSpec = ChainSpec;

    const SUPPORTED_CHAINS: &'static [&'static str] = EthereumChainSpecParser::SUPPORTED_CHAINS;

    fn parse(s: &str) -> eyre::Result<Arc<ChainSpec>> {
        if EthereumChainSpecParser::SUPPORTED_CHAINS.contains(&s) {
            return EthereumChainSpecParser::parse(s);
        }

        let raw = if Path::new(s).exists() {
            std::fs::read_to_string(s).map_err(|e| eyre!("read chain spec {s}: {e}"))?
        } else {
            s.to_string()
        };

        let value: Value =
            serde_json::from_str(&raw).map_err(|e| eyre!("parse chain spec JSON: {e}"))?;

        if value.pointer("/config/arbitrum").is_some() {
            let serialized_chain_config = value
                .get("config")
                .map(serialize_chain_config_go_style)
                .ok_or_else(|| eyre!("chain spec has no config"))?;
            let arbos_init = parse_arbos_init(&value);
            let genesis: Genesis = serde_json::from_value(value)
                .map_err(|err| eyre!("parse chain spec genesis: {err}"))?;
            let genesis = build_genesis(
                genesis,
                serialized_chain_config,
                U256::from(DEFAULT_INITIAL_L1_BASE_FEE_WEI),
                arbos_init,
            )?;
            return Ok(Arc::new(ChainSpec::from_genesis(genesis)));
        }

        EthereumChainSpecParser::parse(&raw)
    }
}

/// Returns the `AllowDebugPrecompiles` flag declared in the chain spec's
/// `config.arbitrum` section, defaulting to `false`.
pub fn allow_debug_precompiles(chain_spec: &ChainSpec) -> bool {
    chain_spec
        .genesis()
        .config
        .extra_fields
        .get_deserialized::<serde_json::Value>("arbitrum")
        .and_then(|v| v.ok())
        .and_then(|arb| arb.get("AllowDebugPrecompiles").and_then(Value::as_bool))
        .unwrap_or(false)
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
