// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
use std::sync::Arc;

use alloy_consensus::transaction::Recovered;
use alloy_evm::{
    EvmFactory,
    block::{BlockExecutor, BlockExecutorFactory},
    eth::EthBlockExecutionCtx,
};
use alloy_primitives::{Address, B256, Bytes, Signature, TxKind, U256};
use arb_alloy_consensus::tx::{ArbDepositTx, ArbSubmitRetryableTx};
use arb_evm::config::ArbEvmConfig;
use arb_executor_tests::helpers::{
    CHAIN_ID, ExecutorScaffold, ONE_ETH, ONE_GWEI, RECIPIENT, alice, alice_key, balance_of, bob,
    bob_key, charlie, charlie_key, deploy_contract, fund_account, nonce_of, recover, sign_legacy,
};
use arb_primitives::{ArbTransactionSigned, TX_MIN_GAS, signed_tx::ArbTypedTransaction};
use arb_test_utils::{ArbosHarness, EmptyDb};
use reth_chainspec::ChainSpec;
use reth_evm::{ConfigureEvm, EvmEnv};
use revm::{database::State, primitives::hardfork::SpecId};

fn run_multi_tx_block(
    harness: &mut ArbosHarness,
    base_fee: u64,
    chain_id: u64,
    txs: Vec<arb_primitives::ArbTransactionSigned>,
) -> Vec<bool> {
    let chain_spec: Arc<ChainSpec> = Arc::new(ChainSpec::default());
    let cfg = ArbEvmConfig::new(chain_spec);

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

    let evm = cfg
        .block_executor_factory()
        .evm_factory()
        .create_evm(harness.state(), env);

    let exec_ctx = EthBlockExecutionCtx {
        tx_count_hint: Some(txs.len()),
        parent_hash: B256::ZERO,
        parent_beacon_block_root: None,
        ommers: &[],
        withdrawals: None,
        extra_data: vec![0u8; 32].into(),
    };

    let mut executor = cfg
        .block_executor_factory()
        .create_arb_executor(evm, exec_ctx, chain_id);
    executor.apply_pre_execution_changes().expect("pre-exec");

    let mut results = Vec::new();
    for tx in txs {
        let recovered = recover(tx);
        match executor.execute_transaction_without_commit(recovered) {
            Ok(result) => {
                let success = result.result.result.is_success();
                executor.commit_transaction(result).expect("commit");
                results.push(success);
            }
            Err(_) => results.push(false),
        }
    }

    let _ = executor.finish().expect("finish");
    results
}

#[test]
fn three_sequential_transfers_from_same_sender() {
    let mut s = ExecutorScaffold::new();
    let initial = U256::from(10u128 * ONE_ETH);
    fund_account(s.harness.state(), alice(), initial);

    let send = U256::from(ONE_ETH);
    let txs = (0..3u64)
        .map(|nonce| {
            sign_legacy(
                s.chain_id,
                nonce,
                ONE_GWEI,
                21_000,
                TxKind::Call(RECIPIENT),
                send,
                Bytes::new(),
                alice_key(),
            )
        })
        .collect();
    let results = run_multi_tx_block(&mut s.harness, s.base_fee, s.chain_id, txs);

    assert_eq!(results, vec![true, true, true]);
    assert_eq!(nonce_of(s.harness.state(), alice()), 3);
    assert_eq!(
        balance_of(s.harness.state(), RECIPIENT),
        send * U256::from(3u64)
    );
}

