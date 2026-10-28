// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
//! Executing the derived block over preimage-backed state.

use core::{convert::Infallible, fmt::Debug};
use std::sync::Arc;

use alloy_consensus::Header;
use alloy_evm::{
    EvmFactory,
    block::{BlockExecutor, BlockExecutorFactory},
    eth::EthBlockExecutionCtx,
};
use alloy_primitives::{Address, B256, U256};
use arb_chain_state::{BlockStateDb, PreimageResolver};
use arb_evm::{
    block_producer::{execute_and_commit_tx, take_block_bundle},
    build::encode_extra_fields,
    config::ArbEvmConfig,
};
use arb_primitives::{ArbReceipt, signed_tx::ArbTransactionSigned};
use arb_state_root::state_root;
use arbos::{
    header::{
        ArbHeaderInfo, BlockDerivation, ExecutionOutcome, SlotReader, block_send_root,
        derive_arb_header_info, finalize_header, slot_over_bundle,
    },
    internal_tx::{build_batch_posting_report_tx, create_internal_tx, encode_start_block},
    parse_l2::{
        ParsedL2Message, ParsedTransaction, parse_incoming_transactions, parsed_tx_to_signed,
    },
    types::MessageWithMetadata,
};
use reth_chainspec::{Chain, ChainSpec};
use reth_evm::ConfigureEvm;
use reth_primitives_traits::SealedHeader;
use reth_trie_common::{HashedPostState, KeccakKeyHasher};
use revm::database::{BundleState, State, StateBuilder};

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
/// The numbered steps are what replay has to assemble by hand; in the node each
/// of them comes from the surrounding infrastructure. Together they are the
/// specification for the `ProduceBlockAdvanced` extraction (NIT-5621).
pub fn execute_block<R: PreimageResolver + Debug>(
    db: BlockStateDb<R>,
    parent_header: &Header,
    provisional: Header,
    derived: &BlockDerivation,
    message: &MessageWithMetadata,
    chain_id: u64,
) -> ExecutedBlock {
    // Step 1: The chain spec. The node is configured with one; replay has only the chain id it
    // read out of ArbOS state, so everything else here is a placeholder: the hardforks, the
    // genesis, and the Arbitrum chain params, `allow_debug_precompiles` among them. ArbOS stores
    // the real config as JSON under `CHAIN_CONFIG_SUBSPACE`, which Go's replay reads and
    // cross-checks against the chain id and the genesis block number (NIT-6371).
    let evm_config = ArbEvmConfig::new(Arc::new(ChainSpec {
        chain: Chain::from_id(chain_id),
        ..Default::default()
    }));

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
    let execution_context = EthBlockExecutionCtx {
        tx_count_hint: Some(parsed.len() + 1),
        parent_hash: provisional.parent_hash,
        parent_beacon_block_root: None,
        ommers: &[],
        withdrawals: None,
        slot_number: None,
        extra_data: encode_extra_fields(&parent_header.extra_data, message.delayed_messages_read),
    };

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
    let start_block = create_internal_tx(
        chain_id,
        &encode_start_block(
            message.message.header.l1_base_fee.unwrap_or(U256::ZERO),
            message.message.header.block_number,
            derived.number,
            derived.time_passed,
        ),
    );
    execute_and_commit_tx(&mut executor, &start_block, "StartBlock").expect("StartBlock");
    transactions.push(start_block);

    // Step 8: The dispatch loop. The node parallelizes sender recovery; replay has
    // one thread, so this is the serial form.
    for parsed_tx in &parsed {
        let signed = match parsed_tx {
            // Already in the block: Step 7 built it rather than reading it back.
            ParsedTransaction::InternalStartBlock { .. } => continue,
            // The one kind that is assembled rather than converted, because its gas
            // fields come from the batch it names, not from the message alone.
            ParsedTransaction::BatchPostingReport(report) => build_batch_posting_report_tx(
                chain_id,
                derived.arbos_version,
                report,
                &message.message,
            )
            .expect("the report must carry the gas data its block was priced with"),
            other => parsed_tx_to_signed(other, chain_id)
                .unwrap_or_else(|| panic!("{other:?} is built by the producer, not converted")),
        };
        execute_and_commit_tx(&mut executor, &signed, "message transaction")
            .expect("the message's transactions must execute");
        transactions.push(signed);
    }

    assert!(
        executor.redeem_queue.is_empty(),
        "this block schedules retry transactions, which replay does not drain"
    );

    let zombie_accounts = executor.zombie_accounts();
    let finalise_deleted = executor.finalise_deleted().clone();

    let (_, execution_result) = executor.finish().expect("finish");
    let gas_used = execution_result.gas_used;
    let receipts = execution_result.receipts;

    let bundle = take_block_bundle(&mut state, &finalise_deleted, &zombie_accounts)
        .expect("the bundle the block produced must finalize");

    // The ArbOS header info, read off the post-execution state.
    let arb_info = arb_header_info(&state.database, &bundle, message.message.header.poster);
    let parent_extra = parent_header.extra_data.as_ref();
    let send_root = block_send_root(arb_info.as_ref(), parent_extra);

    let hashed_state = HashedPostState::from_bundle_state::<KeccakKeyHasher>(bundle.state());
    let post_state_root = state_root(
        state.database.resolver(),
        parent_header.state_root,
        &hashed_state,
    )
    .expect("the host must serve the trie nodes the new root needs");

    let header = finalize_header(
        provisional,
        arb_info.as_ref(),
        parent_extra,
        &ExecutionOutcome::new(&transactions, &receipts, gas_used, post_state_root),
    );

    ExecutedBlock {
        header: SealedHeader::seal_slow(header),
        transactions,
        receipts,
        bundle,
        send_root,
    }
}

