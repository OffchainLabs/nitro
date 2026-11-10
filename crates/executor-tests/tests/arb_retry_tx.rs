// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
use std::sync::Arc;

use alloy_consensus::transaction::{Recovered, SignerRecoverable, TxHashRef};
use alloy_evm::{
    Evm, EvmFactory,
    block::{BlockExecutor, BlockExecutorFactory},
    eth::EthBlockExecutionCtx,
};
use alloy_primitives::{Address, B256, Bytes, Signature, TxKind, U256, address, keccak256};
use arb_alloy_consensus::tx::ArbRetryTx;
use arb_evm::{
    ArbBlockExecutor, ArbEvm, ArbReceiptBuilder, TryCommitTransaction, config::ArbEvmConfig,
};
use arb_executor_tests::helpers::{
    ExecutorScaffold, ONE_ETH, ONE_GWEI, RECIPIENT, alice, alice_key, balance_of, deploy_contract,
    fund_account, nonce_of, recover, sign_legacy,
};
use arb_primitives::{ArbTransactionSigned, signed_tx::ArbTypedTransaction};
use arb_test_utils::{ArbosHarness, EmptyDb};
use arbos::retryables::{RETRYABLE_LIFETIME_SECONDS, retryable_escrow_address};
use reth_chainspec::ChainSpec;
use reth_evm::{ConfigureEvm, EvmEnv};
use revm::{
    bytecode::opcode::{CALL, CALLDATACOPY, CALLDATASIZE, POP, PUSH0, PUSH1, PUSH3, STOP},
    database::State,
    inspector::NoOpInspector,
    primitives::hardfork::SpecId,
};

type TestExecutor<'a> = ArbBlockExecutor<
    'a,
    ArbEvm<&'a mut State<EmptyDb>, NoOpInspector>,
    &'a Arc<ChainSpec>,
    &'a ArbReceiptBuilder,
>;

fn retry_env(base_fee: u64, chain_id: u64) -> EvmEnv<SpecId> {
    let mut env: EvmEnv<SpecId> = EvmEnv {
        cfg_env: revm::context::CfgEnv::default(),
        block_env: revm::context::BlockEnv::default(),
    };
    env.cfg_env.chain_id = chain_id;
    env.cfg_env.disable_base_fee = true;
    env.block_env.timestamp = U256::from(1_700_000_000u64);
    env.block_env.basefee = base_fee;
    env.block_env.gas_limit = 30_000_000;
    env.block_env.number = U256::from(1u64);
    env.block_env.prevrandao = Some(B256::from(U256::from(1u64)));
    env.block_env.difficulty = U256::from(1u64);
    env
}

fn build_executor<'a>(
    harness: &'a mut ArbosHarness,
    cfg: &'a ArbEvmConfig,
    env: EvmEnv<SpecId>,
    tx_count_hint: usize,
) -> Result<TestExecutor<'a>, String> {
    let chain_id = env.cfg_env.chain_id;
    let timestamp = env.block_env.timestamp.to::<u64>();
    let base_fee = env.block_env.basefee;
    let block_number = env.block_env.number.to::<u64>();
    let evm = cfg
        .block_executor_factory()
        .evm_factory()
        .create_evm(harness.state(), env);

    let exec_ctx = EthBlockExecutionCtx {
        tx_count_hint: Some(tx_count_hint),
        parent_hash: B256::ZERO,
        parent_beacon_block_root: None,
        ommers: &[],
        withdrawals: None,
        slot_number: None,
        extra_data: vec![0u8; 32].into(),
    };
    let mut executor = cfg
        .block_executor_factory()
        .create_arb_executor(evm, exec_ctx, chain_id);
    executor.arb_ctx.block_timestamp = timestamp;
    executor.arb_ctx.basefee = U256::from(base_fee);
    executor.arb_ctx.l2_block_number = block_number;
    executor
        .apply_pre_execution_changes()
        .map_err(|e| format!("pre: {e}"))?;
    Ok(executor)
}

