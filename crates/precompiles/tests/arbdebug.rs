// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
mod common;

use alloy_evm::precompiles::DynPrecompile;
use arb_precompiles::create_arbdebug_precompile;
use common::{PrecompileTest, calldata};

fn arbdebug(ctx: std::sync::Arc<arb_context::ArbPrecompileCtx>) -> DynPrecompile {
    create_arbdebug_precompile(ctx)
}

#[test]
fn debug_methods_revert_in_production() {
    for sig in [
        "events(uint256,bool,bytes32)",
        "eventsView()",
        "becomeChainOwner()",
        "panic()",
        "legacyError()",
    ] {
        let run = PrecompileTest::new()
            .arbos_version(30)
            .arbos_state()
            .call(arbdebug, &calldata(sig, &[]));
        assert!(
            run.assert_ok().is_revert(),
            "{sig} must revert when debug precompiles are disabled"
        );
    }
}
