// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

use alloy_consensus::Header;
use arb_chain_state::{BlockStateDb, OracleResolver};
use arb_wavmio::WavmioOracle;

/// Opens the state of the block the host pinned in register 0.
pub fn open_last_block<O: WavmioOracle>(oracle: O) -> BlockStateDb<OracleResolver<O>> {
    let last_block_hash = oracle.last_block_hash();
    BlockStateDb::open(OracleResolver::new(oracle), last_block_hash)
        .expect("the host must serve the block it pinned in register 0")
}

/// Everything the runner needs to see that the guest read the real chain.
pub fn report_last_block(header: &Header) {
    println!(
        "arb-replay last block: ok (number {}, state root {}, mix hash {})",
        header.number, header.state_root, header.mix_hash,
    );
}
