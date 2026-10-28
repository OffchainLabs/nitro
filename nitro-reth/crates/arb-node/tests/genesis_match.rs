// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
//! Pins the canonical genesis header constants the parser must produce.

use alloy_primitives::{Address, B64, B256, Bytes, address, hex};
use arb_node::chainspec::ArbChainSpecParser;
use reth_chainspec::EthChainSpec;
use reth_cli::chainspec::ChainSpecParser;

fn build_chain_json(arbos_version: u64) -> String {
    nitro_chain_json(serde_json::json!({
        "config": {
            "chainId": 421614,
            "homesteadBlock": 0,
            "eip150Block": 0,
            "eip155Block": 0,
            "eip158Block": 0,
            "byzantiumBlock": 0,
            "constantinopleBlock": 0,
            "petersburgBlock": 0,
            "istanbulBlock": 0,
            "berlinBlock": 0,
            "londonBlock": 0,
            "depositContractAddress": "0x0000000000000000000000000000000000000000",
            "arbitrum": {
                "EnableArbOS": true,
                "AllowDebugPrecompiles": true,
                "DataAvailabilityCommittee": false,
                "InitialArbOSVersion": arbos_version,
                "InitialChainOwner": "0x0000000000000000000000000000000000000000",
                "GenesisBlockNum": 0u64,
            },
        },
        // Intentionally garbage values: the parser should overwrite all of these
        // with the Nitro-canonical genesis header constants.
        "nonce": "0xdeadbeef",
        "timestamp": "0x0",
        "extraData": "0x",
        "gasLimit": "0x1234",
        "difficulty": "0x9",
        "mixHash": "0x1111111111111111111111111111111111111111111111111111111111111111",
        "coinbase": "0xaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
        "baseFeePerGas": "0xabc",
        "alloc": {},
    }))
}

fn nitro_chain_json(mut genesis: serde_json::Value) -> String {
    let config = genesis
        .as_object_mut()
        .expect("genesis object")
        .shift_remove("config")
        .expect("chain config");
    let serialized_chain_config = config.to_string();
    let genesis = genesis.as_object_mut().expect("genesis object");
    genesis.insert(
        "serializedChainConfig".into(),
        serialized_chain_config.into(),
    );
    genesis.insert(
        "arbOSInit".into(),
        serde_json::json!({ "initialL1BaseFee": 50_000_000_000u64 }),
    );
    serde_json::json!({
        "chain-config": config,
        "genesis": genesis,
    })
    .to_string()
}

fn expected_mix_hash(arbos_version: u64) -> B256 {
    let mut mix = [0u8; 32];
    mix[16..24].copy_from_slice(&arbos_version.to_be_bytes());
    B256::from(mix)
}

#[test]
fn genesis_header_matches_nitro_for_arbos_v50() {
    let json = build_chain_json(50);
    let spec = ArbChainSpecParser::parse(&json).expect("parse");
    let header = spec.genesis_header();

    assert_eq!(
        header.nonce,
        B64::from(1u64.to_be_bytes()),
        "nonce should be 1 (Nitro init message marker)"
    );
    assert_eq!(
        header.gas_limit,
        1u64 << 50,
        "gasLimit should be GethBlockGasLimit"
    );
    assert_eq!(
        header.base_fee_per_gas,
        Some(100_000_000),
        "baseFee should be InitialBaseFeeWei (0.1 gwei)"
    );
    assert_eq!(header.difficulty, alloy_primitives::U256::from(1u64));
    assert_eq!(header.beneficiary, Address::ZERO);
    assert_eq!(
        header.extra_data,
        Bytes::from(vec![0u8; 32]),
        "extraData should be 32 zero bytes (SendRoot at genesis)"
    );
    assert_eq!(
        header.mix_hash,
        expected_mix_hash(50),
        "mixHash should encode ArbOS version at bytes 16..24"
    );
}

#[test]
fn genesis_header_mix_hash_encodes_version_at_byte_23() {
    for &v in &[10u64, 11, 20, 30, 31, 32, 40, 41, 50, 51, 60] {
        let json = build_chain_json(v);
        let spec = ArbChainSpecParser::parse(&json).expect("parse");
        let header = spec.genesis_header();

        let mix = header.mix_hash;
        // byte 23 should hold the LSB of version (since version <= 0xFF for now)
        assert_eq!(mix[23], (v & 0xff) as u8, "version {v} byte 23 mismatch");
        // bytes 16..24 should be the big-endian u64 of version
        let mut expected_high = [0u8; 8];
        expected_high.copy_from_slice(&v.to_be_bytes());
        assert_eq!(
            &mix[16..24],
            &expected_high,
            "version {v} bytes 16..24 mismatch"
        );
        // all other bytes must be zero at genesis
        for i in 0..16 {
            assert_eq!(mix[i], 0, "version {v} byte {i} should be zero");
        }
        for i in 24..32 {
            assert_eq!(mix[i], 0, "version {v} byte {i} should be zero");
        }
    }
}

