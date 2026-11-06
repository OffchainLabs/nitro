// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
//! Executing the derived block over preimage-backed state.

use core::{convert::Infallible, fmt::Debug};

use alloy_consensus::Header;
use alloy_evm::{
    EvmFactory,
    block::{BlockExecutor, BlockExecutorFactory},
};
use alloy_primitives::{Address, B256};
use arb_chain_state::{BlockStateDb, PreimageResolver};
use arb_evm::{
    block_production::{execute_and_commit_tx, take_block_bundle},
    build::block_execution_ctx,
    config::ArbEvmConfig,
};
use arb_primitives::{ArbReceipt, signed_tx::ArbTransactionSigned};
use arb_state_root::{post_state, state_root};
use arbos::{
    header::{BlockDerivation, ExecutionOutcome, SlotReader, finalize_block},
    internal_tx::{build_batch_posting_report_tx, start_block_tx},
    parse_l2::{
        ParsedL2Message, ParsedTransaction, parse_incoming_transactions, parsed_tx_to_signed,
    },
    types::MessageWithMetadata,
};
use reth_evm::ConfigureEvm;
use reth_primitives_traits::SealedHeader;
use revm::database::{BundleState, State, StateBuilder};

use crate::chain_spec::ReplayChainSpec;

/// What executing the block produced: the sealed header and everything under it.
pub struct ExecutedBlock {
    pub header: SealedHeader<Header>,
    pub transactions: Vec<ArbTransactionSigned>,
    pub receipts: Vec<ArbReceipt>,
    pub bundle: BundleState,
    pub send_root: B256,
}

/// A [`SlotReader`] over `db`, for the readers in `arbos::header`.
pub fn slot_reader<R: PreimageResolver>(
    db: &BlockStateDb<R>,
) -> impl SlotReader<Error = Infallible> + '_ {
    move |address: Address, slot: B256| {
        let value = db
            .storage_at(address, slot)
            .expect("the host must serve the slots replay reads before execution");
        Ok((!value.is_zero()).then_some(value))
    }
}

