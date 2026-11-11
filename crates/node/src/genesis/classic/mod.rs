// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

mod chain_data;
mod document;

use std::{
    collections::BTreeMap,
    fs::File,
    io::BufReader,
    path::{Path, PathBuf},
};

use ::arbos::{
    arbos_state::{arbos_from_input, initialize::initialize_retryables},
    burn::SystemBurner,
    types::ParsedInitMessage,
};
use alloy_genesis::{ChainConfig, GenesisAccount};
use alloy_primitives::{Address, U256};
use eyre::{WrapErr, ensure, eyre};
use revm::database::{EmptyDB, State, StateBuilder};
use revm_database::states::bundle_state::BundleRetention;

pub use self::chain_data::{
    classic_tip_genesis, classic_tip_genesis_from_chain_data, locate_classic_chain_data,
};
use self::document::{Account, ImportIndex, Retryable, read_values};
use super::{ArbOSInit, bundle_to_alloc, initialize_arbos_state};
use crate::{
    chainspec::{ArbChainSpec, ensure_chain_config_compatible},
    genesis::parent_chain::read_init_message_for_chain_spec,
};

pub struct ClassicImport {
    pub next_block_number: u64,
    /// ArbOS version encoded into the first Nitro block header.
    pub arbos_version: u64,
    accounts_path: PathBuf,
    generated_alloc: BTreeMap<Address, GenesisAccount>,
}

impl ClassicImport {
    pub async fn read_init_message(
        chain_spec: &ArbChainSpec,
        parent_chain_url: &str,
    ) -> eyre::Result<ParsedInitMessage> {
        read_init_message_for_chain_spec(chain_spec, Some(parent_chain_url)).await
    }

    pub fn prepare(
        chain_spec: &ArbChainSpec,
        state_import_file: &Path,
        timestamp: u64,
        init: ParsedInitMessage,
    ) -> eyre::Result<Self> {
        ensure!(
            chain_spec
                .parent_chain_genesis()
                .is_some_and(|source| source.has_genesis_state),
            "classic import requires chain-info with has-genesis-state"
        );

        let index_file = File::open(state_import_file).wrap_err_with(|| {
            format!("open state-transfer index {}", state_import_file.display())
        })?;
        let index: ImportIndex = serde_json::from_reader(BufReader::new(index_file))
            .wrap_err_with(|| {
                format!("parse state-transfer index {}", state_import_file.display())
            })?;
        ensure!(
            index.next_block_number > 0,
            "state-transfer NextBlockNumber must be greater than zero"
        );
        let index = index.resolve_paths(
            state_import_file
                .parent()
                .ok_or_else(|| eyre!("state-transfer index has no parent directory"))?,
        )?;

        let chain_config = chain_spec.chain_config();
        let arbitrum = chain_spec.arbitrum_config();
        ensure!(
            arbitrum.genesis_block_num == index.next_block_number,
            "state-transfer NextBlockNumber {} does not match GenesisBlockNum {}",
            index.next_block_number,
            arbitrum.genesis_block_num
        );

        ensure!(
            init.chain_id == U256::from(chain_config.chain_id),
            "initialization message chain id {} does not match --chain id {}",
            init.chain_id,
            chain_config.chain_id
        );
        if !init.serialized_chain_config.is_empty() {
            ensure_chain_config_compatible(
                &serde_json::from_slice::<ChainConfig>(&init.serialized_chain_config)
                    .map_err(|err| eyre!("invalid serializedChainConfig: {err}"))?,
                chain_config,
                index.next_block_number - 1,
                timestamp,
            )
            .wrap_err("--chain config is incompatible with initialization serializedChainConfig")?;
        }

        let mut retryables = Vec::new();
        read_values(&index.retryable_data_path, |retryable: Retryable| {
            retryables.push(retryable.into());
            Ok(())
        })?;

        let mut state: State<EmptyDB> = StateBuilder::new()
            .with_database(EmptyDB::default())
            .with_bundle_update()
            .build();
        initialize_arbos_state(
            &mut state,
            &init,
            chain_config.chain_id,
            arbitrum.genesis_block_num,
            arbitrum.initial_arbos_version,
            arbitrum.initial_chain_owner,
            ArbOSInit::default(),
        )
        .map_err(|err| eyre!("initialize ArbOS: {err}"))?;
        let arbos = arbos_from_input(&mut state, SystemBurner::new(None, false))
            .map_err(|err| eyre!("open initialized ArbOS state: {err}"))?;
        ensure!(
            arbos.address_table.size(&mut state)? == 0,
            "ArbOS address table must be empty before Classic import"
        );
        let mut address_slot = 0u64;
        read_values(&index.address_table_contents_path, |address: Address| {
            let (slot, _) = arbos.address_table.register(&mut state, address)?;
            ensure!(
                slot == address_slot,
                "ArbOS address table returned slot {slot}, expected {address_slot}"
            );
            address_slot += 1;
            Ok(())
        })?;
        let (balance_credits, escrow_credits) =
            initialize_retryables(&mut state, &arbos.retryable_state, retryables, timestamp)
                .map_err(|err| eyre!("import Classic retryables: {err}"))?;
        state.merge_transitions(BundleRetention::PlainState);
        let mut generated_alloc = bundle_to_alloc(&state.take_bundle());
        for (address, amount) in balance_credits.into_iter().chain(escrow_credits) {
            let account = generated_alloc.entry(address).or_default();
            account.balance = account
                .balance
                .checked_add(amount)
                .ok_or_else(|| eyre!("balance overflow for {address}"))?;
        }

        Ok(Self {
            next_block_number: index.next_block_number,
            arbos_version: arbitrum.initial_arbos_version,
            accounts_path: index.accounts_path,
            generated_alloc,
        })
    }

