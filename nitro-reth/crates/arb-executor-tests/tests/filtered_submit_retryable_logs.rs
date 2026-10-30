// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
//! A filtered submit-retryable produces a status-0 receipt carrying exactly
//! one log, `TicketCreated(ticketId)`: the ticket is created, so only the
//! status is 0. Dropping the log moves the receipts root and leaves the state
//! root intact, which is how it escapes state-based checks.

use std::sync::Arc;

use alloy_consensus::transaction::Recovered;
use alloy_eips::eip2718::Encodable2718;
use alloy_evm::{
    EvmFactory,
    block::{BlockExecutor, BlockExecutorFactory},
    eth::EthBlockExecutionCtx,
};
use alloy_primitives::{Address, B256, Signature, U256, address, b256};
use arb_alloy_consensus::tx::ArbSubmitRetryableTx;
use arb_evm::config::ArbEvmConfig;
use arb_primitives::{ArbTransactionSigned, signed_tx::ArbTypedTransaction};
use arb_test_utils::ArbosHarness;
use reth_chainspec::ChainSpec;
use reth_evm::{ConfigureEvm, EvmEnv};
use revm::primitives::hardfork::SpecId;

const CHAIN_ID: u64 = 421_614;
const BASE_FEE: u64 = 100_000_000;
const ARBOS_VERSION: u64 = 10;

/// The ArbRetryableTx precompile. Hardcoded rather than imported so the test
/// pins the observable value instead of comparing a constant against itself.
const ARB_RETRYABLE_TX: Address = address!("000000000000000000000000000000000000006e");
/// `keccak256("TicketCreated(bytes32)")`. Verified against the canonical chain:
/// Robinhood block 8,719,765, tx 0x771336928ae2...  emits exactly this topic
/// from the address above on a filtered, status-0 submit-retryable.
const TICKET_CREATED: B256 =
    b256!("7c793cced5743dc5f531bbe2bfb5a9fa3f40adef29231e6ab165c08a29e3dd89");

const SENDER: Address = address!("00000000000000000000000000000000d52983fa");
const BENEFICIARY: Address = address!("00000000000000000000000000000000beef8888");
const RETRY_TO: Address = address!("00000000000000000000000000000000DEC0DEDA");

const RETRY_DATA: [u8; 196] = alloy_primitives::hex!(
    "4201f985\
0000000000000000000000000000000000000000000000000000000000000040\
0000000000000000000000000000000000000000000000000000000000000080\
0000000000000000000000000000000000000000000000000000000000000001\
0000000000000000000000007b79995e5f793a07bc00c21412e50ecae098e7f9\
0000000000000000000000000000000000000000000000000000000000000001\
000000000000000000000000cfb1f08a4852699a979909e22c30263ca249556d"
);

fn build_submit_tx() -> ArbTransactionSigned {
    let submit = ArbSubmitRetryableTx {
        chain_id: U256::from(CHAIN_ID),
        request_id: B256::from(U256::from(0x14u64).to_be_bytes()),
        from: SENDER,
        l1_base_fee: U256::from(0x1cceu64),
        deposit_value: U256::from(0xfa8bb94c940u64),
        gas_fee_cap: U256::from(0x11e1a300u64),
        gas: 0xe02f,
        retry_to: Some(RETRY_TO),
        retry_value: U256::ZERO,
        beneficiary: BENEFICIARY,
        max_submission_fee: U256::from(0x0487dc40u64),
        fee_refund_addr: BENEFICIARY,
        retry_data: RETRY_DATA.into(),
    };
    ArbTransactionSigned::new_unhashed(
        ArbTypedTransaction::SubmitRetryable(submit),
        Signature::new(U256::ZERO, U256::ZERO, false),
    )
}

/// Mark `tx_hash` as present in the onchain filtered-transactions set.
fn seed_filtered(harness: &mut ArbosHarness, tx_hash: B256) {
    let state_ptr = harness.state_ptr();
    let arbos = harness.arbos_state();
    // SAFETY: the harness owns the boxed `State` for its whole lifetime; this is
    // the single-threaded escape hatch `ArbosHarness::arbos_state` documents.
    let backend = unsafe { &mut *state_ptr };
    arbos
        .filtered_transactions
        .set(backend, tx_hash, true)
        .expect("seed filtered tx");
}

