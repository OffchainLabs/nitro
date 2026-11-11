// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

use std::{
    collections::HashMap,
    sync::{
        Arc,
        atomic::{AtomicU64, Ordering},
    },
    time::{Duration, Instant},
};

use alloy_consensus::{BlockHeader, TxReceipt, transaction::TxHashRef};
use alloy_primitives::{Address, B256, U256};
use arb_node::{args::RollupArgs, chainspec::ArbChainSpec, genesis::resolve_chain_spec_at};
use clap::Parser;
use eyre::{WrapErr, bail, ensure, eyre};
use reth_chainspec::EthChainSpec;
use reth_cli::chainspec::ChainSpecParser;
use reth_cli_commands::common::{
    AccessRights, CliComponentsBuilder, CliNodeComponents, CliNodeTypes, Environment,
    EnvironmentArgs,
};
use reth_cli_util::cancellation::CancellationToken;
use reth_consensus::FullConsensus;
use reth_evm::{ConfigureEvm, execute::Executor};
use reth_primitives_traits::{Account, BlockBody, GotExpected, format_gas_throughput};
use reth_provider::{
    BlockHashReader, BlockNumReader, BlockReader, ChainSpecProvider, ChangeSetReader, DBProvider,
    DatabaseProviderFactory, ReceiptProvider, StateProvider, StaticFileProviderFactory,
    StorageChangeSetReader, TransactionVariant, providers::BlockchainProvider,
};
use reth_revm::{
    database::StateProviderDatabase,
    db::{
        BundleState,
        states::reverts::{AccountInfoRevert, RevertToSlot},
    },
};
use reth_stages::stages::calculate_gas_used_from_headers;
use tokio::{sync::mpsc, task::JoinSet};
use tracing::*;

/// `arb-reth re-execute` command.
///
/// Re-execute blocks in parallel to verify historical sync correctness.
#[derive(Debug, Parser)]
pub struct Command<C: ChainSpecParser> {
    #[command(flatten)]
    env: EnvironmentArgs<C>,

    /// The height to start at. Defaults to the first block after Nitro genesis.
    #[arg(long, value_parser = clap::value_parser!(u64).range(1..))]
    from: Option<u64>,

    /// The height to end at. Defaults to the latest block.
    #[arg(long)]
    to: Option<u64>,

    /// Number of tasks to run in parallel. Defaults to the number of available CPUs.
    #[arg(long, value_parser = clap::value_parser!(u64).range(1..))]
    num_tasks: Option<u64>,

    /// Number of blocks each worker processes before grabbing the next chunk.
    #[arg(long, default_value = "5000", value_parser = clap::value_parser!(u64).range(1..))]
    blocks_per_chunk: u64,

    /// Continues with execution when an invalid block is encountered and collects these blocks.
    #[arg(long)]
    skip_invalid_blocks: bool,
}

