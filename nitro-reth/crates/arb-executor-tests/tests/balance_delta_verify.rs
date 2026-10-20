// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
use std::sync::Arc;

use alloy_evm::{
    Evm, EvmFactory,
    block::{BlockExecutor, BlockExecutorFactory},
    eth::EthBlockExecutionCtx,
};
use alloy_primitives::{Address, B256, Bytes, Signature, TxKind, U256, address, keccak256};
use arb_alloy_consensus::tx::ArbDepositTx;
use arb_context::{ArbPrecompileCtx, BlockCtx};
use arb_evm::TryCommitTransaction;
use arb_executor_tests::helpers::{
    CHAIN_ID, ExecutorScaffold, ONE_ETH, ONE_GWEI, alice, alice_key, recover, sign_legacy,
};
use arb_primitives::{ArbTransactionSigned, signed_tx::ArbTypedTransaction};
use arb_test_utils::ArbosHarness;
use reth_evm::ConfigureEvm;
use revm::{
    database::{
        State,
        states::{AccountStatus, TransitionAccount},
    },
    state::AccountInfo,
};

const ARBNATIVETOKENMANAGER: Address = address!("0000000000000000000000000000000000000073");

/// ADDRESS; SELFDESTRUCT: a constructor that destroys the new contract, burning its value.
const SELFDESTRUCT_SELF_INITCODE: [u8; 2] = [0x30, 0xff];

fn stage_debug_ctx(cfg: &arb_evm::config::ArbEvmConfig, s: &ExecutorScaffold, arbos_version: u64) {
    let block = BlockCtx::new(arbos_version, s.timestamp, 0, s.block_number, true);
    cfg.block_executor_factory()
        .evm_factory()
        .stage_ctx(Arc::new(ArbPrecompileCtx::with_block(Arc::new(block))));
}

fn run_block(
    s: &mut ExecutorScaffold,
    debug_arbos_version: Option<u64>,
    txs: Vec<arb_primitives::ArbTransactionSigned>,
    inject: impl FnOnce(&mut State<arb_test_utils::EmptyDb>),
) -> Result<(), String> {
    let cfg = s.evm_config();
    if let Some(version) = debug_arbos_version {
        stage_debug_ctx(&cfg, s, version);
    }
    let env = s.evm_env();
    let chain_id = s.chain_id;
    let evm = cfg
        .block_executor_factory()
        .evm_factory()
        .create_evm(s.harness.state(), env);
    let exec_ctx = EthBlockExecutionCtx {
        tx_count_hint: Some(txs.len()),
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
    executor.apply_pre_execution_changes().expect("pre-exec");
    for tx in txs {
        let result = executor
            .execute_transaction_without_commit(recover(tx))
            .expect("execute");
        assert!(
            result.result.result.is_success(),
            "{:?}",
            result.result.result
        );
        executor.try_commit_transaction(result).expect("commit");
    }
    inject(executor.inner.evm.db_mut());
    executor.finish().map(|_| ()).map_err(|e| e.to_string())
}

fn shift_balance(
    state: &mut State<arb_test_utils::EmptyDb>,
    addr: Address,
    before: U256,
    after: U256,
) {
    let info = |balance| AccountInfo {
        balance,
        ..Default::default()
    };
    state.apply_transition(vec![(
        addr,
        TransitionAccount {
            info: Some(info(after)),
            status: AccountStatus::Changed,
            previous_info: Some(info(before)),
            previous_status: AccountStatus::Loaded,
            storage: Default::default(),
            storage_was_destroyed: false,
        },
    )]);
}

#[test]
fn minted_funds_fail_the_block() {
    let mut s = ExecutorScaffold::new();
    let err = run_block(&mut s, None, vec![], |state| {
        shift_balance(state, alice(), U256::ZERO, U256::from(1u64));
    })
    .unwrap_err();
    assert!(
        err.contains("unexpected balance delta 1 (expected 0)"),
        "{err}"
    );
}

#[test]
fn burnt_funds_fail_the_block_in_debug_mode() {
    let mut s = ExecutorScaffold::new();
    let err = run_block(&mut s, Some(30), vec![], |state| {
        shift_balance(state, alice(), U256::from(1u64), U256::ZERO);
    })
    .unwrap_err();
    assert!(
        err.contains("unexpected balance delta -1 (expected 0)"),
        "{err}"
    );
}

fn selfdestruct_self_create_tx(s: &ExecutorScaffold) -> arb_primitives::ArbTransactionSigned {
    sign_legacy(
        s.chain_id,
        0,
        ONE_GWEI,
        200_000,
        TxKind::Create,
        U256::from(ONE_ETH),
        Bytes::from(SELFDESTRUCT_SELF_INITCODE.to_vec()),
        alice_key(),
    )
}

#[test]
fn selfdestruct_to_self_burn_is_expected() {
    let mut s = ExecutorScaffold::new().with_funded(&[(alice(), U256::from(10u128 * ONE_ETH))]);
    let tx = selfdestruct_self_create_tx(&s);
    run_block(&mut s, Some(30), vec![tx], |_| {}).unwrap();
}

#[test]
fn selfdestruct_burn_is_not_carried_into_a_later_deposit() {
    let mut s = ExecutorScaffold::new().with_funded(&[(alice(), U256::from(10u128 * ONE_ETH))]);
    let selfdestruct = selfdestruct_self_create_tx(&s);
    let deposit = ArbTransactionSigned::new_unhashed(
        ArbTypedTransaction::Deposit(ArbDepositTx {
            chain_id: U256::from(s.chain_id),
            l1_request_id: B256::repeat_byte(0x01),
            from: alice(),
            to: alice(),
            value: U256::from(ONE_ETH),
        }),
        Signature::new(U256::ZERO, U256::ZERO, false),
    );
    run_block(&mut s, Some(30), vec![selfdestruct, deposit], |_| {}).unwrap();
}

fn native_token_call(
    nonce: u64,
    method: &str,
    amount: U256,
) -> arb_primitives::ArbTransactionSigned {
    let mut data = keccak256(method.as_bytes())[..4].to_vec();
    data.extend_from_slice(&amount.to_be_bytes::<32>());
    sign_legacy(
        CHAIN_ID,
        nonce,
        ONE_GWEI,
        200_000,
        TxKind::Call(ARBNATIVETOKENMANAGER),
        U256::ZERO,
        Bytes::from(data),
        alice_key(),
    )
}

#[test]
fn native_token_mint_and_burn_are_expected() {
    const ARBOS_VERSION: u64 = 41;
    let mut s = ExecutorScaffold::new();
    s.harness = ArbosHarness::new()
        .with_arbos_version(ARBOS_VERSION)
        .with_chain_id(CHAIN_ID)
        .initialize();
    s = s.with_funded(&[(alice(), U256::from(10u128 * ONE_ETH))]);
    {
        let state_ptr = s.harness.state_ptr();
        let arbos = s.harness.arbos_state();
        // SAFETY: same aliasing pattern as the other executor tests; the arbos handle only
        // touches storage slots through the backend.
        let backend: &mut _ = unsafe { &mut *state_ptr };
        arbos
            .native_token_owners
            .add(backend, alice())
            .expect("add native token owner");
    }
    s.harness
        .state()
        .merge_transitions(revm::database::states::bundle_state::BundleRetention::Reverts);

    let txs = vec![
        native_token_call(0, "mintNativeToken(uint256)", U256::from(5u64)),
        native_token_call(1, "burnNativeToken(uint256)", U256::from(2u64)),
    ];
    run_block(&mut s, Some(ARBOS_VERSION), txs, |_| {}).unwrap();
}
