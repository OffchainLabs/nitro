// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
use alloy_evm::precompiles::{DynPrecompile, PrecompileInput};
use alloy_primitives::Address;

use crate::ArbPrecompileResult;

/// ArbBLS precompile address (0x67).
pub const ARBBLS_ADDRESS: Address = Address::new([
    0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00,
    0x00, 0x00, 0x00, 0x67,
]);

pub fn create_arbbls_precompile() -> DynPrecompile {
    crate::arb_precompile("arbbls", handler)
}

fn handler(input: PrecompileInput<'_>) -> ArbPrecompileResult {
    // ArbBLS is a deprecated precompile with no methods.
    crate::burn_all_revert(input.gas)
}
