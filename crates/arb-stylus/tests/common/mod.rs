// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
//! Shared fixtures for arb-stylus integration tests.

// Each test target compiles its own copy and uses a subset.
#![allow(dead_code)]

use std::collections::HashMap;

use alloy_primitives::{Address, B256, Log, U256};
use arb_stylus::evm_api_impl::{JournalAccess, SStoreInfo};
use arbos::programs::types::EvmData;

/// An `EvmData` with everything zeroed but the ArbOS version.
pub fn evm_data_stub(arbos_version: u64) -> EvmData {
    EvmData {
        arbos_version,
        block_basefee: B256::ZERO,
        chain_id: 0,
        block_coinbase: Address::ZERO,
        block_gas_limit: 0,
        block_number: 0,
        block_timestamp: 0,
        contract_address: Address::ZERO,
        module_hash: B256::ZERO,
        msg_sender: Address::ZERO,
        msg_value: B256::ZERO,
        tx_gas_price: B256::ZERO,
        tx_origin: Address::ZERO,
        reentrant: 0,
        storage_cache_limit: 0,
        cached: false,
        tracing: false,
    }
}

/// In-memory [`JournalAccess`] backing a real `StylusEvmApi` in tests:
/// `sload`/`sstore` run over a single-account map (always warm), recording
/// `sstore` keys in call order; everything else is unreachable.
#[derive(Default)]
pub struct MockJournal {
    pub storage: HashMap<U256, U256>,
    /// Keys passed to `sstore`, in call order.
    pub sstores: Vec<U256>,
}

impl JournalAccess for MockJournal {
    fn sload(&mut self, _addr: Address, key: U256) -> eyre::Result<(U256, bool)> {
        Ok((self.storage.get(&key).copied().unwrap_or_default(), false))
    }

    fn sstore(&mut self, _addr: Address, key: U256, value: U256) -> eyre::Result<SStoreInfo> {
        self.sstores.push(key);
        let present = self.storage.insert(key, value).unwrap_or_default();
        Ok(SStoreInfo {
            is_cold: false,
            original_value: present,
            present_value: present,
            new_value: value,
        })
    }

    fn tload(&mut self, _addr: Address, _key: U256) -> U256 {
        unreachable!()
    }
    fn tstore(&mut self, _addr: Address, _key: U256, _value: U256) {
        unreachable!()
    }
    fn log(&mut self, _log: Log) {
        unreachable!()
    }
    fn account_balance(&mut self, _addr: Address) -> eyre::Result<(U256, bool)> {
        unreachable!()
    }
    fn account_code(&mut self, _addr: Address) -> eyre::Result<(Vec<u8>, bool)> {
        unreachable!()
    }
    fn account_codehash(&mut self, _addr: Address) -> eyre::Result<(B256, bool)> {
        unreachable!()
    }
    fn address_in_access_list(&self, _addr: Address) -> bool {
        unreachable!()
    }
    fn add_address_to_access_list(&mut self, _addr: Address) {
        unreachable!()
    }
    fn is_account_empty(&mut self, _addr: Address) -> eyre::Result<bool> {
        unreachable!()
    }
}