/// Execute a single submit-retryable and return (is_success, logs).
fn run_submit(filtered: bool) -> (bool, Vec<alloy_primitives::Log>) {
    let mut harness = ArbosHarness::new()
        .with_arbos_version(ARBOS_VERSION)
        .with_chain_id(CHAIN_ID)
        .initialize();

    let tx = build_submit_tx();
    let ticket_id = tx.trie_hash();

    if filtered {
        seed_filtered(&mut harness, ticket_id);
    }

    let cfg = ArbEvmConfig::new(Arc::new(ChainSpec::default()));
    let mut env: EvmEnv<SpecId> = EvmEnv {
        cfg_env: revm::context::CfgEnv::default(),
        block_env: revm::context::BlockEnv::default(),
    };
    env.cfg_env.chain_id = CHAIN_ID;
    env.cfg_env.disable_base_fee = true;
    env.block_env.timestamp = U256::from(1_700_000_000u64);
    env.block_env.basefee = BASE_FEE;
    env.block_env.gas_limit = 30_000_000;
    env.block_env.number = U256::from(1u64);
    env.block_env.beneficiary = SENDER;

    let evm = cfg
        .block_executor_factory()
        .evm_factory()
        .create_evm(harness.state(), env);
    let exec_ctx = EthBlockExecutionCtx {
        tx_count_hint: Some(1),
        parent_hash: B256::ZERO,
        parent_beacon_block_root: None,
        slot_number: None,
        ommers: &[],
        withdrawals: None,
        extra_data: vec![0u8; 32].into(),
    };
    let mut executor = cfg
        .block_executor_factory()
        .create_arb_executor(evm, exec_ctx, CHAIN_ID);
    executor.arb_ctx.block_timestamp = 1_700_000_000;
    executor.arb_ctx.basefee = U256::from(BASE_FEE);
    executor.arb_ctx.l2_block_number = 1;
    executor.arb_ctx.coinbase = SENDER;
    executor.apply_pre_execution_changes().expect("pre");

    let res = executor
        .execute_transaction_without_commit(Recovered::new_unchecked(tx, SENDER))
        .expect("submit exec");

    let success = res.result.result.is_success();
    let logs = res.result.result.logs().to_vec();
    (success, logs)
}

/// Control: an unfiltered submit-retryable emits TicketCreated (and the
/// auto-redeem's RedeemScheduled). This pins the harness itself, so a failure
/// of the filtered case below cannot be blamed on the test setup.
#[test]
fn unfiltered_submit_retryable_emits_ticket_created() {
    let (success, logs) = run_submit(false);
    assert!(success, "unfiltered submit should produce a success receipt");
    assert!(
        logs.iter().any(|l| {
            l.address == ARB_RETRYABLE_TX
                && l.topics().first() == Some(&TICKET_CREATED)
        }),
        "unfiltered submit must emit TicketCreated, got {logs:#?}"
    );
}

/// A filtered submit-retryable produces a status-0 receipt that still carries
/// TicketCreated, and does *not* carry RedeemScheduled (no auto-redeem is
/// scheduled for a filtered ticket).
#[test]
fn filtered_submit_retryable_still_emits_ticket_created() {
    let tx = build_submit_tx();
    let ticket_id = tx.trie_hash();

    let (success, logs) = run_submit(true);

    assert!(
        !success,
        "a filtered submit-retryable must produce a failure (status 0) receipt"
    );

    let ticket_logs: Vec<_> = logs
        .iter()
        .filter(|l| {
            l.address == ARB_RETRYABLE_TX
                && l.topics().first() == Some(&TICKET_CREATED)
        })
        .collect();

    assert_eq!(
        ticket_logs.len(),
        1,
        "a filtered submit-retryable must still emit exactly one TicketCreated \
         (Go emits it before the filtered return and endTxNow=true keeps it); \
         dropping it changes the receipts root while leaving the state root \
         intact. got logs: {logs:#?}"
    );
    assert_eq!(
        ticket_logs[0].topics().get(1),
        Some(&ticket_id),
        "TicketCreated must be indexed by the ticket id"
    );

    assert_eq!(
        logs.len(),
        1,
        "a filtered submit-retryable schedules no auto-redeem, so TicketCreated \
         must be its only log; got {logs:#?}"
    );
}
