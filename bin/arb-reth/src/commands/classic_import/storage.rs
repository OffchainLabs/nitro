// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

use std::path::Path;

use alloy_genesis::GenesisAccount;
use alloy_primitives::{
    Address, B256, U256,
    map::{B256Map, HashMap},
};
use eyre::WrapErr;
use reth_db::transaction::DbTxMut;
use reth_primitives_traits::{Account, Bytecode};
use reth_provider::{
    BundleStateInit, DBProvider, ExecutionOutcome, OriginalValuesKnown, PruneCheckpointWriter,
    RevertsInit, StateWriteConfig, StateWriter, StorageSettingsCache, TrieWriter,
};
use reth_prune::{PruneCheckpoint, PruneMode, PruneSegment};
use reth_static_file_types::{SegmentRangeInclusive, StaticFileSegment};
use reth_trie::{IntermediateStateRootState, StateRoot, StateRootProgress};
use reth_trie_db::{
    DatabaseHashedCursorFactory, DatabaseStateRoot, DatabaseTrieCursorFactory, TrieTableAdapter,
    with_adapter,
};
use tracing::info;

pub(super) fn align_changeset_static_files(
    static_files_dir: &Path,
    genesis_block_number: u64,
) -> eyre::Result<()> {
    for entry in std::fs::read_dir(static_files_dir)
        .wrap_err_with(|| format!("read static files at {}", static_files_dir.display()))?
    {
        let path = entry?.path();
        if path.extension().is_some() {
            continue;
        }
        let Some((segment, range)) = path
            .file_name()
            .and_then(|name| name.to_str())
            .and_then(StaticFileSegment::parse_filename)
        else {
            continue;
        };
        if !segment.is_change_based()
            || range.start() == genesis_block_number
            || !range.contains(genesis_block_number)
        {
            continue;
        }
        let aligned = segment.filename(&range);
        let expected = segment.filename(&SegmentRangeInclusive::new(
            genesis_block_number,
            range.end(),
        ));
        for extension in ["", ".conf", ".off", ".csoff"] {
            let from = static_files_dir.join(format!("{aligned}{extension}"));
            if from.exists() {
                std::fs::rename(
                    &from,
                    static_files_dir.join(format!("{expected}{extension}")),
                )
                .wrap_err_with(|| format!("rename {}", from.display()))?;
            }
        }
        info!(
            target: "arb::classic_import",
            ?segment,
            from = aligned,
            to = expected,
            "Aligned changeset static file with the genesis block"
        );
    }
    Ok(())
}

pub(super) struct ClassicDatabaseImport<'a, Provider> {
    provider: &'a Provider,
    block_number: u64,
}

impl<'a, Provider> ClassicDatabaseImport<'a, Provider> {
    pub(super) fn new(provider: &'a Provider, block_number: u64) -> Self {
        Self {
            provider,
            block_number,
        }
    }
}

impl<Provider: StateWriter> ClassicDatabaseImport<'_, Provider> {
    pub(super) fn write_accounts<'a, 'b>(
        &self,
        accounts: impl Iterator<Item = (&'a Address, &'b GenesisAccount)>,
    ) -> eyre::Result<()> {
        let mut state_init = BundleStateInit::default();
        let mut contracts = B256Map::<Bytecode>::default();
        for (address, account) in accounts {
            let bytecode_hash = match &account.code {
                Some(code) => {
                    let bytecode = Bytecode::new_raw_checked(code.clone())
                        .map_err(|err| eyre::eyre!("invalid bytecode for {address}: {err}"))?;
                    let hash = bytecode.hash_slow();
                    contracts.insert(hash, bytecode);
                    Some(hash)
                }
                None => None,
            };
            let storage = account
                .storage
                .as_ref()
                .map(|storage| {
                    storage
                        .iter()
                        .map(|(key, value)| (*key, (U256::ZERO, U256::from_be_bytes(value.0))))
                        .collect::<B256Map<_>>()
                })
                .unwrap_or_default();
            state_init.insert(
                *address,
                (
                    None,
                    Some(Account {
                        nonce: account.nonce.unwrap_or_default(),
                        balance: account.balance,
                        bytecode_hash,
                    }),
                    storage,
                ),
            );
        }
        self.provider.write_state(
            &ExecutionOutcome::new_init(
                state_init,
                RevertsInit::default(),
                contracts,
                Vec::default(),
                self.block_number,
                Vec::new(),
            ),
            OriginalValuesKnown::Yes,
            StateWriteConfig {
                write_receipts: false,
                ..Default::default()
            },
        )?;
        Ok(())
    }
}

impl<Provider: StateWriter + PruneCheckpointWriter> ClassicDatabaseImport<'_, Provider> {
    pub(super) fn seal_history(&self) -> eyre::Result<()> {
        self.provider.write_state(
            &ExecutionOutcome::new_init(
                BundleStateInit::default(),
                HashMap::from_iter([(self.block_number, Default::default())]),
                std::iter::empty(),
                Vec::default(),
                self.block_number,
                Vec::new(),
            ),
            OriginalValuesKnown::Yes,
            StateWriteConfig {
                write_receipts: false,
                ..Default::default()
            },
        )?;
        for segment in [PruneSegment::AccountHistory, PruneSegment::StorageHistory] {
            self.provider.save_prune_checkpoint(
                segment,
                PruneCheckpoint {
                    block_number: Some(self.block_number),
                    tx_number: None,
                    prune_mode: PruneMode::Before(self.block_number + 1),
                },
            )?;
        }
        Ok(())
    }
}

impl<Provider> ClassicDatabaseImport<'_, Provider>
where
    Provider: DBProvider<Tx: DbTxMut> + TrieWriter + StorageSettingsCache,
{
    pub(super) fn state_root(&self) -> eyre::Result<B256> {
        with_adapter!(self.provider, |A| self.state_root_inner::<A>())
    }

    fn state_root_inner<A: TrieTableAdapter>(&self) -> eyre::Result<B256> {
        let mut intermediate_state: Option<IntermediateStateRootState> = None;
        loop {
            let state_root = StateRoot::<
                DatabaseTrieCursorFactory<_, A>,
                DatabaseHashedCursorFactory<_>,
            >::from_tx(self.provider.tx_ref())
            .with_intermediate_state(intermediate_state);
            match state_root.root_with_progress()? {
                StateRootProgress::Progress(state, _, updates) => {
                    self.provider.write_trie_updates(updates)?;
                    intermediate_state = Some(*state);
                }
                StateRootProgress::Complete(root, _, updates) => {
                    self.provider.write_trie_updates(updates)?;
                    return Ok(root);
                }
            }
        }
    }
}