/// Reads ArbOS's header info out of the post-execution state: the bundle first,
/// then the preimage-backed parent state underneath.
fn arb_header_info<R: PreimageResolver>(
    db: &BlockStateDb<R>,
    bundle: &BundleState,
    coinbase: Address,
) -> Option<ArbHeaderInfo> {
    let reader = slot_over_bundle(bundle, slot_reader(db));

    derive_arb_header_info(&reader, coinbase).expect("infallible reads")
}

#[cfg(test)]
mod tests {
    use std::collections::BTreeSet;

    use alloy_consensus::TxReceipt;
    use arb_chain_state::OracleResolver;
    use arb_primitives::signed_tx::ArbTypedTransaction;
    use arb_storage::ARBOS_STATE_ADDRESS;
    use arb_test_utils::{
        ChainFixture,
        chain::{CHAIN_ID, DEPOSIT_VALUE, RECIPIENT, SENDER_BALANCE, TRANSFER_VALUE},
    };
    use arb_wavmio::WavmioOracle;
    use arbos::{
        header::{read_chain_id, read_l2_base_fee},
        internal_tx::INTERNAL_TX_BATCH_POSTING_REPORT_METHOD_ID,
    };

    use super::*;
    use crate::replay::{derive_new_block_header, next_message};

    /// The fixture whose block is one signed transfer.
    fn execute_fixture_block() -> (ChainFixture, ExecutedBlock, u64) {
        execute_fixture(ChainFixture::build([]))
    }

    /// The fixture whose block is one ETH deposit.
    fn execute_deposit_block() -> (ChainFixture, ExecutedBlock, u64) {
        execute_fixture(ChainFixture::build_with_deposit([]))
    }

    /// The fixture whose block is one batch posting report.
    fn execute_report_block() -> (ChainFixture, ExecutedBlock, u64) {
        execute_fixture(ChainFixture::build_with_batch_posting_report([]))
    }

    /// Runs the whole pipeline over `chain`, natively: open the parent's state
    /// by hash, pop the batch, derive the header, execute the block.
    fn execute_fixture(chain: ChainFixture) -> (ChainFixture, ExecutedBlock, u64) {
        let oracle = chain.oracle();

        let last_block_hash = oracle.last_block_hash();
        let db = BlockStateDb::open(OracleResolver::new(oracle.clone()), last_block_hash)
            .expect("open the parent");
        let parent = db.header().clone();

        let message = next_message(oracle, u64::from_be_bytes(parent.nonce.0));
        let base_fee = read_l2_base_fee(&slot_reader(&db)).expect("infallible reads");
        let (derived, provisional) = derive_new_block_header(&parent, &message, base_fee);

        let executed = execute_block(db, &parent, provisional, &derived, &message, CHAIN_ID);
        (
            chain,
            executed,
            base_fee.expect("the fixture bootstraps a base fee"),
        )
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
        let (chain, executed, _) = execute_deposit_block();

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
        let (chain, executed, _) = execute_deposit_block();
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
        let (_, executed, _) = execute_deposit_block();
        assert_eq!(
            executed.header.gas_used, 0,
            "a deposit block burns no gas, so no fee can be charged"
        );
    }

    #[test]
    fn the_report_block_holds_the_report_and_it_succeeds() {
        let (chain, executed, _) = execute_report_block();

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
        let (_, report_block, _) = execute_report_block();
        let (_, transfer_block, _) = execute_fixture_block();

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
    fn an_unset_slot_reads_as_absent_not_as_zero() {
        let chain = ChainFixture::build([]);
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
        let (_, executed, _) = execute_fixture_block();

        assert_eq!(
            executed.transactions.len(),
            2,
            "StartBlock, then the transfer"
        );
        assert_all_succeeded(&executed);
    }

    #[test]
    fn the_transfer_moves_value_and_the_sender_pays_the_fee() {
        let (chain, executed, base_fee) = execute_fixture_block();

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
}
