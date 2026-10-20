// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

//! Type-erased block executor for [`BlockExecutorFactory::Executor`].
//!
//! The factory must name one executor type for every `StateDB`, but
//! [`ArbBlockExecutor`](crate::ArbBlockExecutor) only works over `State<DB>`.
//! Boxing hides the inner database type behind the EVM type.
//!
//! [`BlockExecutorFactory::Executor`]: alloy_evm::block::BlockExecutorFactory::Executor

use alloy_consensus::transaction::Recovered;
use alloy_evm::{
    Evm, FromRecoveredTx, FromTxWithEncoded, RecoveredTx,
    block::{
        BlockExecutionError, BlockExecutionResult, BlockExecutor, CommitChanges, ExecutableTx,
        GasOutput, OnStateHook, TxResult,
    },
};

/// Object-safe subset of [`BlockExecutor`].
trait ErasedBlockExecutor<E: Evm, T, Receipt, Res> {
    fn apply_pre_execution_changes(&mut self) -> Result<(), BlockExecutionError>;
    fn execute_transaction_without_commit(
        &mut self,
        tx_env: E::Tx,
        tx: Recovered<&T>,
    ) -> Result<Res, BlockExecutionError>;
    fn execute_transaction_with_commit_condition(
        &mut self,
        tx_env: E::Tx,
        tx: Recovered<&T>,
        f: &mut dyn FnMut(&Res) -> CommitChanges,
    ) -> Result<Option<GasOutput>, BlockExecutionError>;
    fn commit_transaction(&mut self, output: Res) -> GasOutput;
    fn finish(self: Box<Self>) -> Result<(E, BlockExecutionResult<Receipt>), BlockExecutionError>;
    fn set_state_hook(&mut self, hook: Option<Box<dyn OnStateHook>>);
    fn evm_mut(&mut self) -> &mut E;
    fn evm(&self) -> &E;
    fn receipts(&self) -> &[Receipt];
}

impl<X: BlockExecutor> ErasedBlockExecutor<X::Evm, X::Transaction, X::Receipt, X::Result> for X {
    fn apply_pre_execution_changes(&mut self) -> Result<(), BlockExecutionError> {
        BlockExecutor::apply_pre_execution_changes(self)
    }

    fn execute_transaction_without_commit(
        &mut self,
        tx_env: <X::Evm as Evm>::Tx,
        tx: Recovered<&X::Transaction>,
    ) -> Result<X::Result, BlockExecutionError> {
        BlockExecutor::execute_transaction_without_commit(self, (tx_env, tx))
    }

    fn execute_transaction_with_commit_condition(
        &mut self,
        tx_env: <X::Evm as Evm>::Tx,
        tx: Recovered<&X::Transaction>,
        f: &mut dyn FnMut(&X::Result) -> CommitChanges,
    ) -> Result<Option<GasOutput>, BlockExecutionError> {
        BlockExecutor::execute_transaction_with_commit_condition(self, (tx_env, tx), f)
    }

    fn commit_transaction(&mut self, output: X::Result) -> GasOutput {
        BlockExecutor::commit_transaction(self, output)
    }

    fn finish(
        self: Box<Self>,
    ) -> Result<(X::Evm, BlockExecutionResult<X::Receipt>), BlockExecutionError> {
        BlockExecutor::finish(*self)
    }

    fn set_state_hook(&mut self, hook: Option<Box<dyn OnStateHook>>) {
        BlockExecutor::set_state_hook(self, hook)
    }

    fn evm_mut(&mut self) -> &mut X::Evm {
        BlockExecutor::evm_mut(self)
    }

    fn evm(&self) -> &X::Evm {
        BlockExecutor::evm(self)
    }

    fn receipts(&self) -> &[X::Receipt] {
        BlockExecutor::receipts(self)
    }
}

/// A boxed [`BlockExecutor`] whose type depends only on its EVM, transaction,
/// receipt, and result types.
pub struct ArbBoxedExecutor<'a, E: Evm, T, Receipt, Res>(
    Box<dyn ErasedBlockExecutor<E, T, Receipt, Res> + 'a>,
);

impl<'a, E: Evm, T, Receipt, Res> ArbBoxedExecutor<'a, E, T, Receipt, Res> {
    /// Boxes `executor`.
    pub fn new<X>(executor: X) -> Self
    where
        X: BlockExecutor<Evm = E, Transaction = T, Receipt = Receipt, Result = Res> + 'a,
    {
        Self(Box::new(executor))
    }
}

impl<E, T, Receipt, Res> BlockExecutor for ArbBoxedExecutor<'_, E, T, Receipt, Res>
where
    E: Evm<Tx: FromRecoveredTx<T> + FromTxWithEncoded<T>>,
    Res: TxResult<HaltReason = E::HaltReason>,
{
    type Transaction = T;
    type Receipt = Receipt;
    type Evm = E;
    type Result = Res;

    fn apply_pre_execution_changes(&mut self) -> Result<(), BlockExecutionError> {
        self.0.apply_pre_execution_changes()
    }

    fn execute_transaction_without_commit(
        &mut self,
        tx: impl ExecutableTx<Self>,
    ) -> Result<Self::Result, BlockExecutionError> {
        let (tx_env, recovered) = tx.into_parts();
        let recovered = Recovered::new_unchecked(recovered.tx(), *recovered.signer());
        self.0.execute_transaction_without_commit(tx_env, recovered)
    }

    fn execute_transaction_with_commit_condition(
        &mut self,
        tx: impl ExecutableTx<Self>,
        f: impl FnOnce(&Self::Result) -> CommitChanges,
    ) -> Result<Option<GasOutput>, BlockExecutionError> {
        // Forward so the inner executor's override (fallible commit) applies.
        let (tx_env, recovered) = tx.into_parts();
        let recovered = Recovered::new_unchecked(recovered.tx(), *recovered.signer());
        let mut f = Some(f);
        self.0
            .execute_transaction_with_commit_condition(tx_env, recovered, &mut |res| {
                f.take().expect("commit condition called once")(res)
            })
    }

    fn commit_transaction(&mut self, output: Self::Result) -> GasOutput {
        self.0.commit_transaction(output)
    }

    fn finish(
        self,
    ) -> Result<(Self::Evm, BlockExecutionResult<Self::Receipt>), BlockExecutionError> {
        self.0.finish()
    }

    fn set_state_hook(&mut self, hook: Option<Box<dyn OnStateHook>>) {
        self.0.set_state_hook(hook)
    }

    fn evm_mut(&mut self) -> &mut Self::Evm {
        self.0.evm_mut()
    }

    fn evm(&self) -> &Self::Evm {
        self.0.evm()
    }

    fn receipts(&self) -> &[Self::Receipt] {
        self.0.receipts()
    }
}