#[test]
fn three_transfers_from_three_distinct_senders() {
    let mut s = ExecutorScaffold::new();
    let initial = U256::from(5u128 * ONE_ETH);
    for sender in [alice(), bob(), charlie()] {
        fund_account(s.harness.state(), sender, initial);
    }

    let send = U256::from(ONE_ETH);
    let txs = vec![
        sign_legacy(
            s.chain_id,
            0,
            ONE_GWEI,
            21_000,
            TxKind::Call(RECIPIENT),
            send,
            Bytes::new(),
            alice_key(),
        ),
        sign_legacy(
            s.chain_id,
            0,
            ONE_GWEI,
            21_000,
            TxKind::Call(RECIPIENT),
            send,
            Bytes::new(),
            bob_key(),
        ),
        sign_legacy(
            s.chain_id,
            0,
            ONE_GWEI,
            21_000,
            TxKind::Call(RECIPIENT),
            send,
            Bytes::new(),
            charlie_key(),
        ),
    ];
    let results = run_multi_tx_block(&mut s.harness, s.base_fee, s.chain_id, txs);

    assert_eq!(results, vec![true, true, true]);
    assert_eq!(nonce_of(s.harness.state(), alice()), 1);
    assert_eq!(nonce_of(s.harness.state(), bob()), 1);
    assert_eq!(nonce_of(s.harness.state(), charlie()), 1);
    assert_eq!(
        balance_of(s.harness.state(), RECIPIENT),
        send * U256::from(3u64)
    );
}

#[test]
fn nonce_skip_rejects_second_tx() {
    let mut s = ExecutorScaffold::new();
    fund_account(s.harness.state(), alice(), U256::from(10u128 * ONE_ETH));

    let send = U256::from(ONE_ETH);
    let txs = vec![
        sign_legacy(
            s.chain_id,
            0,
            ONE_GWEI,
            21_000,
            TxKind::Call(RECIPIENT),
            send,
            Bytes::new(),
            alice_key(),
        ),
        sign_legacy(
            s.chain_id,
            5,
            ONE_GWEI,
            21_000,
            TxKind::Call(RECIPIENT),
            send,
            Bytes::new(),
            alice_key(),
        ),
    ];
    let results = run_multi_tx_block(&mut s.harness, s.base_fee, s.chain_id, txs);

    assert!(results[0]);
    assert!(!results[1]);
    assert_eq!(nonce_of(s.harness.state(), alice()), 1);
}

#[test]
fn revert_in_middle_does_not_block_subsequent_txs() {
    let revert_addr = Address::repeat_byte(0xCA);
    let revert_runtime: Vec<u8> = vec![0x60, 0x00, 0x60, 0x00, 0xFD];
    let mut s = ExecutorScaffold::new();
    fund_account(s.harness.state(), alice(), U256::from(10u128 * ONE_ETH));
    deploy_contract(s.harness.state(), revert_addr, revert_runtime, U256::ZERO);

    let send = U256::from(ONE_ETH);
    let txs = vec![
        sign_legacy(
            s.chain_id,
            0,
            ONE_GWEI,
            21_000,
            TxKind::Call(RECIPIENT),
            send,
            Bytes::new(),
            alice_key(),
        ),
        sign_legacy(
            s.chain_id,
            1,
            ONE_GWEI,
            100_000,
            TxKind::Call(revert_addr),
            U256::ZERO,
            Bytes::new(),
            alice_key(),
        ),
        sign_legacy(
            s.chain_id,
            2,
            ONE_GWEI,
            21_000,
            TxKind::Call(RECIPIENT),
            send,
            Bytes::new(),
            alice_key(),
        ),
    ];
    let results = run_multi_tx_block(&mut s.harness, s.base_fee, s.chain_id, txs);

    assert!(results[0]);
    assert!(!results[1]);
    assert!(results[2]);
    assert_eq!(nonce_of(s.harness.state(), alice()), 3);
    assert_eq!(
        balance_of(s.harness.state(), RECIPIENT),
        send * U256::from(2u64)
    );
}

#[test]
fn many_small_transfers_in_one_block() {
    let mut s = ExecutorScaffold::new();
    fund_account(s.harness.state(), alice(), U256::from(100u128 * ONE_ETH));

    const N: u64 = 20;
    let send = U256::from(ONE_ETH / 10);
    let txs = (0..N)
        .map(|nonce| {
            sign_legacy(
                s.chain_id,
                nonce,
                ONE_GWEI,
                21_000,
                TxKind::Call(RECIPIENT),
                send,
                Bytes::new(),
                alice_key(),
            )
        })
        .collect();
    let results = run_multi_tx_block(&mut s.harness, s.base_fee, s.chain_id, txs);

    assert!(results.iter().all(|&ok| ok));
    assert_eq!(nonce_of(s.harness.state(), alice()), N);
    assert_eq!(
        balance_of(s.harness.state(), RECIPIENT),
        send * U256::from(N)
    );
}

