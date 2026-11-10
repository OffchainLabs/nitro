// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
//! A filtered tx whose nonce is stale fails the nonce precheck, as in Nitro,
//! instead of taking the filtered path and bumping the nonce again.

use alloy_eips::Encodable2718;
use alloy_evm::{
    EvmFactory,
    block::{BlockExecutor, BlockExecutorFactory},
    eth::EthBlockExecutionCtx,
};
use alloy_primitives::{B256, Bytes, TxKind, U256};
use arb_chainspec::arbos_version::ARBOS_VERSION_TRANSACTION_FILTERING;
use arb_executor_tests::helpers::{
    ExecutorScaffold, ONE_ETH, ONE_GWEI, RECIPIENT, alice, alice_key, nonce_of, recover, sign_1559,
};
use arbos::{arbos_state::ArbosState, burn::SystemBurner};
use reth_evm::ConfigureEvm;

#[test]
fn filtered_tx_with_stale_nonce_is_rejected_before_the_filter_hook() {
    let mut scaffold = ExecutorScaffold::new()
        .with_arbos_version(ARBOS_VERSION_TRANSACTION_FILTERING)
        .with_funded(&[(alice(), U256::from(ONE_ETH))]);
    let state = scaffold.harness.state();
    state
        .cache
        .accounts
        .get_mut(&alice())
        .and_then(|cached| cached.account.as_mut())
        .expect("alice")
        .info
        .nonce = 1;

    let tx = sign_1559(
        scaffold.chain_id,
        0,
        10 * ONE_GWEI,
        0,
        700_000,
        TxKind::Call(RECIPIENT),
        U256::ZERO,
        Bytes::new(),
        alice_key(),
    );
    {
        let arb_state =
            ArbosState::open(state, SystemBurner::new(None, false)).expect("open arbos state");
        let mut backend = arb_state.backing_storage.clone();
        arb_state
            .filtered_transactions
            .set(&mut backend, tx.trie_hash(), true)
            .expect("mark filtered");
    }

    let cfg = scaffold.evm_config();
    let env = scaffold.evm_env();
    let evm = cfg
        .block_executor_factory()
        .evm_factory()
        .create_evm(scaffold.harness.state(), env);
    let mut executor = cfg.block_executor_factory().create_arb_executor(
        evm,
        EthBlockExecutionCtx {
            tx_count_hint: Some(1),
            parent_hash: B256::ZERO,
            parent_beacon_block_root: None,
            ommers: &[],
            withdrawals: None,
            slot_number: None,
            extra_data: vec![0u8; 32].into(),
        },
        scaffold.chain_id,
    );
    executor.apply_pre_execution_changes().expect("pre-exec");

    let err = executor
        .execute_transaction_without_commit(recover(tx))
        .expect_err("stale-nonce tx must be rejected even when filtered");
    assert!(
        err.to_string().contains("nonce mismatch"),
        "unexpected error: {err}"
    );
    executor.finish().expect("finish");
    assert_eq!(nonce_of(scaffold.harness.state(), alice()), 1);
}
