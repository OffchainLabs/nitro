// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
mod common;

use arb_precompiles::create_arbbls_precompile;
use common::{PrecompileTest, calldata};

#[test]
fn arbbls_has_no_methods() {
    let run = PrecompileTest::new()
        .arbos_version(30)
        .arbos_state()
        .call(|_| create_arbbls_precompile(), &calldata("anything()", &[]));
    assert!(run.assert_ok().is_revert());
}