fn run_tx(
    harness: &mut ArbosHarness,
    base_fee: u64,
    chain_id: u64,
    tx: ArbTransactionSigned,
    sender: Address,
) -> Result<bool, String> {
    let cfg = ArbEvmConfig::new(Arc::new(ChainSpec::default()));
    let mut executor = build_executor(harness, &cfg, retry_env(base_fee, chain_id), 1)?;
    let recovered = Recovered::new_unchecked(tx, sender);
    let result = executor
        .execute_transaction_without_commit(recovered)
        .map_err(|e| format!("exec: {e}"))?;
    let success = result.result.result.is_success();
    executor
        .try_commit_transaction(result)
        .map_err(|e| format!("commit: {e}"))?;
    let _ = executor.finish().map_err(|e| format!("finish: {e}"))?;
    Ok(success)
}

fn zero_sig() -> Signature {
    Signature::new(U256::ZERO, U256::ZERO, false)
}

#[test]
fn retry_tx_redeems_existing_retryable() {
    let mut s = ExecutorScaffold::new();
    let chain_id = s.chain_id;
    let sender = alice();
    let refund_to = address!("0000000000000000000000000000000000000B0B");
    let recipient = address!("00000000000000000000000000000000DEC0DEDA");

    let ticket_id = B256::repeat_byte(0xAB);
    let retry_value = U256::from(ONE_ETH / 2);
    let escrow = retryable_escrow_address(ticket_id);

    fund_account(s.harness.state(), sender, U256::from(10u128 * ONE_ETH));
    fund_account(s.harness.state(), escrow, retry_value);

    let state_ptr = s.harness.state_ptr();
    s.harness
        .retryable_state()
        .create_retryable(
            unsafe { &mut *state_ptr },
            ticket_id,
            1_700_000_000 + 604_800,
            sender,
            Some(recipient),
            retry_value,
            refund_to,
            &[],
        )
        .unwrap();

    let retry_tx = ArbRetryTx {
        chain_id: U256::from(chain_id),
        nonce: 0,
        from: sender,
        gas_fee_cap: U256::from(ONE_GWEI),
        gas: 100_000,
        to: Some(recipient),
        value: retry_value,
        data: Bytes::new(),
        ticket_id,
        refund_to,
        max_refund: U256::ZERO,
        submission_fee_refund: U256::ZERO,
    };

    let tx = ArbTransactionSigned::new_unhashed(ArbTypedTransaction::Retry(retry_tx), zero_sig());

    let recipient_before = balance_of(s.harness.state(), recipient);
    let sender_before = balance_of(s.harness.state(), sender);
    let nonce_before = nonce_of(s.harness.state(), sender);
    let success = run_tx(&mut s.harness, s.base_fee, chain_id, tx, sender).expect("exec");
    assert!(success, "retry tx should succeed");

    let recipient_after = balance_of(s.harness.state(), recipient);
    assert_eq!(
        recipient_after - recipient_before,
        retry_value,
        "recipient should receive the retry value"
    );
    assert_eq!(
        balance_of(s.harness.state(), sender),
        sender_before,
        "retry gas is prepaid and must not charge the redeemer"
    );
    assert_eq!(
        nonce_of(s.harness.state(), sender),
        nonce_before + 1,
        "successful retry should increment the redeemer nonce once"
    );

    let state_ptr = s.harness.state_ptr();
    let rs = s.harness.retryable_state();
    assert!(
        rs.open_retryable(unsafe { &mut *state_ptr }, ticket_id, 1_700_000_000)
            .unwrap()
            .is_none(),
        "successful retry should delete the retryable"
    );
}

