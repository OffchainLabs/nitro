// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
//! The EVM gas schedule, as plain `u64`.
//!
//! `arbutil::evm` is the canonical source and types its constants as the `Gas`
//! newtype, while precompile gas accounting (`charge_*`, the multi-gas sink)
//! is `u64` throughout. This module is the single place the newtype is opened,
//! so no constant is re-declared per file and `.0` appears once per value.
//!
//! ArbOS's own flat storage prices are not here — they live in
//! `arb_storage::gas` and are already `u64`.

use nitro_arbutil::evm as evm_gas;

/// `params.CopyGas`, per 32-byte word.
pub const COPY_WORD_GAS: u64 = evm_gas::COPY_WORD_GAS.0;

/// `params.LogGas`: the base charge for emitting a log. Equal to the per-topic
/// charge; arbutil collapses the two, since geth prices them identically.
pub const LOG_GAS: u64 = evm_gas::LOG_TOPIC_GAS.0;

/// `params.LogTopicGas`, per topic.
pub const LOG_TOPIC_GAS: u64 = evm_gas::LOG_TOPIC_GAS.0;

/// `params.LogDataGas`, per byte of log data.
pub const LOG_DATA_GAS: u64 = evm_gas::LOG_DATA_GAS.0;

/// `params.WarmStorageReadCostEIP2929`.
pub const WARM_SLOAD_GAS: u64 = evm_gas::WARM_SLOAD_GAS.0;

/// `params.ColdAccountAccessCostEIP2929`.
pub const COLD_ACCOUNT_GAS: u64 = evm_gas::COLD_ACCOUNT_GAS.0;

/// `params.ColdSloadCostEIP2929`.
pub const COLD_SLOAD_GAS: u64 = evm_gas::COLD_SLOAD_GAS.0;