#[test]
fn genesis_block_hash_is_deterministic_per_version() {
    // Two parses with the same chain config must produce the same hash.
    let json = build_chain_json(50);
    let spec_a = ArbChainSpecParser::parse(&json).expect("parse");
    let spec_b = ArbChainSpecParser::parse(&json).expect("parse");
    assert_eq!(spec_a.genesis_hash(), spec_b.genesis_hash());
}

#[test]
fn genesis_block_hash_varies_by_arbos_version() {
    // Different ArbOS versions must produce different genesis hashes
    // because mixHash differs. State root may or may not differ.
    let h50 = ArbChainSpecParser::parse(&build_chain_json(50))
        .expect("parse")
        .genesis_hash();
    let h60 = ArbChainSpecParser::parse(&build_chain_json(60))
        .expect("parse")
        .genesis_hash();
    assert_ne!(h50, h60, "different ArbOS versions should hash differently");
}

#[test]
fn parser_overrides_garbage_header_fields() {
    // Even with deliberately-wrong header fields in the input JSON, the parsed
    // header must use the Nitro-canonical constants. This is the safety net
    // protecting Verify mode from producing junk hashes when fixtures get
    // header fields wrong.
    let mut json = serde_json::from_str::<serde_json::Value>(&build_chain_json(50)).unwrap();
    // Make the fields even more obviously wrong.
    json["genesis"]["nonce"] = serde_json::json!("0xffffffff");
    json["genesis"]["mixHash"] =
        serde_json::json!("0xabababababababababababababababababababababababababababababababab");
    json["genesis"]["gasLimit"] = serde_json::json!("0x1");

    let spec = ArbChainSpecParser::parse(&json.to_string()).expect("parse");
    let header = spec.genesis_header();
    assert_eq!(header.nonce, B64::from(1u64.to_be_bytes()));
    assert_eq!(header.mix_hash, expected_mix_hash(50));
    assert_eq!(header.gas_limit, 1u64 << 50);
}

#[test]
fn genesis_state_root_is_non_empty_with_arbos_alloc() {
    // The injected ArbOS alloc must produce a non-empty state root, otherwise
    // we wouldn't have any ArbOS state at all.
    let json = build_chain_json(50);
    let spec = ArbChainSpecParser::parse(&json).expect("parse");
    let header = spec.genesis_header();
    let empty_root: B256 =
        hex!("56e81f171bcc55a6ff8345e692c0f86e5b48e01b996cadc001622fb5e363b421").into();
    assert_ne!(
        header.state_root, empty_root,
        "state root should not be empty"
    );
}

#[test]
fn parser_injects_arbos_sentinels() {
    let json = build_chain_json(50);
    let spec = ArbChainSpecParser::parse(&json).expect("parse");

    let arbsys = address!("0000000000000000000000000000000000000064");
    assert!(
        spec.genesis().alloc.contains_key(&arbsys),
        "alloc should contain the ArbSys sentinel"
    );
}

/// Pinning tests: parsing each captured Nitro genesis cache file plus the
/// parser's always-on injection step must produce the exact state root and
/// hash the spec fixtures pin. Regressions in storage layout, chain-config
/// serialization, FilteredTransactionsState seeding, or header overrides
/// will trip these long before the spec suite spins up the full binary.
fn assert_cache_state_root_matches(version: u64, expected_state_root: B256, expected_hash: B256) {
    let cache_path = format!(
        "{}/../arb-spec-tests/fixtures/_genesis_cache/chain412346_v{version}.json",
        env!("CARGO_MANIFEST_DIR")
    );
    let cache = std::fs::read_to_string(&cache_path).expect("read cache");
    let cache: serde_json::Value = serde_json::from_str(&cache).expect("parse cache JSON");
    let spec = ArbChainSpecParser::parse(&nitro_chain_json(cache)).expect("parse cache");
    let header = spec.genesis_header();
    assert_eq!(
        header.state_root, expected_state_root,
        "state root mismatch for v{version} cache"
    );
    assert_eq!(
        spec.genesis_hash(),
        expected_hash,
        "block hash mismatch for v{version} cache"
    );
}

// Expected state roots and block hashes pinned against Nitro
// v3.10.0-rc.10-b1cf6db running with the same chain config. These values
// were captured by booting Nitro with `--init.empty=true` for chain
// 412346 at each ArbOS version and reading `eth_getBlockByNumber("0x0")`.

#[test]
fn cache_state_root_matches_v10_baseline() {
    assert_cache_state_root_matches(
        10,
        hex!("d425eb86b27a5a4ceae5c438301cb33721bebc1bd61e8ce13ade2afd2e98186e").into(),
        hex!("7494afa12bd58d3cd38ffd7532d9967286bfe9f21df4dff22a95d1879960b32d").into(),
    );
}

#[test]
fn cache_state_root_matches_v32_baseline() {
    assert_cache_state_root_matches(
        32,
        hex!("2cc6d4bdd16580d653d2be4ec9eabf2116b8e8cc230d06e71dff340e7d618b69").into(),
        hex!("679982fc32cb754244dcebbb143aed0dc4605f880bc1a9edac2e47eb6d649d59").into(),
    );
}