#[test]
fn balance_drains_correctly_when_value_plus_gas_exceeds_balance_mid_block() {
    let mut s = ExecutorScaffold::new();
    let initial = U256::from(2u128 * ONE_ETH);
    fund_account(s.harness.state(), alice(), initial);

    let send = U256::from(ONE_ETH);
    let txs = vec![
        sign_legacy(
            s.chain_id,
            0,
            ONE_GWEI,
            21_000,
            TxKind::Call(RECIPIENT),
            send,
            Bytes::new(),
            alice_key(),
        ),
        sign_legacy(
            s.chain_id,
            1,
            ONE_GWEI,
            21_000,
            TxKind::Call(RECIPIENT),
            send,
            Bytes::new(),
            alice_key(),
        ),
        sign_legacy(
            s.chain_id,
            2,
            ONE_GWEI,
            21_000,
            TxKind::Call(RECIPIENT),
            send,
            Bytes::new(),
            alice_key(),
        ),
    ];
    let results = run_multi_tx_block(&mut s.harness, s.base_fee, s.chain_id, txs);

    let successes: usize = results.iter().filter(|&&ok| ok).count();
    assert!(
        (1..=2).contains(&successes),
        "expected 1 or 2 successes, got {successes}"
    );
    let final_recipient = balance_of(s.harness.state(), RECIPIENT);
    assert!(final_recipient <= send * U256::from(2u64));
}

fn set_per_block_gas_limit(state: &mut State<EmptyDb>, limit: u64) {
    let arb_state =
        arbos::arbos_state::ArbosState::open(state, arbos::burn::SystemBurner::new(None, false))
            .expect("open arbos state");
    // SAFETY: re-borrow the backing state to write the gas limit.
    let backend = unsafe { arb_state.backing_storage.state_mut() };
    arb_state
        .l2_pricing_state
        .set_max_per_block_gas_limit(backend, limit)
        .expect("set per-block gas limit");
}

#[test]
fn block_gas_budget_exhaustion_rejects_deposits_and_submit_retryables_too() {
    // A budget that fits exactly two TX_GAS transfers.
    let per_block_gas_limit = 3 * TX_MIN_GAS - 1;

    let mut s = ExecutorScaffold::new().with_funded(&[(alice(), U256::from(10u128 * ONE_ETH))]);
    set_per_block_gas_limit(s.harness.state(), per_block_gas_limit);

    let cfg = s.evm_config();
    let env = s.evm_env();
    let evm = cfg
        .block_executor_factory()
        .evm_factory()
        .create_evm(s.harness.state(), env);
    let exec_ctx = EthBlockExecutionCtx {
        tx_count_hint: Some(4),
        parent_hash: B256::ZERO,
        parent_beacon_block_root: None,
        ommers: &[],
        withdrawals: None,
        extra_data: vec![0u8; 32].into(),
    };
    let mut executor = cfg
        .block_executor_factory()
        .create_arb_executor(evm, exec_ctx, s.chain_id);
    executor.apply_pre_execution_changes().expect("pre-exec");

    let send = U256::from(ONE_ETH);
    let transfer = |nonce: u64| {
        sign_legacy(
            s.chain_id,
            nonce,
            ONE_GWEI,
            TX_MIN_GAS,
            TxKind::Call(RECIPIENT),
            send,
            Bytes::new(),
            alice_key(),
        )
    };

    for nonce in 0..2 {
        let result = executor
            .execute_transaction_without_commit(recover(transfer(nonce)))
            .expect("transfer within budget must execute");
        assert!(result.result.result.is_success());
        executor.commit_transaction(result).expect("commit");
    }
    let err = executor
        .execute_transaction_without_commit(recover(transfer(2)))
        .expect_err("transfer beyond budget must be rejected");
    assert!(
        err.to_string().contains("block gas limit reached"),
        "unexpected error: {err}"
    );

    // Go counts deposits and submit-retryables as user txs: both are discarded
    // once the budget is exhausted.
    let deposit = ArbTransactionSigned::new_unhashed(
        ArbTypedTransaction::Deposit(ArbDepositTx {
            chain_id: U256::from(s.chain_id),
            l1_request_id: B256::repeat_byte(0x01),
            from: bob(),
            to: charlie(),
            value: send,
        }),
        Signature::new(U256::ZERO, U256::ZERO, false),
    );
    let err = executor
        .execute_transaction_without_commit(Recovered::new_unchecked(deposit, bob()))
        .expect_err("deposit beyond budget must be rejected");
    assert!(
        err.to_string().contains("block gas limit reached"),
        "unexpected error: {err}"
    );

    let submit_retryable = ArbTransactionSigned::new_unhashed(
        ArbTypedTransaction::SubmitRetryable(ArbSubmitRetryableTx {
            chain_id: U256::from(s.chain_id),
            request_id: B256::repeat_byte(0x02),
            from: bob(),
            l1_base_fee: U256::from(ONE_GWEI),
            deposit_value: send,
            gas_fee_cap: U256::from(ONE_GWEI),
            gas: 0,
            retry_to: Some(charlie()),
            retry_value: U256::ZERO,
            beneficiary: charlie(),
            max_submission_fee: U256::from(ONE_GWEI),
            fee_refund_addr: charlie(),
            retry_data: Bytes::new(),
        }),
        Signature::new(U256::ZERO, U256::ZERO, false),
    );
    let err = executor
        .execute_transaction_without_commit(Recovered::new_unchecked(submit_retryable, bob()))
        .expect_err("submit-retryable beyond budget must be rejected");
    assert!(
        err.to_string().contains("block gas limit reached"),
        "unexpected error: {err}"
    );
    let _ = executor.finish().expect("finish");

    assert_eq!(
        balance_of(s.harness.state(), RECIPIENT),
        send * U256::from(2u64)
    );
    assert_eq!(balance_of(s.harness.state(), charlie()), U256::ZERO);
}

