// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
//! Executing the derived block over preimage-backed state.

use core::fmt::Debug;
use std::{cell::RefCell, sync::Arc};

use alloy_consensus::{Header, TxReceipt, proofs};
use alloy_evm::{
    EvmFactory,
    block::{BlockExecutor, BlockExecutorFactory},
    eth::EthBlockExecutionCtx,
};
use alloy_primitives::{Address, B256, U256};
use arb_chain_state::{BlockStateDb, PreimageResolver};
use arb_evm::{block_producer::execute_and_commit_tx, config::ArbEvmConfig};
use arb_primitives::{ArbReceipt, signed_tx::ArbTransactionSigned};
use arbos::{
    header::{
        ArbHeaderInfo, BlockDerivation, ExecutionOutcome, block_send_root, derive_arb_header_info,
        finalize_header, read_chain_id, read_l2_base_fee,
    },
    internal_tx::{self, create_internal_tx},
    parse_l2::{ParsedTransaction, parse_incoming_transactions, parsed_tx_to_signed},
    types::MessageWithMetadata,
};
use reth_chainspec::{Chain, ChainSpec};
use reth_evm::ConfigureEvm;
use reth_primitives_traits::logs_bloom;
use revm::database::{BundleState, State, StateBuilder};

/// What executing the block produced, short of a state root.
pub struct ExecutedBlock {
    pub header: Header,
    pub transactions: Vec<ArbTransactionSigned>,
    pub receipts: Vec<ArbReceipt>,
    pub gas_used: u64,
    pub bundle: BundleState,
    pub send_root: B256,
}

/// The L2 base fee ArbOS has stored, which the next block's header reports and
/// the EVM charges against.
pub fn l2_base_fee<R: PreimageResolver>(db: &mut BlockStateDb<R>) -> Option<u64> {
    let cell = RefCell::new(db);
    read_l2_base_fee(&slot_reader(&cell)).expect("infallible reads")
}

/// The chain id ArbOS has stored.
pub fn chain_id<R: PreimageResolver>(db: &mut BlockStateDb<R>) -> u64 {
    let cell = RefCell::new(db);
    read_chain_id(&slot_reader(&cell))
        .expect("infallible reads")
        .expect("ArbOS state must carry a chain id")
}

fn slot_reader<'a, R: PreimageResolver>(
    cell: &'a RefCell<&mut BlockStateDb<R>>,
) -> impl Fn(Address, B256) -> Result<Option<U256>, core::convert::Infallible> + 'a {
    move |addr, slot| {
        Ok(Some(cell.borrow_mut().storage_at(addr, slot).expect(
            "the host must serve the slots replay reads before execution",
        )))
    }
}

