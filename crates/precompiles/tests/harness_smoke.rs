// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
mod common;

use alloy_primitives::U256;
use arb_precompiles::create_arbsys_precompile;
use common::{PrecompileTest, calldata, decode_u256};

#[test]
fn arbsys_arb_block_number_returns_configured_block() {
    let input = calldata("arbBlockNumber()", &[]);
    let run = PrecompileTest::new()
        .arbos_version(30)
        .block_number(123_456)
        .arbos_state()
        .call(create_arbsys_precompile, &input);
    let value = decode_u256(run.output());
    assert_eq!(value, U256::from(123_456));
}
