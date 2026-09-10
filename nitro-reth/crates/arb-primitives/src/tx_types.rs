// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
// Re-export from arb-alloy
pub use arb_alloy_consensus::{
    ArbTxType,
    tx::{
        ArbContractTx, ArbDepositTx, ArbInternalTx, ArbRetryTx, ArbSubmitRetryableTx,
        ArbTxEnvelope, ArbUnsignedTx,
    },
};