#[test]
fn retry_tx_failure_keeps_retryable_alive() {
    let mut s = ExecutorScaffold::new();
    let chain_id = s.chain_id;
    let sender = alice();
    let refund_to = address!("0000000000000000000000000000000000000B0B");
    let revert_contract = address!("00000000000000000000000000000000DEADFACE");

    let ticket_id = B256::repeat_byte(0xCD);
    let retry_value = U256::from(ONE_ETH / 4);
    let escrow = retryable_escrow_address(ticket_id);

    fund_account(s.harness.state(), sender, U256::from(10u128 * ONE_ETH));
    fund_account(s.harness.state(), escrow, retry_value);
    arb_executor_tests::helpers::deploy_contract(
        s.harness.state(),
        revert_contract,
        vec![0x60, 0x00, 0x60, 0x00, 0xFD],
        U256::ZERO,
    );

    let state_ptr = s.harness.state_ptr();
    s.harness
        .retryable_state()
        .create_retryable(
            unsafe { &mut *state_ptr },
            ticket_id,
            1_700_000_000 + 604_800,
            sender,
            Some(revert_contract),
            retry_value,
            refund_to,
            &[],
        )
        .unwrap();

    let retry_tx = ArbRetryTx {
        chain_id: U256::from(chain_id),
        nonce: 0,
        from: sender,
        gas_fee_cap: U256::from(ONE_GWEI),
        gas: 100_000,
        to: Some(revert_contract),
        value: retry_value,
        data: Bytes::new(),
        ticket_id,
        refund_to,
        max_refund: U256::ZERO,
        submission_fee_refund: U256::ZERO,
    };

    let tx = ArbTransactionSigned::new_unhashed(ArbTypedTransaction::Retry(retry_tx), zero_sig());

    let _ = run_tx(&mut s.harness, s.base_fee, chain_id, tx, sender).expect("exec");

    let state_ptr = s.harness.state_ptr();
    let rs = s.harness.retryable_state();
    assert!(
        rs.open_retryable(unsafe { &mut *state_ptr }, ticket_id, 1_700_000_000)
            .unwrap()
            .is_some(),
        "failed retry must keep the retryable in state"
    );
}

#[test]
fn rejected_retry_tx_rolls_back_prepaid_gas_transition() {
    let mut s = ExecutorScaffold::new();
    let chain_id = s.chain_id;
    let sender = alice();
    let refund_to = address!("0000000000000000000000000000000000000B0B");
    let recipient = address!("00000000000000000000000000000000DEC0DEDA");
    let ticket_id = B256::repeat_byte(0xEE);

    let state_ptr = s.harness.state_ptr();
    s.harness
        .retryable_state()
        .create_retryable(
            unsafe { &mut *state_ptr },
            ticket_id,
            1_700_000_000 + 604_800,
            sender,
            Some(recipient),
            U256::ZERO,
            refund_to,
            &[1, 1],
        )
        .unwrap();

    let retry_tx = ArbRetryTx {
        chain_id: U256::from(chain_id),
        nonce: 0,
        from: sender,
        gas_fee_cap: U256::from(ONE_GWEI),
        gas: 21_000,
        to: Some(recipient),
        value: U256::ZERO,
        data: Bytes::from(vec![1, 1]),
        ticket_id,
        refund_to,
        max_refund: U256::ZERO,
        submission_fee_refund: U256::ZERO,
    };
    let tx = ArbTransactionSigned::new_unhashed(ArbTypedTransaction::Retry(retry_tx), zero_sig());
    let balance_before = balance_of(s.harness.state(), sender);

    let cfg = ArbEvmConfig::new(Arc::new(ChainSpec::default()));
    let mut executor =
        build_executor(&mut s.harness, &cfg, retry_env(s.base_fee, chain_id), 1).expect("pre-exec");
    let cache_before = executor.inner.evm().db().cache.clone();
    let transitions_before = executor.inner.evm().db().transition_state.clone();
    let bundle_before = executor.inner.evm().db().bundle_state.clone();
    let block_hashes_before = executor.inner.evm().db().block_hashes.clone();
    let bal_before = executor.inner.evm().db().bal_state.clone();

    let err = executor
        .execute_transaction_without_commit(Recovered::new_unchecked(tx, sender))
        .expect_err("intrinsic gas must reject the retry");
    assert!(
        err.to_string().contains("21032") && err.to_string().contains("21000"),
        "unexpected error: {err}"
    );
    assert_eq!(executor.inner.evm().db().cache, cache_before);
    assert_eq!(
        executor.inner.evm().db().transition_state,
        transitions_before
    );
    assert_eq!(executor.inner.evm().db().bundle_state, bundle_before);
    assert_eq!(executor.inner.evm().db().block_hashes, block_hashes_before);
    assert_eq!(executor.inner.evm().db().bal_state, bal_before);
    executor
        .finish()
        .expect("rejected retry must leave no balance delta");

    assert_eq!(balance_of(s.harness.state(), sender), balance_before);
}