#[test]
fn deposit_counts_as_user_tx_for_pre_arbos_50_compute_gas_rejection() {
    let per_block_gas_limit = 1_000_000;

    let mut s = ExecutorScaffold::new().with_funded(&[(alice(), U256::from(10u128 * ONE_ETH))]);
    set_per_block_gas_limit(s.harness.state(), per_block_gas_limit);

    let send = U256::from(ONE_ETH);
    let deposit = ArbTransactionSigned::new_unhashed(
        ArbTypedTransaction::Deposit(ArbDepositTx {
            chain_id: U256::from(s.chain_id),
            l1_request_id: B256::repeat_byte(0x01),
            from: bob(),
            to: charlie(),
            value: send,
        }),
        Signature::new(U256::ZERO, U256::ZERO, false),
    );
    // The deposit consumed the first-user-tx bypass, so a transfer whose compute
    // gas exceeds the remaining budget is rejected under ArbOS < 50.
    let oversized = sign_legacy(
        s.chain_id,
        0,
        ONE_GWEI,
        per_block_gas_limit,
        TxKind::Call(RECIPIENT),
        send,
        Bytes::new(),
        alice_key(),
    );
    let results = run_multi_tx_block(
        &mut s.harness,
        s.base_fee,
        s.chain_id,
        vec![deposit, oversized],
    );
    assert_eq!(results, [true, false]);
    assert_eq!(balance_of(s.harness.state(), RECIPIENT), U256::ZERO);
    assert_eq!(balance_of(s.harness.state(), charlie()), send);
}