/// Runs the block the parent and the message imply, and finalizes its header.
///
/// The numbered steps are the block-production sequence; the node runs the same one,
/// reaching each step through its own infrastructure. Where the two agree outright the
/// step is a single call into `arbos`/`arb-evm` (NIT-5621); what is still spelled out
/// here is what genuinely differs.
pub fn execute_block<R: PreimageResolver + Debug>(
    db: BlockStateDb<R>,
    parent_header: &Header,
    provisional: Header,
    derived: &BlockDerivation,
    message: &MessageWithMetadata,
    chain_spec: &ReplayChainSpec,
) -> ExecutedBlock {
    // Step 1: The EVM config, built from the chain spec as the node builds it.
    let evm_config = ArbEvmConfig::with_allow_debug_precompiles(
        chain_spec.spec.clone(),
        chain_spec.arbitrum.allow_debug_precompiles,
    );
    let chain_id = chain_spec.spec.chain.id();

    // Step 2: The EVM environment.
    let evm_env = evm_config
        .evm_env(&provisional)
        .expect("ArbEvmConfig::evm_env is infallible for a well-formed header");

    // Step 3: The state the block executes over. The node layers this over a
    // provider; replay's reads bottom out in the preimage oracle.
    let mut state: State<BlockStateDb<R>> = StateBuilder::new()
        .with_database(db)
        .with_bundle_update()
        .build();

    // Step 4: The transactions. The node is handed them already parsed. A fault
    // the canonical chain tolerates yields an empty block; one the node refuses
    // to build cannot be replayed either.
    let parsed = match parse_incoming_transactions(&message.message) {
        ParsedL2Message::Transactions(parsed) => parsed,
        ParsedL2Message::EmptyBlock(_) => vec![],
        ParsedL2Message::NoBlock(reason) => panic!("cannot process block: {reason}"),
    };

    // Step 5: The execution context.
    let execution_context = block_execution_ctx(
        provisional.parent_hash,
        &parent_header.extra_data,
        message.delayed_messages_read,
        // StartBlock and the message's own; a drained retry may add more.
        parsed.len() + 1,
    );

    // Step 6: The executor, and the Arbitrum-specific context the node sets by hand.
    let evm = evm_config
        .block_executor_factory()
        .evm_factory()
        .create_evm(&mut state, evm_env);
    let mut executor =
        evm_config
            .block_executor_factory()
            .create_arb_executor(evm, execution_context, chain_id);
    executor.arb_ctx.l2_block_number = derived.number;
    executor.arb_ctx.l1_block_number = derived.l1_block_number;

    executor
        .apply_pre_execution_changes()
        .expect("pre-execution changes");

    // Step 7: The StartBlock internal transaction, always first.
    let mut transactions = Vec::with_capacity(parsed.len() + 1);
    let start_block = start_block_tx(chain_id, &message.message.header, derived);
    execute_and_commit_tx(&mut executor, &start_block, "StartBlock").expect("StartBlock");
    transactions.push(start_block);

    // Step 8: The dispatch loop. The node parallelizes sender recovery; replay has
    // one thread, so this is the serial form.
    for parsed_tx in &parsed {
        let (signed, built_here) = match parsed_tx {
            // Already in the block: Step 7 built it rather than reading it back.
            ParsedTransaction::InternalStartBlock { .. } => continue,
            // The one kind that is assembled rather than converted, because its gas
            // fields come from the batch it names, not from the message alone.
            ParsedTransaction::BatchPostingReport(report) => (
                build_batch_posting_report_tx(
                    chain_id,
                    derived.arbos_version,
                    report,
                    &message.message,
                )
                .expect("the report must carry the gas data its block was priced with"),
                true,
            ),
            other => (
                parsed_tx_to_signed(other, chain_id)
                    .unwrap_or_else(|| panic!("{other:?} is built by the producer, not converted")),
                false,
            ),
        };
        match execute_and_commit_tx(&mut executor, &signed, "message transaction") {
            Ok(()) => transactions.push(signed),
            Err(err) if built_here => panic!("the batch posting report must apply: {err}"),
            Err(err) => println!("arb-replay dropped a message transaction: {err}"),
        }

        // Step 9: The retries this transaction scheduled, run directly behind it.
        while let Some(retry) = executor
            .next_scheduled_tx()
            .expect("the executor's queue must hold decodable retries the host can serve")
        {
            match execute_and_commit_tx(&mut executor, &retry, "scheduled retry") {
                Ok(()) => transactions.push(retry),
                Err(err) => println!("arb-replay dropped a scheduled retry: {err}"),
            }
        }
    }

    let zombie_accounts = executor.zombie_accounts();
    let finalise_deleted = executor.finalise_deleted().clone();

    let (_, execution_result) = executor.finish().expect("finish");
    let gas_used = execution_result.gas_used;
    let receipts = execution_result.receipts;

    assert_eq!(
        receipts.len(),
        transactions.len(),
        "every receipt must belong to a transaction the block kept"
    );

    let bundle = take_block_bundle(&mut state, &finalise_deleted, &zombie_accounts)
        .expect("the bundle the block produced must finalize");

    let post_state = post_state(&bundle);
    let post_state_root = state_root(
        state.database.resolver(),
        parent_header.state_root,
        &post_state,
    )
    .expect("the host must serve the trie nodes the new root needs");

    let (header, send_root) = finalize_block(
        provisional,
        &parent_header.extra_data,
        &bundle,
        slot_reader(&state.database),
        message.message.header.poster,
        &ExecutionOutcome::new(&transactions, &receipts, gas_used, post_state_root),
    )
    .expect("should finalize block");

    ExecutedBlock {
        header: SealedHeader::seal_slow(header),
        transactions,
        receipts,
        bundle,
        send_root,
    }
}

#[cfg(test)]
mod tests {
    use std::collections::BTreeSet;

    use alloy_consensus::{TxReceipt, transaction::TxHashRef};
    use alloy_primitives::U256;
    use arb_chain_state::OracleResolver;
    use arb_primitives::signed_tx::ArbTypedTransaction;
    use arb_storage::ARBOS_STATE_ADDRESS;
    use arb_test_utils::{
        ChainFixture, ChainFixtureBuilder,
        chain::{CHAIN_ID, DEPOSIT_VALUE, RECIPIENT, SENDER_BALANCE, StylusTx, TRANSFER_VALUE},
    };
    use arb_wavmio::WavmioOracle;
    use arbos::{
        header::read_chain_id,
        internal_tx::INTERNAL_TX_BATCH_POSTING_REPORT_METHOD_ID,
        retryables::{retryable_escrow_address, retryable_submission_fee},
    };

    use super::*;
    use crate::{
        programs::{CALLEE, CALLER, INVALID, SLOT, stylus_programs},
        replay::replay_block,
    };

    /// The fixture whose block is one signed transfer.
    fn execute_fixture_block() -> (ChainFixture, ExecutedBlock) {
        execute_fixture(ChainFixtureBuilder::transfer().build())
    }