/// ArbRetryableTx precompile address (0x6e).
const ARB_RETRYABLE_TX: Address = address!("000000000000000000000000000000000000006e");

fn redeem_calldata(ticket: B256) -> Bytes {
    let mut data = keccak256(b"redeem(bytes32)")[..4].to_vec();
    data.extend_from_slice(ticket.as_slice());
    data.into()
}

#[test]
fn scheduled_redeems_execute_in_fifo_order_across_generations() {
    // The block-recipe rule under test: retries scheduled by a committed tx join the BACK of the
    // block-scoped queue, so a retry scheduled by another retry runs after the already-queued
    // siblings.
    let mut s = ExecutorScaffold::new().with_funded(&[(alice(), U256::from(10u128 * ONE_ETH))]);
    let chain_id = s.chain_id;
    let sender = alice();
    let refund_to = address!("0000000000000000000000000000000000000B0B");
    let timeout = s.timestamp + 604_800;

    let t1 = B256::repeat_byte(0x01);
    let t2 = B256::repeat_byte(0x02);
    let t3 = B256::repeat_byte(0x03);

    {
        let state_ptr = s.harness.state_ptr();
        let rs = s.harness.retryable_state();
        // t1's retry redeems t3 from within its own execution (a retry scheduling a retry);
        // t2 and t3 are zero-value no-ops.
        rs.create_retryable(
            unsafe { &mut *state_ptr },
            t1,
            timeout,
            sender,
            Some(ARB_RETRYABLE_TX),
            U256::ZERO,
            refund_to,
            &redeem_calldata(t3),
        )
        .unwrap();
        for ticket in [t2, t3] {
            rs.create_retryable(
                unsafe { &mut *state_ptr },
                ticket,
                timeout,
                sender,
                Some(RECIPIENT),
                U256::ZERO,
                refund_to,
                &[],
            )
            .unwrap();
        }
    }

    let cfg = s.evm_config();
    let env = s.evm_env();
    let mut executor = build_executor(&mut s.harness, &cfg, env, 5).expect("pre-exec");

    // Two user txs redeem t1 and t2 through the precompile: the queue becomes [r1, r2].
    for (nonce, ticket) in [(0u64, t1), (1, t2)] {
        let tx = sign_legacy(
            chain_id,
            nonce,
            ONE_GWEI,
            2_000_000,
            TxKind::Call(ARB_RETRYABLE_TX),
            U256::ZERO,
            redeem_calldata(ticket),
            alice_key(),
        );
        let res = executor
            .execute_transaction_without_commit(recover(tx))
            .expect("redeem exec");
        assert!(res.result.result.is_success(), "manual redeem must succeed");
        executor.try_commit_transaction(res).expect("redeem commit");
    }

    // Drain like the producer: pop one, execute, commit; retries scheduled along the way
    // (r1 redeems t3, scheduling r3) join the back.
    let mut executed = Vec::new();
    while let Some(retry) = executor.next_scheduled_tx().expect("next scheduled tx") {
        let ArbTypedTransaction::Retry(inner) = retry.inner() else {
            panic!("scheduled tx is not a retry");
        };
        executed.push(inner.ticket_id);

        let res = executor
            .execute_transaction_without_commit(retry.try_into_recovered().expect("recover"))
            .expect("retry exec");
        assert!(res.result.result.is_success(), "retry must succeed");
        executor.try_commit_transaction(res).expect("retry commit");
    }
    let _ = executor.finish().expect("finish");

    assert_eq!(
        executed,
        vec![t1, t2, t3],
        "retries must execute in FIFO order across generations (r3 behind r2)"
    );
}