impl<C: ChainSpecParser<ChainSpec = ArbChainSpec>> Command<C> {
    /// Execute the `re-execute` command.
    pub async fn execute<N>(
        mut self,
        components: impl CliComponentsBuilder<N>,
        runtime: reth_tasks::Runtime,
    ) -> eyre::Result<()>
    where
        N: CliNodeTypes<ChainSpec = C::ChainSpec>,
    {
        resolve_chain_spec(&mut self.env, runtime.clone()).await?;
        let min_block = first_block(self.from, self.env.chain.nitro_genesis_block_number())?;

        if self.env.db.rocksdb_block_cache_size.is_none() {
            self.env.db.rocksdb_block_cache_size = Some(4 << 30);
        }

        let Environment {
            provider_factory, ..
        } = self.env.init::<N>(AccessRights::RO, runtime)?;

        let components = components(provider_factory.chain_spec());

        let best_block = DatabaseProviderFactory::database_provider_ro(&provider_factory)?
            .best_block_number()?;
        let mut max_block = best_block;
        if let Some(to) = self.to {
            if to > best_block {
                warn!(
                    requested = to,
                    best_block,
                    "Requested --to is beyond available chain head; clamping to best block"
                );
            } else {
                max_block = to;
            }
        };

        if min_block > max_block {
            bail!("--from ({min_block}) is beyond --to ({max_block}), nothing to re-execute");
        }

        let num_tasks = self.num_tasks.unwrap_or_else(|| {
            std::thread::available_parallelism()
                .map(|parallelism| parallelism.get() as u64)
                .unwrap_or(10)
        });

        let total_gas = calculate_gas_used_from_headers(
            &provider_factory.static_file_provider(),
            min_block..=max_block,
        )?;

        let skip_invalid_blocks = self.skip_invalid_blocks;
        let blocks_per_chunk = self.blocks_per_chunk;
        let (stats_tx, mut stats_rx) = mpsc::unbounded_channel();
        let (info_tx, mut info_rx) = mpsc::unbounded_channel();
        let cancellation = CancellationToken::new();
        let _guard = cancellation.drop_guard();

        let next_block = Arc::new(AtomicU64::new(min_block));

        let mut tasks = JoinSet::new();
        for _ in 0..num_tasks {
            let provider_factory = provider_factory.clone();
            let evm_config = components.evm_config().clone();
            let consensus = components.consensus().clone();
            let stats_tx = stats_tx.clone();
            let info_tx = info_tx.clone();
            let cancellation = cancellation.clone();
            let next_block = Arc::clone(&next_block);
            tasks.spawn_blocking(move || -> eyre::Result<()> {
                let executor_lifetime = Duration::from_secs(600);
                let provider = DatabaseProviderFactory::database_provider_ro(&provider_factory)?
                    .disable_long_read_transaction_safety();
                let state_provider_factory = BlockchainProvider::new(provider_factory.clone())?;

                let db_at = |block_number: u64| -> eyre::Result<_> {
                    let provider =
                        DatabaseProviderFactory::database_provider_ro(&provider_factory)?
                            .disable_long_read_transaction_safety();
                    let hash = provider
                        .block_hash(block_number)?
                        .ok_or_else(|| eyre!("block {block_number} missing from local DB"))?;
                    Ok(StateProviderDatabase(
                        state_provider_factory
                            .state_provider_from_database(provider, hash)
                            .into_evm_state_provider(),
                    ))
                };

                loop {
                    if cancellation.is_cancelled() {
                        break;
                    }

                    let chunk_start = next_block.fetch_add(blocks_per_chunk, Ordering::Relaxed);
                    if chunk_start > max_block {
                        break;
                    }
                    let chunk_end = (chunk_start + blocks_per_chunk).min(max_block + 1);

                    let mut executor = evm_config.batch_executor(db_at(chunk_start - 1)?);
                    let mut executor_created = Instant::now();

                    'blocks: for block in chunk_start..chunk_end {
                        if cancellation.is_cancelled() {
                            break;
                        }

                        let block = provider_factory
                            .recovered_block(block.into(), TransactionVariant::NoHash)?
                            .ok_or_else(|| eyre!("block {block} missing from local DB"))?;

                        let result = match executor.execute_one(&block) {
                            Ok(result) => result,
                            Err(err) => {
                                if skip_invalid_blocks {
                                    executor = evm_config.batch_executor(db_at(block.number())?);
                                    info_tx
                                        .send((block, eyre::Report::new(err)))
                                        .map_err(results_dropped)?;
                                    continue 'blocks;
                                }
                                return Err(err.into());
                            }
                        };

                        if let Err(err) = consensus
                            .validate_block_post_execution(&block, &result, None, None)
                            .wrap_err_with(|| {
                                format!(
                                    "Failed to validate block {} {}",
                                    block.number(),
                                    block.hash()
                                )
                            })
                        {
                            let correct_receipts = provider_factory
                                .receipts_by_block(block.number().into())?
                                .ok_or_else(|| {
                                    eyre!(
                                        "receipts for block {} are missing from the local DB",
                                        block.number()
                                    )
                                })?;

                            for (index, (receipt, correct_receipt)) in
                                result.receipts.iter().zip(correct_receipts.iter()).enumerate()
                            {
                                if receipt != correct_receipt {
                                    let tx_hash = block.body().transactions()[index].tx_hash();
                                    error!(
                                        ?receipt,
                                        ?correct_receipt,
                                        index,
                                        ?tx_hash,
                                        "Invalid receipt"
                                    );
                                    let expected_gas_used = correct_receipt.cumulative_gas_used()
                                        - if index == 0 {
                                            0
                                        } else {
                                            correct_receipts[index - 1].cumulative_gas_used()
                                        };
                                    let got_gas_used = receipt.cumulative_gas_used()
                                        - if index == 0 {
                                            0
                                        } else {
                                            result.receipts[index - 1].cumulative_gas_used()
                                        };
                                    if got_gas_used != expected_gas_used {
                                        let mismatch = GotExpected {
                                            expected: expected_gas_used,
                                            got: got_gas_used,
                                        };

                                        error!(number=?block.number(), ?mismatch, "Gas usage mismatch");
                                        if skip_invalid_blocks {
                                            executor =
                                                evm_config.batch_executor(db_at(block.number())?);
                                            info_tx.send((block, err)).map_err(results_dropped)?;
                                            continue 'blocks;
                                        }
                                        return Err(err);
                                    }
                                } else {
                                    continue;
                                }
                            }

                            if skip_invalid_blocks {
                                executor = evm_config.batch_executor(db_at(block.number())?);
                                info_tx.send((block, err)).map_err(results_dropped)?;
                                continue 'blocks;
                            }
                            return Err(err);
                        }
                        stats_tx.send((block.number(), block.gas_used())).map_err(results_dropped)?;

                        if executor.size_hint() > 5_000_000
                            || executor_created.elapsed() > executor_lifetime
                        {
                            let last_block = block.number();
                            let old_executor = std::mem::replace(
                                &mut executor,
                                evm_config.batch_executor(db_at(last_block)?),
                            );
                            let bundle = old_executor.into_state().take_bundle();
                            verify_bundle_against_changesets(&provider, &bundle, last_block)?;
                            executor_created = Instant::now();
                        }
                    }

                    let bundle = executor.into_state().take_bundle();
                    verify_bundle_against_changesets(&provider, &bundle, chunk_end - 1)?;
                }

                Ok(())
            });
        }

