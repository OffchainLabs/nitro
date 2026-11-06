// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
//! The block sequence the node and replay share.

use core::fmt::{Debug, Display};

use alloy_consensus::{Header, transaction::SignerRecoverable};
use alloy_evm::{
    EvmFactory,
    block::{BlockExecutor, BlockExecutorFactory},
    eth::spec::EthExecutorSpec,
};
use arb_chainspec::ArbitrumChainSpec;
use arb_primitives::signed_tx::ArbTransactionSigned;
use reth_chainspec::{EthChainSpec, Hardforks};
use reth_evm::ConfigureEvm;
use revm::Database;
use revm_database::State;
use tracing::debug;

use super::{
    bundle::take_block_bundle,
    hooks::{BlockHooks, Phase},
    transactions::{
        drain_scheduled_transactions, execute_transaction, is_internal_transaction,
        message_transactions,
    },
    types::{BlockInput, BlockProducerError, ExecutedBody},
};
use crate::{
    build::{TryCommitTransaction, block_execution_ctx},
    config::ArbEvmConfig,
};

/// Executes the block a message implies over `state`: the counterpart of Go's
/// `ProduceBlockAdvanced`.
pub fn produce_block<ChainSpec, DB, H>(
    evm_config: &ArbEvmConfig<ChainSpec>,
    state: &mut State<DB>,
    input: BlockInput<'_>,
    hooks: &mut H,
) -> Result<ExecutedBody, BlockProducerError>
where
    ChainSpec:
        EthExecutorSpec + EthChainSpec<Header = Header> + ArbitrumChainSpec + Hardforks + 'static,
    DB: Database + Debug,
    DB::Error: Display,
    H: BlockHooks,
{
    let chain_id = evm_config.chain_spec().chain().id();
    let evm_env = evm_config
        .evm_env(input.provisional)
        .map_err(|err| BlockProducerError::Execution(format!("evm environment: {err}")))?;
    let execution_context = block_execution_ctx(
        input.parent_hash,
        input.parent_extra_data,
        input.message.delayed_messages_read,
        // StartBlock and the message's own; a drained retry may add more.
        input.parsed.len() + 1,
    );
    let factory = evm_config.block_executor_factory();
    let evm = factory.evm_factory().create_evm(&mut *state, evm_env);
    let mut executor = factory.create_arb_executor(evm, execution_context, chain_id);
    executor.arb_ctx.l2_block_number = input.derived.number;
    executor.arb_ctx.l1_block_number = input.derived.l1_block_number;

    hooks
        .phase(Phase::PreExecution, || {
            executor.apply_pre_execution_changes()
        })
        .map_err(|err| BlockProducerError::Execution(format!("pre-exec: {err}")))?;
    for (number, hash) in input.l2_block_hashes {
        executor
            .precompile_ctx
            .block
            .cache_l2_block_hash(*number, *hash);
    }

    let candidates = message_transactions(&input, chain_id)?;
    hooks.recover_senders(&candidates);

    let mut transactions = Vec::with_capacity(candidates.len());
    for transaction in candidates {
        match execute_transaction(&mut executor, &transaction, hooks) {
            Ok(()) => {
                hooks.transaction_included(&transaction);
                transactions.push(transaction);
                drain_scheduled_transactions(&mut executor, &mut transactions, hooks)?;
            }
            Err(err) if is_internal_transaction(&transaction) => return Err(err),
            Err(err) => {
                debug!(target: "block_producer", %err, "dropped a message transaction");
                hooks.transaction_dropped(&transaction, &err);
            }
        }
    }

    let zombie_accounts = executor.zombie_accounts();
    let finalise_deleted = executor.finalise_deleted().clone();
    let (_, result) = hooks
        .phase(Phase::PostExecution, || executor.finish())
        .map_err(|err| BlockProducerError::Execution(format!("finish: {err}")))?;
    if result.receipts.len() != transactions.len() {
        return Err(BlockProducerError::Unexpected(format!(
            "{} receipts for {} transactions",
            result.receipts.len(),
            transactions.len()
        )));
    }
    let bundle = hooks.phase(Phase::Bundle, || {
        take_block_bundle(state, &finalise_deleted, &zombie_accounts)
    })?;

    Ok(ExecutedBody {
        transactions,
        receipts: result.receipts,
        gas_used: result.gas_used,
        bundle,
    })
}

/// Execute and commit an internal transaction via the block executor.
pub fn execute_and_commit_tx<E>(
    executor: &mut E,
    tx: &ArbTransactionSigned,
    label: &str,
) -> Result<(), BlockProducerError>
where
    E: TryCommitTransaction<Transaction = ArbTransactionSigned>,
{
    let recovered = tx
        .clone()
        .try_into_recovered()
        .map_err(|e| BlockProducerError::Execution(format!("{label} recovery: {e}")))?;

    let result = executor
        .execute_transaction_without_commit(recovered)
        .map_err(|e| BlockProducerError::Execution(format!("{label} execution: {e}")))?;

    executor
        .try_commit_transaction(result)
        .map_err(|e| BlockProducerError::Execution(format!("{label} commit: {e}")))?;

    Ok(())
}