/// In Arbitrum One block 494496230 one transaction redeemed the same ticket twice. The first
/// retry deletes the ticket, so the second retry must be dropped instead of failing.
#[test]
fn retry_for_ticket_redeemed_earlier_in_block_is_skipped() {
    let mut scaffold =
        ExecutorScaffold::new().with_funded(&[(alice(), U256::from(10u128 * ONE_ETH))]);
    let chain_id = scaffold.chain_id;
    let refund_to = address!("0000000000000000000000000000000000000B0B");
    let double_redeemer = address!("00000000000000000000000000000000000D0B1E");
    let ticket = B256::repeat_byte(0x01);

    // memory[0..] = calldata
    let mut code = vec![CALLDATASIZE, PUSH0, PUSH0, CALLDATACOPY];
    let call_redeem = [
        PUSH0,        // retSize = 0, ignore returned value
        PUSH0,        // retOffset = 0
        CALLDATASIZE, // argsSize
        PUSH0,        // argsOffset
        PUSH0,        // value
        PUSH1,        // address
        0x6e,         // ArbRetryableTx precompile
        PUSH3,        // gas - redeem donates all gas it receives to the retry, so cap each call
        0x0f,
        0x00,
        0x00,
        CALL,
        POP, // drop the success flag; a failed redeem shows up in the RedeemScheduled count
    ];
    code.extend_from_slice(&call_redeem);
    code.extend_from_slice(&call_redeem);
    code.push(STOP);
    deploy_contract(scaffold.harness.state(), double_redeemer, code, U256::ZERO);

    {
        let state_pointer = scaffold.harness.state_ptr();
        scaffold
            .harness
            .retryable_state()
            .create_retryable(
                unsafe { &mut *state_pointer },
                ticket,
                scaffold.timestamp + RETRYABLE_LIFETIME_SECONDS,
                alice(),
                Some(RECIPIENT),
                U256::ZERO,
                refund_to,
                &[],
            )
            .unwrap();
    }

    let evm_config = scaffold.evm_config();
    let evm_env = scaffold.evm_env();
    let mut executor =
        build_executor(&mut scaffold.harness, &evm_config, evm_env, 3).expect("pre-exec");

    let double_redeem = sign_legacy(
        chain_id,
        0,
        ONE_GWEI,
        10_000_000,
        TxKind::Call(double_redeemer),
        U256::ZERO,
        redeem_calldata(ticket),
        alice_key(),
    );
    let execution = executor
        .execute_transaction_without_commit(recover(double_redeem))
        .expect("double redeem exec");
    assert!(
        execution.result.result.is_success(),
        "double redeem must succeed"
    );
    let redeem_scheduled =
        keccak256(b"RedeemScheduled(bytes32,bytes32,uint64,uint64,address,uint256,uint256)");
    let scheduled_count = execution
        .result
        .result
        .logs()
        .iter()
        .filter(|log| log.topics().first() == Some(&redeem_scheduled))
        .count();
    assert_eq!(scheduled_count, 2, "both redeems must schedule a retry");
    executor
        .try_commit_transaction(execution)
        .expect("double redeem commit");
    assert_eq!(
        executor.redeem_queue.len(),
        2,
        "both redeems must queue a retry"
    );

    let mut executed_tickets = Vec::new();
    while let Some(retry) = executor.next_scheduled_tx().expect("next scheduled tx") {
        let ArbTypedTransaction::Retry(retry_transaction) = retry.inner() else {
            panic!("scheduled tx is not a retry");
        };
        assert!(
            executed_tickets.is_empty(),
            "the retry for the already redeemed ticket must be skipped"
        );
        executed_tickets.push(retry_transaction.ticket_id);

        let execution = executor
            .execute_transaction_without_commit(retry.try_into_recovered().expect("recover"))
            .expect("retry exec");
        assert!(execution.result.result.is_success(), "retry must succeed");
        executor
            .try_commit_transaction(execution)
            .expect("retry commit");
    }
    let _ = executor.finish().expect("finish");

    assert_eq!(
        executed_tickets,
        vec![ticket],
        "only the first retry may execute"
    );
}

