// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
use alloy_primitives::{Address, U256};
use arb_primitives::tx_types::ArbTxType;

/// Inputs to the end-of-transaction fee distribution.
#[derive(Debug, Clone)]
pub struct EndTxContext {
    pub sender: Address,
    pub gas_left: u64,
    pub gas_used: u64,
    pub gas_price: U256,
    pub base_fee: U256,
    pub tx_type: ArbTxType,
    pub success: bool,
    pub refund_to: Address,
}