#[test]
fn failed_user_tx_is_charged_tx_gas_against_the_block_budget() {
    // Room for one TX_GAS charge, not two.
    let per_block_gas_limit = 2 * TX_MIN_GAS - 1;

    let mut s = ExecutorScaffold::new().with_funded(&[(alice(), U256::from(10u128 * ONE_ETH))]);
    set_per_block_gas_limit(s.harness.state(), per_block_gas_limit);

    let cfg = s.evm_config();
    let env = s.evm_env();
    let evm = cfg
        .block_executor_factory()
        .evm_factory()
        .create_evm(s.harness.state(), env);
    let exec_ctx = EthBlockExecutionCtx {
        tx_count_hint: Some(2),
        parent_hash: B256::ZERO,
        parent_beacon_block_root: None,
        ommers: &[],
        withdrawals: None,
        extra_data: vec![0u8; 32].into(),
    };
    let mut executor = cfg
        .block_executor_factory()
        .create_arb_executor(evm, exec_ctx, s.chain_id);
    executor.apply_pre_execution_changes().expect("pre-exec");

    let send = U256::from(ONE_ETH);
    let transfer = |nonce: u64| {
        sign_legacy(
            s.chain_id,
            nonce,
            ONE_GWEI,
            TX_MIN_GAS,
            TxKind::Call(RECIPIENT),
            send,
            Bytes::new(),
            alice_key(),
        )
    };

    // Go charges TX_GAS to the block budget even for a tx that fails validation.
    let err = executor
        .execute_transaction_without_commit(recover(transfer(5)))
        .expect_err("wrong-nonce transfer must be rejected");
    assert!(
        err.to_string().contains("nonce mismatch"),
        "unexpected error: {err}"
    );

    let err = executor
        .execute_transaction_without_commit(recover(transfer(0)))
        .expect_err("transfer after a charged failure must be rejected");
    assert!(
        err.to_string().contains("block gas limit reached"),
        "unexpected error: {err}"
    );
    let _ = executor.finish().expect("finish");

    assert_eq!(balance_of(s.harness.state(), RECIPIENT), U256::ZERO);
    assert_eq!(nonce_of(s.harness.state(), alice()), 0);
}

#[test]
fn failed_user_tx_consumes_the_pre_arbos_50_first_user_tx_bypass() {
    const ARBOS_VERSION: u64 = 30;
    let per_block_gas_limit = 1_000_000;

    let mut s = ExecutorScaffold::new();
    s.harness = ArbosHarness::new()
        .with_arbos_version(ARBOS_VERSION)
        .with_chain_id(CHAIN_ID)
        .initialize();
    s = s.with_funded(&[(alice(), U256::from(10u128 * ONE_ETH))]);
    set_per_block_gas_limit(s.harness.state(), per_block_gas_limit);

    let cfg = s.evm_config();
    let env = s.evm_env();
    let evm = cfg
        .block_executor_factory()
        .evm_factory()
        .create_evm(s.harness.state(), env);
    let exec_ctx = EthBlockExecutionCtx {
        tx_count_hint: Some(2),
        parent_hash: B256::ZERO,
        parent_beacon_block_root: None,
        ommers: &[],
        withdrawals: None,
        extra_data: vec![0u8; 32].into(),
    };
    let mut executor = cfg
        .block_executor_factory()
        .create_arb_executor(evm, exec_ctx, s.chain_id);
    executor.apply_pre_execution_changes().expect("pre-exec");

    let send = U256::from(ONE_ETH);
    let transfer = |nonce: u64, gas_limit: u64| {
        sign_legacy(
            s.chain_id,
            nonce,
            ONE_GWEI,
            gas_limit,
            TxKind::Call(RECIPIENT),
            send,
            Bytes::new(),
            alice_key(),
        )
    };

    let err = executor
        .execute_transaction_without_commit(recover(transfer(5, TX_MIN_GAS)))
        .expect_err("wrong-nonce transfer must be rejected");
    assert!(
        err.to_string().contains("nonce mismatch"),
        "unexpected error: {err}"
    );

    // The failed tx still increments Go's processed user-tx count, so before ArbOS 50 the next
    // tx doesn't get the first-user-tx exemption from the compute-gas check.
    let err = executor
        .execute_transaction_without_commit(recover(transfer(0, per_block_gas_limit)))
        .expect_err("oversized transfer after a counted failure must be rejected");
    assert!(
        err.to_string().contains("block gas limit reached"),
        "unexpected error: {err}"
    );
    let _ = executor.finish().expect("finish");

    assert_eq!(balance_of(s.harness.state(), RECIPIENT), U256::ZERO);
    assert_eq!(nonce_of(s.harness.state(), alice()), 0);
}
