// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
//! Executing the derived block over preimage-backed state.

use core::{convert::Infallible, fmt::Debug};

use alloy_consensus::Header;
use alloy_primitives::{Address, B256};
use arb_chain_state::{BlockStateDb, PreimageResolver};
use arb_evm::{
    block_production::{BlockHooks, BlockInput, BlockProducerError, produce_block},
    config::ArbEvmConfig,
};
use arb_primitives::{ArbReceipt, signed_tx::ArbTransactionSigned};
use arb_state_root::{post_state, state_root};
use arbos::{
    header::{BlockDerivation, ExecutionOutcome, SlotReader, finalize_block},
    parse_l2::{ParsedL2Message, parse_incoming_transactions},
    types::MessageWithMetadata,
};
use reth_primitives_traits::SealedHeader;
use revm::database::{BundleState, StateBuilder};

use crate::chain_spec::ReplayChainSpec;

/// What executing the block produced: the sealed header and everything under it.
pub struct ExecutedBlock {
    pub header: SealedHeader<Header>,
    pub transactions: Vec<ArbTransactionSigned>,
    pub receipts: Vec<ArbReceipt>,
    pub bundle: BundleState,
    pub send_root: B256,
}

/// The prover's stdout is replay's only log, so a dropped transaction is printed there.
struct ReplayHooks;

impl BlockHooks for ReplayHooks {
    fn transaction_dropped(
        &mut self,
        _transaction: &ArbTransactionSigned,
        err: &BlockProducerError,
    ) {
        println!("arb-replay dropped a transaction: {err}");
    }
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
pub fn execute_block<R: PreimageResolver + Debug>(
    db: BlockStateDb<R>,
    parent_header: &Header,
    provisional: Header,
    derived: &BlockDerivation,
    message: &MessageWithMetadata,
    chain_spec: &ReplayChainSpec,
) -> ExecutedBlock {
    let evm_config = ArbEvmConfig::with_allow_debug_precompiles(
        chain_spec.spec.clone(),
        chain_spec.arbitrum.allow_debug_precompiles,
    );
    let mut state = StateBuilder::new()
        .with_database(db)
        .with_bundle_update()
        .build();

    // A fault the canonical chain tolerates yields an empty block; one the node
    // refuses to build cannot be replayed either.
    let parsed = match parse_incoming_transactions(&message.message) {
        ParsedL2Message::Transactions(parsed) => parsed,
        ParsedL2Message::EmptyBlock(_) => vec![],
        ParsedL2Message::NoBlock(reason) => panic!("cannot process block: {reason}"),
    };

    let body = produce_block(
        &evm_config,
        &mut state,
        BlockInput {
            message,
            parsed: &parsed,
            parent_hash: provisional.parent_hash,
            parent_extra_data: &parent_header.extra_data,
            derived,
            provisional: &provisional,
            l2_block_hashes: &[],
        },
        &mut ReplayHooks,
    )
    .expect("the host must serve everything the block the node built reads");

    let post_state_root = state_root(
        state.database.resolver(),
        parent_header.state_root,
        &post_state(&body.bundle),
    )
    .expect("the host must serve the trie nodes the new root needs");

    let (header, send_root) = finalize_block(
        provisional,
        &parent_header.extra_data,
        &body.bundle,
        slot_reader(&state.database),
        message.message.header.poster,
        &ExecutionOutcome::new(
            &body.transactions,
            &body.receipts,
            body.gas_used,
            post_state_root,
        ),
    )
    .expect("should finalize block");

    ExecutedBlock {
        header: SealedHeader::seal_slow(header),
        transactions: body.transactions,
        receipts: body.receipts,
        bundle: body.bundle,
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