    /// The fixture whose block is one ETH deposit.
    fn execute_deposit_block() -> (ChainFixture, ExecutedBlock) {
        execute_fixture(ChainFixtureBuilder::deposit().build())
    }

    /// The fixture whose block is one batch posting report.
    fn execute_report_block() -> (ChainFixture, ExecutedBlock) {
        execute_fixture(ChainFixtureBuilder::batch_posting_report().build())
    }

    /// The fixture whose block is one submit-retryable.
    fn execute_retryable_block() -> (ChainFixture, ExecutedBlock) {
        execute_fixture(ChainFixtureBuilder::retryable().build())
    }

    /// The fixture whose block is a submit-retryable that pays for its own redeem.
    fn execute_auto_redeem_block() -> (ChainFixture, ExecutedBlock) {
        execute_fixture(ChainFixtureBuilder::retryable_auto_redeem().build())
    }

    /// The same sequence the guest runs over `chain`.
    fn execute_fixture(chain: ChainFixture) -> (ChainFixture, ExecutedBlock) {
        let executed = replay_block(chain.oracle()).executed;
        (chain, executed)
    }

    /// What the bundle says an account is worth after the block.
    fn balance(executed: &ExecutedBlock, address: Address) -> Option<U256> {
        executed
            .bundle
            .state
            .get(&address)
            .and_then(|account| account.info.as_ref())
            .map(|info| info.balance)
    }

    /// What the bundle says an account's nonce is after the block.
    fn nonce(executed: &ExecutedBlock, address: Address) -> Option<u64> {
        executed
            .bundle
            .state
            .get(&address)
            .and_then(|account| account.info.as_ref())
            .map(|info| info.nonce)
    }

    /// Which ArbOS state slots the block wrote.
    fn arbos_slots_written(executed: &ExecutedBlock) -> BTreeSet<U256> {
        executed
            .bundle
            .state
            .get(&ARBOS_STATE_ADDRESS)
            .map(|account| account.storage.keys().copied().collect())
            .unwrap_or_default()
    }

    /// Every transaction in the block, StartBlock included, has a receipt and succeeded.
    fn assert_all_succeeded(executed: &ExecutedBlock) {
        assert_eq!(executed.receipts.len(), executed.transactions.len());
        for (i, receipt) in executed.receipts.iter().enumerate() {
            assert!(receipt.status(), "transaction {i} reverted");
        }
    }

    #[test]
    fn the_deposit_block_holds_the_deposit_and_it_succeeds() {
        let (chain, executed) = execute_deposit_block();

        let deposit = chain.block.deposit();
        assert_eq!(
            executed.transactions.len(),
            2,
            "StartBlock, then the deposit"
        );

        // Not just "two transactions": the second must have come out of the delayed
        // inbox as a deposit, carrying the recipient and amount the bridge named.
        let ArbTypedTransaction::Deposit(tx) = executed.transactions[1].inner() else {
            panic!(
                "expected a deposit, got {:?}",
                executed.transactions[1].inner()
            );
        };
        assert_eq!(tx.to, deposit.to);
        assert_eq!(tx.value, deposit.value);
        assert_eq!(tx.from, deposit.from);

        assert_all_succeeded(&executed);
    }

    #[test]
    fn the_deposit_credits_the_recipient_and_mints_the_value() {
        let (chain, executed) = execute_deposit_block();
        let deposit = chain.block.deposit();

        assert_eq!(
            balance(&executed, deposit.to),
            Some(DEPOSIT_VALUE),
            "the recipient must hold exactly what was deposited"
        );

        // A deposit is minted, not moved: the parent-chain sender has no L2
        // account to debit, so it must not appear in the bundle at all.
        assert_eq!(
            balance(&executed, deposit.from),
            None,
            "the parent-chain sender must not be touched on L2"
        );
    }

    #[test]
    fn the_deposit_block_burns_no_gas() {
        let (_, executed) = execute_deposit_block();
        assert_eq!(
            executed.header.gas_used, 0,
            "a deposit block burns no gas, so no fee can be charged"
        );
    }

