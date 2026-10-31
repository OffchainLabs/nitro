// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
//! Re-execute blocks from the local archive in parallel.
//!
//! Mirrors `reth re-execute` (CLI, defaults, work-stealing, validation,
//! diagnostics, and `--skip-invalid-blocks` resuming from the invalid block's
//! stored post-state). Two structural differences: `BundleRetention::PlainState`
//! retains plain state without per-block reverts so memory scales with
//! unique cells touched; and the per-chunk executor lives for the chunk's
//! full range, recreated only after an invalid block.

use std::{
    sync::{
        Arc,
        atomic::{AtomicU64, Ordering},
    },
    time::{Duration, Instant},
};

use alloy_consensus::{BlockHeader, TxReceipt, transaction::TxHashRef};
use clap::Parser;
use eyre::{WrapErr, ensure, eyre};
use reth_chainspec::{EthChainSpec, EthereumHardforks, Hardforks};
use reth_cli::chainspec::ChainSpecParser;
use reth_cli_commands::common::{
    AccessRights, CliComponentsBuilder, CliNodeComponents, CliNodeTypes, Environment,
    EnvironmentArgs,
};
use reth_cli_util::cancellation::CancellationToken;
use reth_consensus::FullConsensus;
use reth_evm::{ConfigureEvm, block::BlockExecutor, execute::BlockExecutionError};
use reth_primitives_traits::{BlockBody, GotExpected, format_gas_throughput};
use reth_provider::{
    BlockHashReader, BlockNumReader, BlockReader, ChainSpecProvider, DBProvider,
    DatabaseProviderFactory, HeaderProvider, ReceiptProvider, StateProvider, TransactionVariant,
    providers::BlockchainProvider,
};
use reth_revm::database::StateProviderDatabase;
use revm_database::{State, states::bundle_state::BundleRetention};
use tokio::{sync::mpsc, task::JoinSet};
use tracing::*;

/// `arb-reth re-execute` command.
///
/// Re-execute blocks in parallel to verify historical sync correctness.
#[derive(Debug, Parser)]
pub struct Command<C: ChainSpecParser> {
    #[command(flatten)]
    env: EnvironmentArgs<C>,

    /// The height to start at.
    #[arg(long, default_value = "1")]
    from: u64,

    /// The height to end at. Defaults to the latest block.
    #[arg(long)]
    to: Option<u64>,

    /// Number of tasks to run in parallel. Defaults to the number of available CPUs.
    #[arg(long)]
    num_tasks: Option<u64>,

    /// Number of blocks each worker processes before grabbing the next chunk.
    #[arg(long, default_value = "5000")]
    blocks_per_chunk: u64,

    /// Continues with execution when an invalid block is encountered and collects these blocks.
    #[arg(long)]
    skip_invalid_blocks: bool,
}

impl<C: ChainSpecParser> Command<C> {
    pub(crate) fn chain_spec(&self) -> &C::ChainSpec {
        &self.env.chain
    }
}