        drop(stats_tx);
        drop(info_tx);

        let instant = Instant::now();
        let mut total_executed_blocks = 0;
        let mut total_executed_gas = 0;
        let mut latest_executed_block = None;

        let mut last_logged_gas = 0;
        let mut last_logged_blocks = 0;
        let mut last_logged_time = Instant::now();
        let mut invalid_blocks = Vec::new();

        let mut interval = tokio::time::interval(Duration::from_secs(10));

        loop {
            tokio::select! {
                Some((block_number, gas_used)) = stats_rx.recv() => {
                    total_executed_blocks += 1;
                    total_executed_gas += gas_used;
                    latest_executed_block =
                        Some(latest_executed_block.unwrap_or(block_number).max(block_number));
                }
                Some((block, err)) = info_rx.recv() => {
                    error!(?err, block=?block.num_hash(), "Invalid block");
                    invalid_blocks.push(block.num_hash());
                }
                result = tasks.join_next() => {
                    let Some(result) = result else { break };
                    match result {
                        Ok(Ok(())) => {}
                        Ok(Err(err)) => return Err(err.wrap_err("Re-execution failed")),
                        Err(err) => {
                            return Err(eyre::Report::new(err).wrap_err("Re-execution failed"))
                        }
                    }
                }
                _ = interval.tick() => {
                    let blocks_executed = total_executed_blocks - last_logged_blocks;
                    let gas_executed = total_executed_gas - last_logged_gas;

                    if blocks_executed > 0 {
                        let progress = 100.0 * total_executed_gas as f64 / total_gas as f64;
                        info!(
                            throughput=?format_gas_throughput(gas_executed, last_logged_time.elapsed()),
                            progress=format!("{progress:.2}%"),
                            ?latest_executed_block,
                            "Executed {blocks_executed} blocks"
                        );
                    }

                    last_logged_blocks = total_executed_blocks;
                    last_logged_gas = total_executed_gas;
                    last_logged_time = Instant::now();
                }
            }
        }