#[test]
fn redeem_returns_the_scheduled_retry_tx_hash() {
    let mut scaffold =
        ExecutorScaffold::new().with_funded(&[(alice(), U256::from(10u128 * ONE_ETH))]);
    let chain_id = scaffold.chain_id;
    let refund_to = address!("0000000000000000000000000000000000000B0B");
    let redeem_logger = address!("00000000000000000000000000000000000D0B1E");
    let ticket = B256::repeat_byte(0x01);

    let code = vec![
        0x36, 0x60, 0x00, 0x60, 0x00, 0x37, 0x60, 0x20, 0x60, 0x00, 0x36, 0x60, 0x00, 0x60, 0x00,
        0x60, 0x6e, 0x5a, 0xf1, 0x50, 0x60, 0x20, 0x60, 0x00, 0xa0, 0x00,
    ];
    deploy_contract(scaffold.harness.state(), redeem_logger, code, U256::ZERO);

    {
        let state_pointer = scaffold.harness.state_ptr();
        scaffold
            .harness
            .retryable_state()
            .create_retryable(
                unsafe { &mut *state_pointer },
                ticket,
                scaffold.timestamp + 604_800,
                alice(),
                Some(RECIPIENT),
                U256::ZERO,
                refund_to,
                &[],
            )
            .unwrap();
    }

    let evm_config = scaffold.evm_config();
    let evm_env = scaffold.evm_env();
    let mut executor =
        build_executor(&mut scaffold.harness, &evm_config, evm_env, 2).expect("pre-exec");

    let redeem = sign_legacy(
        chain_id,
        0,
        ONE_GWEI,
        10_000_000,
        TxKind::Call(redeem_logger),
        U256::ZERO,
        redeem_calldata(ticket),
        alice_key(),
    );
    let execution = executor
        .execute_transaction_without_commit(recover(redeem))
        .expect("redeem exec");
    assert!(execution.result.result.is_success(), "redeem must succeed");
    let logs = execution.result.result.logs();
    let returned_hash = logs
        .iter()
        .find(|log| log.address == redeem_logger)
        .map(|log| B256::from_slice(&log.data.data))
        .expect("redeem return value log");
    let redeem_scheduled =
        keccak256(b"RedeemScheduled(bytes32,bytes32,uint64,uint64,address,uint256,uint256)");
    let event_hash = logs
        .iter()
        .find(|log| log.topics().first() == Some(&redeem_scheduled))
        .map(|log| log.topics()[2])
        .expect("RedeemScheduled log");
    executor
        .try_commit_transaction(execution)
        .expect("redeem commit");

    let scheduled = executor
        .next_scheduled_tx()
        .expect("next scheduled tx")
        .expect("scheduled retry");
    let scheduled_hash = *scheduled.tx_hash();
    let _ = executor.finish().expect("finish");

    assert_eq!(event_hash, scheduled_hash);
    assert_eq!(returned_hash, scheduled_hash);
}
