// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

use std::{
    path::{Path, PathBuf},
    sync::Arc,
};

use alloy_consensus::Header;
use alloy_primitives::B256;
use arb_geth_freezer::Freezer;
use eyre::{WrapErr, ensure};
use reth_primitives_traits::SealedHeader;

use crate::chainspec::ArbChainSpec;

pub fn locate_classic_chain_data(state_import_file: &Path) -> Option<PathBuf> {
    state_import_file
        .ancestors()
        .map(|ancestor| ancestor.join("nitro").join("l2chaindata"))
        .find(|chain_data| chain_data.join("ancient").join("headers.cidx").is_file())
}

pub fn classic_tip_genesis_from_chain_data(
    chain_spec: &ArbChainSpec,
    chain_data: &Path,
) -> eyre::Result<Arc<ArbChainSpec>> {
    ensure!(
        chain_spec.nitro_genesis_block_number() > 0,
        "classic import requires arbitrum GenesisBlockNum greater than zero"
    );
    let mut freezer = Freezer::open(chain_data.join("ancient"))
        .wrap_err_with(|| format!("open Classic freezer from {}", chain_data.display()))?;
    let tip = freezer
        .header(chain_spec.classic_tip_or_nitro_genesis_block_number())
        .wrap_err_with(|| format!("read Classic tip block from {}", chain_data.display()))?;
    classic_tip_genesis(chain_spec, tip)
}

/// Classic headers cannot be hashed with Nitro rules, so the sealed hash is trusted.
pub fn classic_tip_genesis(
    chain_spec: &ArbChainSpec,
    tip: SealedHeader<Header>,
) -> eyre::Result<Arc<ArbChainSpec>> {
    ensure!(
        chain_spec.is_pending(),
        "classic import requires unresolved chain-info"
    );
    ensure!(
        chain_spec.nitro_genesis_block_number() > 0,
        "classic import requires arbitrum GenesisBlockNum greater than zero"
    );
    let number = chain_spec.classic_tip_or_nitro_genesis_block_number();
    ensure!(
        tip.number == number,
        "Classic tip is block {} but the block before GenesisBlockNum is {number}",
        tip.number
    );
    ensure!(
        tip.hash() != B256::ZERO,
        "Classic block {number} has no hash"
    );
    ensure!(
        tip.timestamp != 0,
        "Classic block {number} has no timestamp"
    );
    ArbChainSpec::from_stored_genesis(chain_spec.chain_config().clone(), tip)
}