/// Runs the block the parent and the message imply, and finalizes its header.
///
/// The numbered steps are the ones the node does not have to think about: it
/// takes its chain spec, state provider, block-hash cache and transaction
/// dispatch from the surrounding node. Each is a piece `ProduceBlockAdvanced`
/// (NIT-5621) will have to expose for replay and the node to share.
pub fn execute_block<R: PreimageResolver + Debug>(
    db: BlockStateDb<R>,
    parent_header: &Header,
    provisional: Header,
    derived: &BlockDerivation,
    message: &MessageWithMetadata,
    chain_id: u64,
) -> ExecutedBlock {
    // Step 1: The chain spec.
    let evm_config = ArbEvmConfig::new(Arc::new(ChainSpec {
        chain: Chain::from_id(chain_id),
        ..Default::default()
    }));

    // Step 2: The EVM environment, from the provisional header.
    let evm_env = evm_config
        .evm_env(&provisional)
        .expect("ArbEvmConfig::evm_env is infallible for a well-formed header");

    // Step 3: The state the block executes over: the parent's, read by hash.
    let mut state: State<BlockStateDb<R>> = StateBuilder::new()
        .with_database(db)
        .with_bundle_update()
        .build();

    // Step 4: The transactions the message carries.
    let parsed =
        parse_incoming_transactions(&message.message, chain_id).expect("the message must parse");

    // Step 5: The execution context. `extra_data` is the parent's, padded to 32,
    // then the delayed-message count — the node's `execution_extra_data`.
    let exec_extra = {
        let mut data = parent_header.extra_data.to_vec();
        data.resize(32, 0);
        data.extend_from_slice(&message.delayed_messages_read.to_be_bytes());
        data.into()
    };
    let execution_context = EthBlockExecutionCtx {
        tx_count_hint: Some(parsed.len() + 1),
        parent_hash: provisional.parent_hash,
        parent_beacon_block_root: None,
        ommers: &[],
        withdrawals: None,
        slot_number: None,
        extra_data: exec_extra,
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

    // Step 7: The ancestor window `BLOCKHASH` reads from. The node walks a
    // provider; replay has only the parent it was handed.
    executor
        .precompile_ctx
        .block
        .cache_l2_block_hash(parent_header.number, provisional.parent_hash);

    // Step 8: The StartBlock internal transaction, always first.
    let mut transactions = Vec::with_capacity(parsed.len() + 1);
    let start_block = create_internal_tx(
        chain_id,
        &internal_tx::encode_start_block(
            message.message.header.l1_base_fee.unwrap_or(U256::ZERO),
            message.message.header.block_number,
            derived.number,
            derived.time_passed,
        ),
    );
    execute_and_commit_tx(&mut executor, &start_block, "StartBlock").expect("StartBlock");
    transactions.push(start_block);

    // Step 9: The dispatch loop. The node parallelizes sender recovery; replay has
    // one thread, so this is the serial form.
    for parsed_tx in &parsed {
        let ParsedTransaction::Signed(_) = parsed_tx else {
            panic!("the POC block carries only signed transactions, got {parsed_tx:?}");
        };
        let signed = parsed_tx_to_signed(parsed_tx, chain_id).expect("re-encode the transaction");
        execute_and_commit_tx(&mut executor, &signed, "transfer").expect("transfer");
        transactions.push(signed);
    }

    let (_, execution_result) = executor.finish().expect("finish");
    let gas_used = execution_result.gas_used;
    let receipts = execution_result.receipts;

    state.merge_transitions(revm::database::states::bundle_state::BundleRetention::PlainState);
    let bundle = state.take_bundle();

    // The ArbOS header info, read off the post-execution state.
    let arb_info = arb_header_info(&mut state, &bundle, message.message.header.poster);
    let parent_extra = parent_header.extra_data.as_ref();
    let send_root = block_send_root(arb_info.as_ref(), parent_extra);

    let header = finalize_header(
        provisional,
        arb_info.as_ref(),
        parent_extra,
        &ExecutionOutcome {
            // NIT-5898 owns this. Left zero so the gap is visible rather than
            // a plausible-looking wrong root.
            state_root: B256::ZERO,
            transactions_root: proofs::calculate_transaction_root::<ArbTransactionSigned>(
                &transactions,
            ),
            receipts_root: proofs::calculate_receipt_root(
                &receipts
                    .iter()
                    .map(|receipt| receipt.with_bloom_ref())
                    .collect::<Vec<_>>(),
            ),
            logs_bloom: logs_bloom(receipts.iter().flat_map(|receipt| receipt.logs())),
            gas_used,
        },
    );

    ExecutedBlock {
        header,
        transactions,
        receipts,
        gas_used,
        bundle,
        send_root,
    }
}

/// Reads ArbOS's header info out of the post-execution state: the bundle first,
/// then the preimage-backed parent state underneath.
fn arb_header_info<R: PreimageResolver + Debug>(
    state: &mut State<BlockStateDb<R>>,
    bundle: &BundleState,
    coinbase: Address,
) -> Option<ArbHeaderInfo> {
    let read_slot =
        |addr: Address, slot: B256| -> Result<Option<U256>, core::convert::Infallible> {
            if let Some(account) = bundle.state.get(&addr)
                && let Some(storage_slot) = account.storage.get(&U256::from_be_bytes(slot.0))
            {
                return Ok(Some(storage_slot.present_value));
            }
            Ok(Some(state.database.storage_at(addr, slot).expect(
                "the host must serve every slot the header info needs",
            )))
        };

    derive_arb_header_info(&read_slot, coinbase).expect("infallible reads")
}

#[cfg(test)]
mod tests {
    use alloy_consensus::TxReceipt;
    use arb_chain_state::{BlockStateDb, OracleResolver};
    use arb_test_utils::{
        ChainFixture,
        chain::{CHAIN_ID, RECIPIENT, SENDER_BALANCE, TRANSFER_VALUE},
    };
    use arb_wavmio::WavmioOracle;

    use super::*;
    use crate::replay::{derive_new_block_header, next_message};

    /// Runs the whole pipeline over the fixture, natively: open the parent's
    /// state by hash, pop the batch, derive the header, execute the block.
    fn execute_fixture_block() -> (ChainFixture, ExecutedBlock, u64) {
        let chain = ChainFixture::build([]);
        let oracle = chain.oracle();

        let last_block_hash = oracle.last_block_hash();
        let mut db = BlockStateDb::open(OracleResolver::new(oracle.clone()), last_block_hash)
            .expect("open the parent");
        let parent = db.header().clone();

        let message = next_message(oracle, u64::from_be_bytes(parent.nonce.0));
        let base_fee = l2_base_fee(&mut db);
        let (derived, provisional) = derive_new_block_header(&parent, &message, base_fee);

        let executed = execute_block(db, &parent, provisional, &derived, &message, CHAIN_ID);
        (
            chain,
            executed,
            base_fee.expect("the fixture bootstraps a base fee"),
        )
    }

    #[test]
    fn the_block_holds_both_transactions_and_both_succeed() {
        let (_, executed, _) = execute_fixture_block();

        assert_eq!(
            executed.transactions.len(),
            2,
            "StartBlock, then the transfer"
        );
        assert_eq!(executed.receipts.len(), executed.transactions.len());
        for (i, receipt) in executed.receipts.iter().enumerate() {
            assert!(receipt.status(), "transaction {i} reverted");
        }
    }

    #[test]
    fn the_transfer_moves_value_and_the_sender_pays_the_fee() {
        let (chain, executed, base_fee) = execute_fixture_block();

        let balance = |address| {
            executed
                .bundle
                .state
                .get(&address)
                .and_then(|account| account.info.as_ref())
                .map(|info| info.balance)
        };

        assert_eq!(
            balance(RECIPIENT),
            Some(TRANSFER_VALUE),
            "the recipient must hold exactly what was sent"
        );

        let sender = chain.transfer.sender;
        let remaining = balance(sender).expect("the sender is in the bundle");
        let spent = SENDER_BALANCE - remaining;
        assert!(
            spent > TRANSFER_VALUE,
            "the sender must pay a fee on top of the transfer: spent {spent}"
        );

        assert_eq!(
            spent - TRANSFER_VALUE,
            U256::from(executed.gas_used) * U256::from(base_fee),
            "the fee must be exactly gas used times the L2 base fee"
        );
    }
}