        if invalid_blocks.is_empty() {
            info!(
                start_block = min_block,
                end_block = max_block,
                %total_executed_blocks,
                ?latest_executed_block,
                throughput=?format_gas_throughput(total_executed_gas, instant.elapsed()),
                "Re-executed successfully"
            );
        } else {
            info!(
                start_block = min_block,
                end_block = max_block,
                %total_executed_blocks,
                ?latest_executed_block,
                invalid_block_count = invalid_blocks.len(),
                ?invalid_blocks,
                throughput=?format_gas_throughput(total_executed_gas, instant.elapsed()),
                "Re-executed with invalid blocks"
            );
        }

        Ok(())
    }
}

fn results_dropped<T>(_: mpsc::error::SendError<T>) -> eyre::Report {
    eyre!("re-execute stopped collecting results")
}

async fn resolve_chain_spec<C>(
    env: &mut EnvironmentArgs<C>,
    runtime: reth_tasks::Runtime,
) -> eyre::Result<()>
where
    C: ChainSpecParser<ChainSpec = ArbChainSpec>,
{
    let data_dir = env.datadir.clone().resolve_datadir(env.chain.chain());
    let resolution = resolve_chain_spec_at(
        &env.chain,
        &RollupArgs::default(),
        &data_dir,
        env.db.database_args(),
        runtime,
        |provider| Ok(provider.best_block_number()?),
    )
    .await
    .wrap_err("re-execute needs a datadir that stores the chain genesis, or chain-info with embedded genesis")?;
    info!(target: "reth::cli", source = %resolution.source, "Resolved chain genesis");
    env.chain = resolution.chain_spec;
    Ok(())
}

fn first_block(from: Option<u64>, nitro_genesis: u64) -> eyre::Result<u64> {
    let first = nitro_genesis + 1;
    let from = from.unwrap_or(first);
    ensure!(
        from >= first,
        "--from ({from}) is at or before Nitro genesis block {nitro_genesis}; the first block that can be re-executed is {first}"
    );
    Ok(from)
}