impl<C: ChainSpecParser<ChainSpec: EthChainSpec + Hardforks + EthereumHardforks>> Command<C> {
    pub async fn execute<N>(
        self,
        components: impl CliComponentsBuilder<N>,
        runtime: reth_tasks::Runtime,
    ) -> eyre::Result<()>
    where
        N: CliNodeTypes<ChainSpec = C::ChainSpec>,
    {
        let Environment {
            provider_factory, ..
        } = self.env.init::<N>(AccessRights::RO, runtime)?;

        let components = components(provider_factory.chain_spec());

        let min_block = self.from;
        ensure!(min_block > 0, "--from must be at least 1");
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

        let num_tasks = self.num_tasks.unwrap_or_else(|| {
            std::thread::available_parallelism()
                .map(|n| n.get() as u64)
                .unwrap_or(10)
        });

        let total_gas = {
            let provider = DatabaseProviderFactory::database_provider_ro(&provider_factory)?;
            provider
                .headers_range(min_block..=max_block)?
                .into_iter()
                .map(|h| h.gas_used())
                .sum::<u64>()
        };

        let skip_invalid_blocks = self.skip_invalid_blocks;
        let blocks_per_chunk = self.blocks_per_chunk;
        let (stats_tx, mut stats_rx) = mpsc::unbounded_channel();
        let (info_tx, mut info_rx) = mpsc::unbounded_channel();
        let cancellation = CancellationToken::new();
        let _guard = cancellation.drop_guard();

        // Shared counter for work stealing: workers atomically grab the next chunk of blocks.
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
                let state_provider_factory = BlockchainProvider::new(provider_factory.clone())?;
                loop {
                    if cancellation.is_cancelled() {
                        break;
                    }

                    // Atomically grab the next chunk of blocks.
                    let chunk_start = next_block.fetch_add(blocks_per_chunk, Ordering::Relaxed);
                    if chunk_start >= max_block {
                        break;
                    }
                    let chunk_end = (chunk_start + blocks_per_chunk).min(max_block);

                    let post_state_at = |block_number: u64| -> eyre::Result<_> {
                        // A chunk can outlive MDBX's read-transaction timeout; the DB is read-only.
                        let provider =
                            DatabaseProviderFactory::database_provider_ro(&provider_factory)?
                                .disable_long_read_transaction_safety();
                        let hash = provider.block_hash(block_number)?.ok_or_else(|| {
                            eyre!("block {block_number} missing from local DB")
                        })?;
                        let state_provider = state_provider_factory
                            .state_provider_from_database(provider, hash)
                            .into_evm_state_provider();
                        Ok(State::builder()
                            .with_database(StateProviderDatabase(state_provider))
                            .with_bundle_update()
                            .build())
                    };
                    let mut state = post_state_at(chunk_start - 1)?;

                    'blocks: for block in chunk_start..chunk_end {
                        if cancellation.is_cancelled() {
                            break;
                        }

                        let block = provider_factory
                            .recovered_block(block.into(), TransactionVariant::NoHash)?
                            .ok_or_else(|| eyre!("block {block} missing from local DB"))?;

                        let exec_result = evm_config
                            .executor_for_block(&mut state, &block)
                            .map_err(BlockExecutionError::other)
                            .and_then(|exec| exec.execute_block(block.transactions_recovered()));

                        let result = match exec_result {
                            Ok(result) => result,
                            Err(err) => {
                                if skip_invalid_blocks {
                                    state = post_state_at(block.number())?;
                                    let _ = info_tx.send((block, eyre::Report::new(err)));
                                    continue 'blocks;
                                }
                                return Err(err.into());
                            }
                        };
                        state.merge_transitions(BundleRetention::PlainState);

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

                            for (i, (receipt, correct_receipt)) in
                                result.receipts.iter().zip(correct_receipts.iter()).enumerate()
                            {
                                if receipt != correct_receipt {
                                    let tx_hash = block.body().transactions()[i].tx_hash();
                                    error!(
                                        ?receipt,
                                        ?correct_receipt,
                                        index = i,
                                        ?tx_hash,
                                        "Invalid receipt"
                                    );
                                    let expected_gas_used = correct_receipt.cumulative_gas_used()
                                        - if i == 0 {
                                            0
                                        } else {
                                            correct_receipts[i - 1].cumulative_gas_used()
                                        };
                                    let got_gas_used = receipt.cumulative_gas_used()
                                        - if i == 0 {
                                            0
                                        } else {
                                            result.receipts[i - 1].cumulative_gas_used()
                                        };
                                    if got_gas_used != expected_gas_used {
                                        let mismatch = GotExpected {
                                            expected: expected_gas_used,
                                            got: got_gas_used,
                                        };

                                        error!(number=?block.number(), ?mismatch, "Gas usage mismatch");
                                        if skip_invalid_blocks {
                                            state = post_state_at(block.number())?;
                                            let _ = info_tx.send((block, err));
                                            continue 'blocks;
                                        }
                                        return Err(err);
                                    }
                                } else {
                                    continue;
                                }
                            }

                            if skip_invalid_blocks {
                                state = post_state_at(block.number())?;
                                let _ = info_tx.send((block, err));
                                continue 'blocks;
                            }
                            return Err(err);
                        }
                        let _ = stats_tx.send(block.gas_used());
                    }
                }

                Ok(())
            });
        }

        drop(stats_tx);
        drop(info_tx);

        let instant = Instant::now();
        let mut total_executed_blocks = 0;
        let mut total_executed_gas = 0;

        let mut last_logged_gas = 0;
        let mut last_logged_blocks = 0;
        let mut last_logged_time = Instant::now();
        let mut invalid_blocks = Vec::new();

        let mut interval = tokio::time::interval(Duration::from_secs(10));

        loop {
            tokio::select! {
                Some(gas_used) = stats_rx.recv() => {
                    total_executed_blocks += 1;
                    total_executed_gas += gas_used;
                }
                Some((block, err)) = info_rx.recv() => {
                    error!(?err, block=?block.num_hash(), "Invalid block");
                    invalid_blocks.push(block.num_hash());
                }
                result = tasks.join_next() => {
                    if let Some(result) = result {
                        if matches!(result, Err(_) | Ok(Err(_))) {
                            error!(?result);
                            return Err(eyre!("Re-execution failed: {result:?}"));
                        }
                    } else {
                        break;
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
                throughput=?format_gas_throughput(total_executed_gas, instant.elapsed()),
                "Re-executed successfully"
            );
        } else {
            info!(
                start_block = min_block,
                end_block = max_block,
                %total_executed_blocks,
                invalid_block_count = invalid_blocks.len(),
                ?invalid_blocks,
                throughput=?format_gas_throughput(total_executed_gas, instant.elapsed()),
                "Re-executed with invalid blocks"
            );
        }

        Ok(())
    }
}