    #[test]
    fn the_report_block_holds_the_report_and_it_succeeds() {
        let (chain, executed) = execute_report_block();

        assert_eq!(
            executed.transactions.len(),
            2,
            "StartBlock, then the report"
        );
        assert_all_succeeded(&executed);

        // A report is assembled into an internal call, not converted from the
        // message, so check it is the call ArbOS expects rather than just a tx.
        let ArbTypedTransaction::Internal(tx) = executed.transactions[1].inner() else {
            panic!(
                "expected an internal tx, got {:?}",
                executed.transactions[1].inner()
            );
        };
        assert_eq!(
            tx.data[..4],
            INTERNAL_TX_BATCH_POSTING_REPORT_METHOD_ID,
            "the report must be the v1 batchPostingReport call"
        );
        assert_eq!(
            tx.data.len(),
            4 + 32 * 5,
            "v1 holds below ArbOS 50, and the fixture bootstraps 30"
        );

        // And that it is *this* fixture's report, not merely a well-formed one:
        // the poster is the call's second argument.
        let report = chain.block.report();
        assert_eq!(
            tx.data[4 + 32..4 + 32 * 2],
            B256::left_padding_from(report.poster.as_slice()).0,
            "the report must name the fixture's poster"
        );
    }

    #[test]
    fn the_report_writes_pricing_state_an_ordinary_block_never_touches() {
        let (_, report_block) = execute_report_block();
        let (_, transfer_block) = execute_fixture_block();

        // A transfer block moves ArbOS state too — it updates L2 pricing out of the
        // gas it burned — so "ArbOS state changed" would not say much. What only a
        // report does is write the L1 pricing the batch was charged at.
        let by_report = arbos_slots_written(&report_block);
        assert!(!by_report.is_empty(), "the report must move ArbOS state");
        assert!(
            by_report
                .difference(&arbos_slots_written(&transfer_block))
                .next()
                .is_some(),
            "the report must write state a transfer block never writes"
        );
    }

    #[test]
    fn the_retryable_block_holds_the_submit_and_it_succeeds() {
        let (chain, executed) = execute_retryable_block();
        let ticket = &chain.block.retryable().ticket;

        assert_eq!(
            executed.transactions.len(),
            2,
            "StartBlock, then the submit"
        );
        assert_all_succeeded(&executed);

        // Not just "two transactions": the second must have come off the delayed
        // inbox as a submit, carrying the ticket the bridge described.
        let ArbTypedTransaction::SubmitRetryable(tx) = executed.transactions[1].inner() else {
            panic!(
                "expected a submit-retryable, got {:?}",
                executed.transactions[1].inner()
            );
        };
        assert_eq!(tx.retry_to, Some(ticket.retry_to));
        assert_eq!(tx.retry_value, ticket.call_value);
        assert_eq!(tx.beneficiary, ticket.beneficiary);
        assert_eq!(tx.retry_data, ticket.calldata);
    }

    #[test]
    fn the_submit_escrows_the_call_value() {
        let (chain, executed) = execute_retryable_block();
        let ticket = &chain.block.retryable().ticket;

        let escrow = retryable_escrow_address(*executed.transactions[1].tx_hash());
        assert_eq!(balance(&executed, escrow), Some(ticket.call_value));
        assert_eq!(
            balance(&executed, ticket.retry_to),
            None,
            "an unredeemed ticket must not pay its recipient yet"
        );
    }

    #[test]
    fn the_submit_leaves_the_sender_nonce_alone() {
        let (chain, executed) = execute_retryable_block();
        let sender = chain.block.retryable().ticket.from;

        assert_eq!(
            nonce(&executed, sender),
            Some(0),
            "a submit must not bump the sender's nonce"
        );
    }

    #[test]
    fn the_submit_charges_the_sender_a_submission_fee() {
        let (chain, executed) = execute_retryable_block();
        let ticket = &chain.block.retryable().ticket;

        let submission_fee = retryable_submission_fee(ticket.calldata.len(), ticket.l1_base_fee);

        // Exact rather than approximate: the excess-fee refund address is the
        // sender itself, so that refund is a self-transfer and nets out.
        assert_eq!(
            balance(&executed, ticket.from),
            Some(ticket.deposit - ticket.call_value - submission_fee),
            "the sender keeps the deposit less what the ticket escrowed and cost"
        );
    }

    #[test]
    fn the_auto_redeem_block_holds_the_retry_behind_the_submit() {
        let (_, executed) = execute_auto_redeem_block();

        assert_eq!(
            executed.transactions.len(),
            3,
            "StartBlock, the submit, then the retry it scheduled"
        );
        assert_all_succeeded(&executed);

        // Not just "three transactions": the third must be the retry, naming the
        // ticket rather than merely being some tx the block picked up.
        let ArbTypedTransaction::Retry(retry) = executed.transactions[2].inner() else {
            panic!(
                "expected a retry, got {:?}",
                executed.transactions[2].inner()
            );
        };
        assert_eq!(
            retry.ticket_id,
            *executed.transactions[1].tx_hash(),
            "the retry must redeem the ticket the submit before it created"
        );
    }

