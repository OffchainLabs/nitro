// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

mod chain_data;

pub use self::chain_data::{
    classic_tip_genesis, classic_tip_genesis_from_chain_data, locate_classic_chain_data,
};

#[cfg(test)]
mod tests {
    use alloy_consensus::Header;
    use alloy_primitives::{Address, B256};
    use reth_chainspec::EthChainSpec;
    use reth_primitives_traits::SealedHeader;
    use serde_json::json;

    use super::*;
    use crate::chainspec::{ArbChainSpec, ParentChainGenesis};

    fn arb_one_pending_chain_spec() -> ArbChainSpec {
        ArbChainSpec::pending(
            serde_json::from_value(json!({
                "chainId": 42161,
                "arbitrum": {
                    "EnableArbOS": true,
                    "InitialArbOSVersion": 6,
                    "InitialChainOwner": Address::ZERO,
                    "GenesisBlockNum": 22_207_817
                }
            }))
            .unwrap(),
            ParentChainGenesis {
                has_genesis_state: true,
                ..Default::default()
            },
        )
        .unwrap()
    }

    fn classic_tip(number: u64, hash: B256) -> SealedHeader<Header> {
        SealedHeader::new(
            Header {
                number,
                timestamp: 0x630f70f6,
                ..Default::default()
            },
            hash,
        )
    }

    #[test]
    fn classic_tip_becomes_the_stored_genesis() {
        let chain_spec = arb_one_pending_chain_spec();
        let tip_hash = B256::repeat_byte(0xa9);

        let resolved = classic_tip_genesis(&chain_spec, classic_tip(22_207_816, tip_hash))
            .expect("chain spec from Classic tip");

        assert_eq!(resolved.genesis_header().number, 22_207_816);
        assert_eq!(resolved.genesis_header().timestamp, 0x630f70f6);
        assert_eq!(
            resolved.genesis_hash(),
            tip_hash,
            "the stored Classic hash must be kept verbatim"
        );
        assert_eq!(resolved.genesis().number, Some(22_207_816));
        assert_eq!(resolved.nitro_genesis_block_number(), 22_207_817);
    }

    #[test]
    fn classic_tip_must_be_the_block_before_nitro_genesis() {
        let chain_spec = arb_one_pending_chain_spec();

        let error = classic_tip_genesis(
            &chain_spec,
            classic_tip(22_207_815, B256::repeat_byte(0xa9)),
        )
        .expect_err("wrong block must be rejected");

        assert!(error.to_string().contains("22207816"), "{error}");
    }

    #[test]
    fn locates_chain_data_shipped_with_the_export() {
        let export = tempfile::tempdir().unwrap();
        let index = export
            .path()
            .join("state")
            .join("0x152dd48")
            .join("index.json");
        std::fs::create_dir_all(index.parent().unwrap()).unwrap();
        std::fs::write(&index, b"{}").unwrap();
        assert_eq!(locate_classic_chain_data(&index), None);

        let ancient = export
            .path()
            .join("nitro")
            .join("l2chaindata")
            .join("ancient");
        std::fs::create_dir_all(&ancient).unwrap();
        std::fs::write(ancient.join("headers.cidx"), b"").unwrap();
        assert_eq!(
            locate_classic_chain_data(&index),
            Some(export.path().join("nitro").join("l2chaindata"))
        );
    }
}
