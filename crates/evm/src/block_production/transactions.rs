// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
//! What the block loop does to one transaction: building the candidates, running
//! one, and draining the retries it scheduled.

use alloc::sync::Arc;
use core::fmt::{Debug, Display};

use alloy_consensus::{
    Header,
    transaction::{SignerRecoverable, TxHashRef},
};
use alloy_eips::eip2718::Typed2718;
use alloy_evm::{block::BlockExecutor, eth::spec::EthExecutorSpec};
use arb_chainspec::ArbitrumChainSpec;
use arb_primitives::{signed_tx::ArbTransactionSigned, tx_types::ArbTxType};
use arbos::{
    internal_tx::{build_batch_posting_report_tx, start_block_tx},
    parse_l2::{ParsedTransaction, parsed_tx_to_signed},
};
use reth_chainspec::{EthChainSpec, Hardforks};
use revm::{Database, inspector::NoOpInspector};
use revm_database::State;
use tracing::debug;

use super::{
    hooks::{BlockHooks, Phase},
    types::{BlockInput, BlockProducerError},
};
use crate::{
    build::{ArbBlockExecutor, TryCommitTransaction, is_user_tx_type},
    evm::ArbEvm,
    receipt::ArbReceiptBuilder,
};

pub(super) type Executor<'a, DB, ChainSpec> = ArbBlockExecutor<
    'a,
    ArbEvm<&'a mut State<DB>, NoOpInspector>,
    &'a Arc<ChainSpec>,
    &'a ArbReceiptBuilder,
>;

/// The transactions the block will try, in order: StartBlock, then what the message
/// carries. A parsed transaction that does not convert is left out.
pub(super) fn message_transactions(
    input: &BlockInput<'_>,
    chain_id: u64,
) -> Result<Vec<ArbTransactionSigned>, BlockProducerError> {
    let BlockInput {
        message,
        parsed,
        derived,
        ..
    } = input;
    let mut transactions = Vec::with_capacity(parsed.len() + 1);
    transactions.push(start_block_tx(chain_id, &message.message.header, derived));
    for parsed_transaction in *parsed {
        match parsed_transaction {
            // Built above rather than read back from the message.
            ParsedTransaction::InternalStartBlock { .. } => {}
            // Assembled rather than converted: its gas fields come from the batch it
            // names, not from the message alone.
            ParsedTransaction::BatchPostingReport(report) => transactions.push(
                build_batch_posting_report_tx(
                    chain_id,
                    derived.arbos_version,
                    report,
                    &message.message,
                )
                .map_err(|err| BlockProducerError::Parse(err.to_string()))?,
            ),
            other => match parsed_tx_to_signed(other, chain_id) {
                Some(signed) => transactions.push(signed),
                None => {
                    debug!(target: "block_producer", ?other, "skipping an unconvertible transaction")
                }
            },
        }
    }
    Ok(transactions)
}

/// Runs `transaction` and commits it. A rejection is charged to the block budget, as Go
/// charges every failed transaction, and returned for the caller to report.
pub(super) fn execute_transaction<ChainSpec, DB, H>(
    executor: &mut Executor<'_, DB, ChainSpec>,
    transaction: &ArbTransactionSigned,
    hooks: &mut H,
) -> Result<(), BlockProducerError>
where
    ChainSpec:
        EthExecutorSpec + EthChainSpec<Header = Header> + ArbitrumChainSpec + Hardforks + 'static,
    DB: Database + Debug,
    DB::Error: Display,
    H: BlockHooks,
{
    let recovered = match transaction.clone().try_into_recovered() {
        Ok(recovered) => recovered,
        Err(err) => {
            // The executor charges the rejections it sees itself; this one never reaches it.
            executor.deduct_failed_tx_gas(is_user_transaction(transaction));
            return Err(BlockProducerError::Execution(format!(
                "sender recovery: {err}"
            )));
        }
    };
    hooks.phase(Phase::Transaction(*transaction.tx_hash()), || {
        let result = executor
            .execute_transaction_without_commit(recovered)
            .map_err(|err| BlockProducerError::Execution(format!("execution: {err}")))?;
        executor
            .try_commit_transaction(result)
            .map_err(|err| BlockProducerError::Execution(format!("commit: {err}")))?;
        Ok(())
    })
}

/// Runs the retries the last transaction scheduled, in order. A retry scheduled by a
/// retry runs after the ones already waiting.
pub(super) fn drain_scheduled_transactions<ChainSpec, DB, H>(
    executor: &mut Executor<'_, DB, ChainSpec>,
    transactions: &mut Vec<ArbTransactionSigned>,
    hooks: &mut H,
) -> Result<(), BlockProducerError>
where
    ChainSpec:
        EthExecutorSpec + EthChainSpec<Header = Header> + ArbitrumChainSpec + Hardforks + 'static,
    DB: Database + Debug,
    DB::Error: Display,
    H: BlockHooks,
{
    while let Some(retry) = executor
        .next_scheduled_tx()
        .map_err(|err| BlockProducerError::Execution(err.to_string()))?
    {
        match execute_transaction(executor, &retry, hooks) {
            Ok(()) => {
                hooks.transaction_included(&retry);
                transactions.push(retry);
            }
            Err(err) => {
                debug!(target: "block_producer", %err, "dropped a scheduled retry");
                hooks.transaction_dropped(&retry, &err);
            }
        }
    }
    Ok(())
}

pub(super) fn is_internal_transaction(transaction: &ArbTransactionSigned) -> bool {
    transaction.ty() == ArbTxType::ArbitrumInternalTx.as_u8()
}

fn is_user_transaction(transaction: &ArbTransactionSigned) -> bool {
    is_user_tx_type(ArbTxType::from_u8(transaction.ty()).ok())
}