fn verify_bundle_against_changesets<P>(
    provider: &P,
    bundle: &BundleState,
    last_block: u64,
) -> eyre::Result<()>
where
    P: ChangeSetReader + StorageChangeSetReader,
{
    for (offset, block_reverts) in bundle.reverts.iter().rev().enumerate() {
        let block_number = last_block - offset as u64;

        let mut changeset_accounts: HashMap<Address, Option<Account>> = provider
            .account_block_changeset(block_number)?
            .into_iter()
            .map(|changeset| (changeset.address, changeset.info))
            .collect();

        let mut changeset_storage: HashMap<Address, HashMap<B256, U256>> = HashMap::new();
        for (block_number_address, entry) in provider.storage_changeset(block_number)? {
            changeset_storage
                .entry(block_number_address.address())
                .or_default()
                .insert(entry.key, entry.value);
        }

        for (address, revert) in block_reverts {
            match &revert.account {
                AccountInfoRevert::DoNothing => {
                    ensure!(
                        !changeset_accounts.contains_key(address),
                        "Block {block_number}: account {address} in changeset but revert is DoNothing",
                    );
                }
                AccountInfoRevert::DeleteIt => {
                    let changeset_info = changeset_accounts.remove(address).ok_or_else(|| {
                        eyre!("Block {block_number}: account {address} revert is DeleteIt but not in changeset")
                    })?;
                    ensure!(
                        changeset_info.is_none(),
                        "Block {block_number}: account {address} revert is DeleteIt but changeset has {changeset_info:?}",
                    );
                }
                AccountInfoRevert::RevertTo(info) => {
                    let changeset_info = changeset_accounts.remove(address).ok_or_else(|| {
                        eyre!("Block {block_number}: account {address} revert is RevertTo but not in changeset")
                    })?;
                    let revert_account = Some(Account::from(info));
                    ensure!(
                        revert_account == changeset_info,
                        "Block {block_number}: account {address} info mismatch: revert={revert_account:?} changeset={changeset_info:?}",
                    );
                }
            }

            let mut changeset_slots = changeset_storage.remove(address);
            for (slot, revert_slot) in &revert.storage {
                let slot = B256::from(*slot);
                let changeset_value = changeset_slots
                    .as_mut()
                    .and_then(|slots| slots.remove(&slot));
                match (revert_slot, changeset_value) {
                    (RevertToSlot::Destroyed, _) => {}
                    (RevertToSlot::Some(previous), Some(changeset_value)) => ensure!(
                        *previous == changeset_value,
                        "Block {block_number}: {address} slot {slot} mismatch: \
                         revert={previous} changeset={changeset_value}",
                    ),
                    (RevertToSlot::Some(_), None) => ensure!(
                        revert.wipe_storage,
                        "Block {block_number}: {address} slot {slot} in reverts but not in changeset",
                    ),
                }
            }

            if let Some(remaining) = changeset_slots.filter(|slots| !slots.is_empty()) {
                ensure!(
                    revert.wipe_storage,
                    "Block {block_number}: {address} has {} unmatched storage slots in changeset",
                    remaining.len(),
                );
            }
        }

        if let Some(address) = changeset_accounts.keys().next() {
            bail!("Block {block_number}: account {address} in changeset but not in reverts");
        }
        if let Some(address) = changeset_storage.keys().next() {
            bail!("Block {block_number}: storage of {address} in changeset but not in reverts");
        }
    }

    Ok(())
}

#[cfg(test)]
mod tests {
    use arb_chainspec::ARBITRUM_ONE_NITRO_GENESIS_BLOCK;

    use super::*;

    #[test]
    fn from_defaults_to_the_block_after_nitro_genesis() {
        assert_eq!(first_block(None, 0).unwrap(), 1);
        assert_eq!(
            first_block(None, ARBITRUM_ONE_NITRO_GENESIS_BLOCK).unwrap(),
            ARBITRUM_ONE_NITRO_GENESIS_BLOCK + 1
        );
    }

    #[test]
    fn from_at_or_before_nitro_genesis_is_rejected() {
        for from in [
            1,
            ARBITRUM_ONE_NITRO_GENESIS_BLOCK - 1,
            ARBITRUM_ONE_NITRO_GENESIS_BLOCK,
        ] {
            let error = first_block(Some(from), ARBITRUM_ONE_NITRO_GENESIS_BLOCK)
                .expect_err("block without stored parent state must be rejected");
            assert!(
                error.to_string().contains(&format!(
                    "first block that can be re-executed is {}",
                    ARBITRUM_ONE_NITRO_GENESIS_BLOCK + 1
                )),
                "{error}"
            );
        }
        assert_eq!(
            first_block(
                Some(ARBITRUM_ONE_NITRO_GENESIS_BLOCK + 5),
                ARBITRUM_ONE_NITRO_GENESIS_BLOCK
            )
            .unwrap(),
            ARBITRUM_ONE_NITRO_GENESIS_BLOCK + 5
        );
    }
}
