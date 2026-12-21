// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

use std::path::PathBuf;

use alloy_genesis::GenesisAccount;
use alloy_primitives::Address;
use arb_node::genesis::ClassicImport;
use eyre::ensure;
use reth_codecs::Compact;
use reth_db_common::init::DEFAULT_SOFT_LIMIT_BYTE_LEN_ACCOUNTS_CHUNK;
use reth_etl::Collector;
use tracing::info;

pub(super) struct AccountCollector(Collector<Address, GenesisAccount>);

impl AccountCollector {
    pub(super) fn collect(
        import: &ClassicImport,
        sort_file_size: usize,
        sort_directory: Option<PathBuf>,
    ) -> eyre::Result<Self> {
        let mut collector = Collector::new(sort_file_size, sort_directory);
        let count = import.read_accounts(|address, account| {
            collector.insert(address, account)?;
            Ok(())
        })?;
        info!(target: "arb::classic_import", count, "Read accounts");
        Ok(Self(collector))
    }

    pub(super) fn write_chunks(
        mut self,
        mut consume: impl FnMut(&[(Address, GenesisAccount)]) -> eyre::Result<()>,
    ) -> eyre::Result<()> {
        let mut accounts = Vec::new();
        let mut bytes = 0usize;
        let mut previous = None;
        for entry in self.0.iter()? {
            let (address, account) = entry?;
            bytes += address.len() + account.len();
            let (address, _) = Address::from_compact(&address, address.len());
            let (account, _) = GenesisAccount::from_compact(&account, account.len());
            ensure!(
                previous != Some(address),
                "state-transfer contains duplicate account {address}"
            );
            previous = Some(address);
            accounts.push((address, account));
            if bytes >= DEFAULT_SOFT_LIMIT_BYTE_LEN_ACCOUNTS_CHUNK {
                consume(&accounts)?;
                accounts.clear();
                bytes = 0;
            }
        }
        if !accounts.is_empty() {
            consume(&accounts)?;
        }
        Ok(())
    }
}
