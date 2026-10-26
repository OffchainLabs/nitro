// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
use alloy_primitives::{Address, Keccak256, U256};
use alloy_rlp::RlpEncodable;
use arb_primitives::ArbTransactionSigned;

#[derive(Debug, Clone, RlpEncodable)]
pub struct BlockInput {
    pub block_number: u64,
    pub timestamp: u64,
    pub base_fee: u64,
    pub gas_limit: u64,
    pub txs: Vec<ArbTransactionSigned>,
}

#[derive(Debug, Clone)]
pub struct Workload {
    pub manifest_name: String,
    pub chain_id: u64,
    pub arbos_version: u64,
    pub funded_accounts: Vec<(Address, U256)>,
    pub deployed_contracts: Vec<DeployedContract>,
    pub blocks: Vec<BlockInput>,
    pub prewarm_alloc: Option<PrewarmAlloc>,
}

impl Workload {
    pub fn digest(&self, genesis: &[u8]) -> String {
        let mut hasher = Keccak256::new();
        hasher.update(alloy_rlp::encode(genesis));
        hasher.update(alloy_rlp::encode(self.chain_id));
        hasher.update(alloy_rlp::encode(self.arbos_version));
        for (address, balance) in &self.funded_accounts {
            hasher.update(alloy_rlp::encode(address));
            hasher.update(alloy_rlp::encode(balance));
        }
        hasher.update(alloy_rlp::encode(&self.deployed_contracts));
        if let Some(prewarm) = &self.prewarm_alloc {
            hasher.update(alloy_rlp::encode(prewarm));
        }
        hasher.update(alloy_rlp::encode(&self.blocks));
        format!("keccak256:{}", hex::encode(hasher.finalize()))
    }
}

#[derive(Debug, Clone, RlpEncodable)]
pub struct PrewarmAlloc {
    pub count: u64,
    pub seed: u64,
    pub balance: U256,
}

#[derive(Debug, Clone, RlpEncodable)]
pub struct DeployedContract {
    pub address: Address,
    pub runtime_code: Vec<u8>,
    pub balance: U256,
}

#[cfg(test)]
mod tests {
    use crate::capture::synthetic::generate;

    fn workload(seed: u64) -> super::Workload {
        let params = serde_json::json!({ "block_count": 1, "txs_per_block": 2, "seed": seed });
        generate("x", 421614, 30, "deposit_burst", &params).unwrap()
    }

    #[test]
    fn digest_is_stable_and_follows_inputs() {
        let genesis = b"genesis";
        let digest = workload(1).digest(genesis);
        assert!(digest.starts_with("keccak256:"), "{digest}");
        assert_eq!(workload(1).digest(genesis), digest);
        assert_ne!(workload(2).digest(genesis), digest);
        assert_ne!(workload(1).digest(b"other"), digest);
        let mut other_chain = workload(1);
        other_chain.chain_id += 1;
        assert_ne!(other_chain.digest(genesis), digest);
    }
}