    /// Streams the imported accounts and generated ArbOS state.
    pub fn read_accounts(
        &self,
        mut consume: impl FnMut(Address, GenesisAccount) -> eyre::Result<()>,
    ) -> eyre::Result<usize> {
        let mut generated = self.generated_alloc.clone();
        let mut count = 0usize;
        let mut consume = |address, account: GenesisAccount| {
            if Self::is_empty_account(&account) {
                return Ok(());
            }
            count += 1;
            consume(address, account)
        };
        read_values(&self.accounts_path, |account: Account| {
            let (address, supplied) = account.into_genesis_account();
            consume(
                address,
                Self::merge_account(generated.remove(&address), supplied),
            )
        })?;
        for (address, account) in generated {
            consume(address, account)?;
        }
        Ok(count)
    }

    fn is_empty_account(account: &GenesisAccount) -> bool {
        account.balance.is_zero()
            && account.nonce.unwrap_or_default() == 0
            && account.code.as_ref().is_none_or(|code| code.is_empty())
    }

    fn merge_account(
        generated: Option<GenesisAccount>,
        mut supplied: GenesisAccount,
    ) -> GenesisAccount {
        let Some(mut generated) = generated else {
            return supplied;
        };
        generated.balance = supplied.balance;
        generated.nonce = supplied.nonce;
        if supplied.code.is_some() {
            generated.code = supplied.code.take();
        }
        let mut storage = generated.storage.take().unwrap_or_default();
        if let Some(supplied_storage) = supplied.storage.take() {
            storage.extend(supplied_storage);
        }
        generated.storage = (!storage.is_empty()).then_some(storage);
        generated
    }
}

#[cfg(test)]
mod tests {
    use std::{collections::BTreeMap, io::Write, path::Path};

    use ::arbos::{retryables::retryable_escrow_address, types::ParsedInitMessage};
    use alloy_consensus::Header;
    use alloy_genesis::GenesisAccount;
    use alloy_primitives::{Address, B256, Bytes, U256};
    use arb_chainspec::ARBITRUM_ONE_NITRO_GENESIS_BLOCK;
    use reth_chainspec::EthChainSpec;
    use reth_primitives_traits::SealedHeader;
    use serde_json::json;