#[test]
fn cache_state_root_matches_v50_baseline() {
    assert_cache_state_root_matches(
        50,
        hex!("76e063d48844f9be7f3e8c73fd8ab7ae0bbd1fba7102d61af7f4558e2a175618").into(),
        hex!("e5544442fca4856d090f0905f0826c4c4fb85297d10ddf0f4cae9cb8212d03e9").into(),
    );
}

#[test]
fn cache_state_root_matches_v60_baseline() {
    assert_cache_state_root_matches(
        60,
        hex!("9f4d8a5f0c44ef796a28a0991f29c25dfafa4f08a5437d237b6564f60bf12411").into(),
        hex!("cd9ea204ea07cfd2850511ca736828fc663cdbfb89b7276fd7f75fc747b0b67d").into(),
    );
}

#[test]
fn fresh_boot_v10_state_root_matches_nitro() {
    // Reproduces the Nitro Docker `--init.empty=true` boot for chain 421614
    // at ArbOS v10. The harness sends Nitro the chain-config JSON below, then
    // Nitro re-marshals it during init and writes it to the chain_config
    // subspace. This test checks the resulting state root and block hash
    // match what Nitro v3.10.0-rc.10 produces from that same input.
    //
    // Note: as of the version-gating fix in nitro/master (commit 8e20d6348)
    // the FilteredTransactionsState account no longer appears in the genesis
    // trie for arbos < 60 — `openFilteredTransactions` is gated by
    // ArbosVersion_TransactionFiltering (= v60). At v10 the account is
    // therefore absent.
    let cfg = serde_json::json!({
        "config": {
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
                "InitialChainOwner": "0x71b61c2e250afa05dfc36304d6c91501be0965d8",
                "GenesisBlockNum": 0u64,
            }
        },
        "alloc": {}
    });
    let spec = ArbChainSpecParser::parse(&nitro_chain_json(cfg)).expect("parse");
    let header = spec.genesis_header();
    let hash = spec.genesis_hash();

    let expected_state_root: B256 =
        hex!("856a97648b4620384242e1f8668a539136b547238821739ba9c390c50a7c3ffb").into();
    let expected_hash: B256 =
        hex!("a731172c44d43268eaafb374bb03f1320ce0dafa508153938c81a896bd576707").into();
    assert_eq!(
        header.state_root, expected_state_root,
        "state root must match Nitro Docker fresh boot (rc.10)"
    );
    assert_eq!(
        hash, expected_hash,
        "block hash must match Nitro Docker fresh boot (rc.10)"
    );

    // 15 accounts at v10: 14 v0 precompile sentinels + ArbosState.
    assert_eq!(spec.genesis().alloc.len(), 15);

    // FilteredTransactionsState account must not be present at v10.
    let filtered_tx_state: Address = address!("a4b0500000000000000000000000000000000001");
    assert!(
        !spec.genesis().alloc.contains_key(&filtered_tx_state),
        "filtered tx state account must not be present at arbos < v60",
    );
}

#[test]
fn production_sepolia_hash_unchanged() {
    let path = format!(
        "{}/../../genesis/arbitrum-sepolia.json",
        env!("CARGO_MANIFEST_DIR"),
    );
    let chain_info = std::fs::read_to_string(path).expect("read production Sepolia chain info");
    let spec = ArbChainSpecParser::parse(&chain_info).expect("parse production Sepolia chain info");
    let expected_hash: B256 =
        hex!("77194da4010e549a7028a9c3c51c3e277823be6ac7d138d0bb8a70197b5c004c").into();
    let expected_state_root: B256 =
        hex!("8647a2ae10b316ca12fbd76327fe4d64d12cb0ec664a128b0d59df15d05391be").into();
    assert_eq!(
        spec.genesis_header().state_root,
        expected_state_root,
        "production Sepolia state root must not regress"
    );
    assert_eq!(
        spec.genesis_hash(),
        expected_hash,
        "production Sepolia block hash must not regress"
    );
}

#[test]
fn production_robinhood_mainnet_hash_matches() {
    let path = format!(
        "{}/../../genesis/robinhood-mainnet.json",
        env!("CARGO_MANIFEST_DIR"),
    );
    let chain_info =
        std::fs::read_to_string(path).expect("read production Robinhood mainnet chain info");
    let spec = ArbChainSpecParser::parse(&chain_info)
        .expect("parse production Robinhood mainnet chain info");
    let expected_hash: B256 =
        hex!("aad15f3d702aaea00caf3e9bb56395efe9127bc3b31b24921abf1eee3409305c").into();
    let expected_state_root: B256 =
        hex!("bff31855ecf33b2db87febb9e571d57497a45d20d94c3024173bf82fedd44fd0").into();
    assert_eq!(
        spec.genesis_header().state_root,
        expected_state_root,
        "Robinhood mainnet state root must match the canonical block 0"
    );
    assert_eq!(
        spec.genesis_hash(),
        expected_hash,
        "Robinhood mainnet block hash must match the canonical block 0"
    );
}