    #[test]
    fn the_retry_pays_the_recipient_out_of_escrow() {
        let (chain, executed) = execute_auto_redeem_block();
        let ticket = &chain.block.retryable().ticket;

        let escrow = retryable_escrow_address(*executed.transactions[1].tx_hash());
        assert_eq!(
            balance(&executed, escrow),
            None,
            "the escrow must be emptied by the redeem"
        );
        assert_eq!(
            balance(&executed, ticket.retry_to),
            Some(ticket.call_value),
            "the recipient must hold what the ticket escrowed for it"
        );
    }

    #[test]
    fn a_transaction_the_chain_rejected_is_dropped_rather_than_fatal() {
        let (_, executed) = execute_fixture(ChainFixtureBuilder::rejected_transfer().build());

        assert_eq!(
            executed.transactions.len(),
            1,
            "StartBlock alone: the transfer was dropped, not run"
        );
        assert_eq!(
            balance(&executed, RECIPIENT),
            None,
            "a dropped transfer must move nothing"
        );
    }

    #[test]
    fn an_unset_slot_reads_as_absent_not_as_zero() {
        let chain = ChainFixtureBuilder::transfer().build();
        let oracle = chain.oracle();
        let db = BlockStateDb::open(
            OracleResolver::new(oracle.clone()),
            oracle.last_block_hash(),
        )
        .expect("open the parent");
        let reader = slot_reader(&db);

        assert_eq!(
            read_chain_id(&reader).expect("infallible reads"),
            Some(CHAIN_ID),
            "a slot ArbOS wrote must still read back"
        );

        // The sender is in the trie because it holds a balance, but it is an EOA with no
        // storage, so every slot on it is unwritten.
        assert_eq!(
            reader
                .read_slot(
                    chain.block.transfer().sender,
                    B256::from(U256::from(u64::MAX))
                )
                .expect("infallible reads"),
            None,
            "an unset slot must read as absent, or the arbos::header fallbacks never fire"
        );
    }

    #[test]
    fn the_block_holds_both_transactions_and_both_succeed() {
        let (_, executed) = execute_fixture_block();

        assert_eq!(
            executed.transactions.len(),
            2,
            "StartBlock, then the transfer"
        );
        assert_all_succeeded(&executed);
    }

    #[test]
    fn the_transfer_moves_value_and_the_sender_pays_the_fee() {
        let (chain, executed) = execute_fixture_block();
        let base_fee = executed
            .header
            .base_fee_per_gas
            .expect("the fixture bootstraps a base fee");

        assert_eq!(
            balance(&executed, RECIPIENT),
            Some(TRANSFER_VALUE),
            "the recipient must hold exactly what was sent"
        );

        let sender = chain.block.transfer().sender;
        let remaining = balance(&executed, sender).expect("the sender is in the bundle");
        let spent = SENDER_BALANCE - remaining;
        assert!(
            spent > TRANSFER_VALUE,
            "the sender must pay a fee on top of the transfer: spent {spent}"
        );

        assert_eq!(
            spent - TRANSFER_VALUE,
            U256::from(executed.header.gas_used) * U256::from(base_fee),
            "the fee must be exactly gas used times the L2 base fee"
        );
    }

    fn execute_stylus_block(txs: &[StylusTx]) -> ExecutedBlock {
        execute_fixture(ChainFixtureBuilder::stylus(stylus_programs(), txs).build()).1
    }

    fn statuses(executed: &ExecutedBlock) -> Vec<bool> {
        executed.receipts.iter().map(TxReceipt::status).collect()
    }

    #[test]
    fn stylus_call() {
        let executed = execute_stylus_block(&[
            StylusTx::Activate(CALLEE),
            StylusTx::Call(CALLEE, SLOT.into()),
        ]);
        assert_eq!(statuses(&executed), [true; 3]);
    }

    #[test]
    fn stylus_nested_call() {
        let calldata = [SLOT.as_slice(), CALLEE.as_slice()].concat();
        let executed = execute_stylus_block(&[
            StylusTx::Activate(CALLEE),
            StylusTx::Activate(CALLER),
            StylusTx::Call(CALLER, calldata.into()),
        ]);
        assert_eq!(statuses(&executed), [true; 4]);
    }

    #[test]
    fn stylus_invalid_activation() {
        let executed = execute_stylus_block(&[StylusTx::Activate(INVALID)]);
        assert_eq!(statuses(&executed), [true, false]);
    }
}