    use super::{
        document::{Account, ImportIndex, read_values},
        *,
    };
    use crate::chainspec::{ArbChainSpec, ParentChainGenesis};

    #[test]
    fn streams_go_state_transfer_accounts() {
        let mut file = tempfile::NamedTempFile::new().expect("temporary file");
        write!(
            file,
            "{}",
            json!({
                "Addr": "0x1111111111111111111111111111111111111111",
                "Nonce": 7,
                "Balance": "0x2a",
                "ContractInfo": {
                    "Code": "AQID",
                    "ContractStorage": {
                        "0x0000000000000000000000000000000000000000000000000000000000000001":
                        "0x0000000000000000000000000000000000000000000000000000000000000002"
                    }
                },
                "ClassicHash": B256::ZERO
            })
        )
        .expect("write fixture");

        let mut accounts = Vec::new();
        read_values(file.path(), |account: Account| {
            accounts.push(account);
            Ok(())
        })
        .expect("read accounts");

        assert_eq!(accounts.len(), 1);
        assert_eq!(accounts[0].nonce, 7);
        assert_eq!(accounts[0].balance, U256::from(42));
        assert_eq!(accounts[0].contract_info.as_ref().unwrap().code, [1, 2, 3]);
    }

    #[test]
    fn rejects_paths_that_escape_the_export() {
        let error =
            ImportIndex::resolve_member(Path::new("/export/state"), Path::new("../accounts.json"))
                .expect_err("parent path must be rejected");
        assert!(error.to_string().contains("must stay within"));
    }

    #[test]
    fn supplied_account_overrides_fields_and_merges_generated_storage() {
        let generated = GenesisAccount {
            balance: U256::from(1),
            nonce: Some(1),
            code: Some(Bytes::from_static(&[1])),
            storage: Some(BTreeMap::from([(
                B256::repeat_byte(1),
                B256::repeat_byte(2),
            )])),
            private_key: None,
        };
        let supplied = GenesisAccount {
            balance: U256::from(9),
            nonce: Some(7),
            code: None,
            storage: Some(BTreeMap::from([(
                B256::repeat_byte(3),
                B256::repeat_byte(4),
            )])),
            private_key: None,
        };

        let merged = ClassicImport::merge_account(Some(generated), supplied);
        assert_eq!(merged.balance, U256::from(9));
        assert_eq!(merged.nonce, Some(7));
        assert_eq!(merged.code, Some(Bytes::from_static(&[1])));
        assert_eq!(merged.storage.unwrap().len(), 2);
    }

    #[test]
    fn prepares_complete_state_from_go_export_files() {
        let dir = tempfile::tempdir().expect("temporary directory");
        let chain_config = json!({
            "chainId": 42161,
            "arbitrum": {
                "EnableArbOS": true,
                "InitialArbOSVersion": 6,
                "InitialChainOwner": Address::ZERO,
                "GenesisBlockNum": 1
            }
        });
        std::fs::write(
            dir.path().join("index.json"),
            serde_json::to_vec(&json!({
                "NextBlockNumber": 1,
                "AddressTableContentsPath": "addresses.json",
                "RetryableDataPath": "retryables.json",
                "AccountsPath": "accounts.json"
            }))
            .unwrap(),
        )
        .unwrap();
        std::fs::write(dir.path().join("addresses.json"), b"").unwrap();
        std::fs::write(dir.path().join("retryables.json"), b"").unwrap();
        std::fs::write(
            dir.path().join("accounts.json"),
            serde_json::to_vec(&json!({
                "Addr": "0x1111111111111111111111111111111111111111",
                "Nonce": 7,
                "Balance": "42",
                "ContractInfo": null,
                "ClassicHash": B256::ZERO
            }))
            .unwrap(),
        )
        .unwrap();
        let chain_spec = ArbChainSpec::pending(
            serde_json::from_value(chain_config.clone()).unwrap(),
            ParentChainGenesis {
                has_genesis_state: true,
                ..Default::default()
            },
        )
        .unwrap();
        let import = ClassicImport::prepare(
            &chain_spec,
            &dir.path().join("index.json"),
            0,
            ParsedInitMessage {
                chain_id: U256::from(42161),
                initial_l1_base_fee: U256::ZERO,
                serialized_chain_config: serde_json::to_vec(&chain_config).unwrap(),
            },
        )
        .expect("prepare import");

        let address = Address::repeat_byte(0x11);
        let mut imported = None;
        let count = import
            .read_accounts(|candidate, account| {
                if candidate == address {
                    imported = Some(account);
                }
                Ok(())
            })
            .expect("stream merged state");

        assert!(count > 1, "ArbOS accounts must be included");
        assert_eq!(imported.unwrap().balance, U256::from(42));
    }

