// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

use std::{
    collections::BTreeMap,
    fs::File,
    io::BufReader,
    path::{Path, PathBuf},
};

use ::arbos::arbos_state::initialize::InitRetryableData;
use alloy_genesis::GenesisAccount;
use alloy_primitives::{Address, B256, Bytes, U256};
use base64::{Engine as _, engine::general_purpose::STANDARD};
use eyre::{WrapErr, ensure};
use serde::{Deserialize, Deserializer};

#[derive(Debug, Deserialize)]
#[serde(rename_all = "PascalCase")]
pub(super) struct ImportIndex {
    pub(super) next_block_number: u64,
    pub(super) address_table_contents_path: PathBuf,
    pub(super) retryable_data_path: PathBuf,
    pub(super) accounts_path: PathBuf,
}

impl ImportIndex {
    pub(super) fn resolve_paths(mut self, base: &Path) -> eyre::Result<Self> {
        self.address_table_contents_path =
            Self::resolve_member(base, &self.address_table_contents_path)?;
        self.retryable_data_path = Self::resolve_member(base, &self.retryable_data_path)?;
        self.accounts_path = Self::resolve_member(base, &self.accounts_path)?;
        Ok(self)
    }

    pub(super) fn resolve_member(base: &Path, member: &Path) -> eyre::Result<PathBuf> {
        ensure!(
            !member.as_os_str().is_empty(),
            "state-transfer index contains an empty path"
        );
        ensure!(
            !member.is_absolute()
                && !member
                    .components()
                    .any(|part| matches!(part, std::path::Component::ParentDir)),
            "state-transfer path {} must stay within the index directory",
            member.display()
        );
        Ok(base.join(member))
    }
}

#[derive(Debug, Deserialize)]
#[serde(rename_all = "PascalCase")]
pub(super) struct Retryable {
    id: B256,
    timeout: u64,
    from: Address,
    to: Address,
    #[serde(deserialize_with = "alloy_serde::displayfromstr::deserialize")]
    callvalue: U256,
    beneficiary: Address,
    #[serde(deserialize_with = "deserialize_bytes")]
    calldata: Vec<u8>,
}

impl From<Retryable> for InitRetryableData {
    fn from(retryable: Retryable) -> Self {
        Self {
            id: retryable.id,
            timeout: retryable.timeout,
            from: retryable.from,
            to: (retryable.to != Address::ZERO).then_some(retryable.to),
            callvalue: retryable.callvalue,
            beneficiary: retryable.beneficiary,
            calldata: retryable.calldata,
        }
    }
}

#[derive(Debug, Deserialize)]
#[serde(rename_all = "PascalCase")]
pub(super) struct Account {
    pub(super) addr: Address,
    pub(super) nonce: u64,
    #[serde(deserialize_with = "alloy_serde::displayfromstr::deserialize")]
    pub(super) balance: U256,
    pub(super) contract_info: Option<Contract>,
    #[serde(default)]
    _classic_hash: B256,
}

impl Account {
    pub(super) fn into_genesis_account(self) -> (Address, GenesisAccount) {
        (
            self.addr,
            GenesisAccount {
                balance: self.balance,
                nonce: Some(self.nonce),
                code: self
                    .contract_info
                    .as_ref()
                    .map(|contract| Bytes::copy_from_slice(&contract.code)),
                storage: self
                    .contract_info
                    .and_then(|contract| contract.contract_storage)
                    .filter(|storage| !storage.is_empty()),
                private_key: None,
            },
        )
    }
}

#[derive(Debug, Deserialize)]
#[serde(rename_all = "PascalCase")]
pub(super) struct Contract {
    #[serde(deserialize_with = "deserialize_bytes")]
    pub(super) code: Vec<u8>,
    #[serde(default)]
    contract_storage: Option<BTreeMap<B256, B256>>,
}

#[derive(Deserialize)]
#[serde(untagged)]
enum EncodedBytes {
    Bytes(Vec<u8>),
    Base64(String),
}

fn deserialize_bytes<'de, D: Deserializer<'de>>(deserializer: D) -> Result<Vec<u8>, D::Error> {
    match Option::<EncodedBytes>::deserialize(deserializer)? {
        None => Ok(Vec::new()),
        Some(EncodedBytes::Bytes(bytes)) => Ok(bytes),
        Some(EncodedBytes::Base64(value)) => {
            STANDARD.decode(value).map_err(serde::de::Error::custom)
        }
    }
}

pub(super) fn read_values<T>(
    path: &Path,
    mut consume: impl FnMut(T) -> eyre::Result<()>,
) -> eyre::Result<()>
where
    T: for<'de> Deserialize<'de>,
{
    let file = File::open(path).wrap_err_with(|| format!("open {}", path.display()))?;
    for value in serde_json::Deserializer::from_reader(BufReader::new(file)).into_iter() {
        consume(value.wrap_err_with(|| format!("parse {}", path.display()))?)?;
    }
    Ok(())
}