    #[test]
    fn empty_accounts_are_not_imported() {
        let dir = tempfile::tempdir().expect("temporary directory");
        let chain_config = json!({
            "chainId": 42161,
            "arbitrum": {
                "EnableArbOS": true,
                "InitialArbOSVersion": 6,
                "InitialChainOwner": Address::ZERO,
                "GenesisBlockNum": 1
            }
        });
        std::fs::write(
            dir.path().join("index.json"),
            serde_json::to_vec(&json!({
                "NextBlockNumber": 1,
                "AddressTableContentsPath": "addresses.json",
                "RetryableDataPath": "retryables.json",
                "AccountsPath": "accounts.json"
            }))
            .unwrap(),
        )
        .unwrap();
        std::fs::write(dir.path().join("addresses.json"), b"").unwrap();
        let empty_supplied = Address::repeat_byte(0x66);
        std::fs::write(
            dir.path().join("accounts.json"),
            serde_json::to_vec(&json!({
                "Addr": empty_supplied,
                "Nonce": 0,
                "Balance": "0",
                "ContractInfo": { "Code": [], "ContractStorage": null },
                "ClassicHash": B256::ZERO
            }))
            .unwrap(),
        )
        .unwrap();
        let zero_value_id = B256::repeat_byte(0x01);
        let funded_id = B256::repeat_byte(0x02);
        let expired_zero_value_id = B256::repeat_byte(0x03);
        let expired_beneficiary = Address::repeat_byte(0x33);
        let mut retryables = Vec::new();
        for (id, timeout, callvalue, beneficiary) in [
            (zero_value_id, 100u64, "0", Address::repeat_byte(0x11)),
            (funded_id, 100, "7", Address::repeat_byte(0x22)),
            (expired_zero_value_id, 0, "0", expired_beneficiary),
        ] {
            retryables.extend(
                serde_json::to_vec(&json!({
                    "Id": id,
                    "Timeout": timeout,
                    "From": Address::repeat_byte(0x44),
                    "To": Address::repeat_byte(0x55),
                    "Callvalue": callvalue,
                    "Beneficiary": beneficiary,
                    "Calldata": []
                }))
                .unwrap(),
            );
            retryables.push(b'\n');
        }
        std::fs::write(dir.path().join("retryables.json"), retryables).unwrap();
        let chain_spec = ArbChainSpec::pending(
            serde_json::from_value(chain_config.clone()).unwrap(),
            ParentChainGenesis {
                has_genesis_state: true,
                ..Default::default()
            },
        )
        .unwrap();
        let import = ClassicImport::prepare(
            &chain_spec,
            &dir.path().join("index.json"),
            50,
            ParsedInitMessage {
                chain_id: U256::from(42161),
                initial_l1_base_fee: U256::ZERO,
                serialized_chain_config: serde_json::to_vec(&chain_config).unwrap(),
            },
        )
        .expect("prepare import");

        let mut imported = BTreeMap::new();
        let count = import
            .read_accounts(|address, account| {
                imported.insert(address, account);
                Ok(())
            })
            .expect("stream merged state");
        assert_eq!(count, imported.len());

        assert!(
            !imported.contains_key(&retryable_escrow_address(zero_value_id)),
            "zero-value retryable must not create an empty escrow account"
        );
        assert!(
            !imported.contains_key(&expired_beneficiary),
            "expired zero-value retryable must not create an empty beneficiary account"
        );
        assert!(
            !imported.contains_key(&empty_supplied),
            "empty Classic accounts must not reach the state"
        );
        assert_eq!(
            imported
                .get(&retryable_escrow_address(funded_id))
                .map(|account| account.balance),
            Some(U256::from(7)),
            "funded retryable escrow must hold its callvalue"
        );
    }

    fn arb_one_pending_chain_spec() -> ArbChainSpec {
        ArbChainSpec::pending(
            serde_json::from_value(json!({
                "chainId": 42161,
                "arbitrum": {
                    "EnableArbOS": true,
                    "InitialArbOSVersion": 6,
                    "InitialChainOwner": Address::ZERO,
                    "GenesisBlockNum": ARBITRUM_ONE_NITRO_GENESIS_BLOCK
                }
            }))
            .unwrap(),
            ParentChainGenesis {
                has_genesis_state: true,
                ..Default::default()
            },
        )
        .unwrap()
    }

    fn classic_tip(number: u64, hash: B256) -> SealedHeader<Header> {
        SealedHeader::new(
            Header {
                number,
                timestamp: 0x630f70f6,
                ..Default::default()
            },
            hash,
        )
    }

    #[test]
    fn classic_tip_becomes_the_stored_genesis() {
        let chain_spec = arb_one_pending_chain_spec();
        let tip_hash = B256::repeat_byte(0xa9);

        let resolved = classic_tip_genesis(
            &chain_spec,
            classic_tip(ARBITRUM_ONE_NITRO_GENESIS_BLOCK - 1, tip_hash),
        )
        .expect("chain spec from Classic tip");

        assert_eq!(
            resolved.genesis_header().number,
            ARBITRUM_ONE_NITRO_GENESIS_BLOCK - 1
        );
        assert_eq!(resolved.genesis_header().timestamp, 0x630f70f6);
        assert_eq!(
            resolved.genesis_hash(),
            tip_hash,
            "the stored Classic hash must be kept verbatim"
        );
        assert_eq!(
            resolved.genesis().number,
            Some(ARBITRUM_ONE_NITRO_GENESIS_BLOCK - 1)
        );
        assert_eq!(
            resolved.nitro_genesis_block_number(),
            ARBITRUM_ONE_NITRO_GENESIS_BLOCK
        );
    }

    #[test]
    fn classic_tip_must_be_the_block_before_nitro_genesis() {
        let chain_spec = arb_one_pending_chain_spec();

        let error = classic_tip_genesis(
            &chain_spec,
            classic_tip(
                ARBITRUM_ONE_NITRO_GENESIS_BLOCK - 2,
                B256::repeat_byte(0xa9),
            ),
        )
        .expect_err("wrong block must be rejected");

        assert!(
            error
                .to_string()
                .contains(&(ARBITRUM_ONE_NITRO_GENESIS_BLOCK - 1).to_string()),
            "{error}"
        );
    }

    #[test]
    fn locates_chain_data_shipped_with_the_export() {
        let export = tempfile::tempdir().unwrap();
        let index = export
            .path()
            .join("state")
            .join("0x152dd48")
            .join("index.json");
        std::fs::create_dir_all(index.parent().unwrap()).unwrap();
        std::fs::write(&index, b"{}").unwrap();
        assert_eq!(locate_classic_chain_data(&index), None);

        let ancient = export
            .path()
            .join("nitro")
            .join("l2chaindata")
            .join("ancient");
        std::fs::create_dir_all(&ancient).unwrap();
        std::fs::write(ancient.join("headers.cidx"), b"").unwrap();
        assert_eq!(
            locate_classic_chain_data(&index),
            Some(export.path().join("nitro").join("l2chaindata"))
        );
    }
}
