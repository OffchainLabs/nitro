// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
//! A filtered submit-retryable still creates its ticket, so its status-0
//! receipt carries TicketCreated as its only log.

use std::sync::Arc;

use alloy_consensus::transaction::Recovered;
use alloy_eips::eip2718::Encodable2718;
use alloy_evm::{
    EvmFactory,
    block::{BlockExecutor, BlockExecutorFactory},
    eth::EthBlockExecutionCtx,
};
use alloy_primitives::{Address, B256, Bytes, Signature, U256, address, keccak256};
use arb_alloy_consensus::tx::ArbSubmitRetryableTx;
use arb_chainspec::arbos_version::ARBOS_VERSION_TRANSACTION_FILTERING;
use arb_evm::config::ArbEvmConfig;
use arb_primitives::{ArbTransactionSigned, signed_tx::ArbTypedTransaction};
use arb_test_utils::ArbosHarness;
use arbos::{arbos_state::ArbosState, burn::SystemBurner};
use reth_chainspec::ChainSpec;
use reth_evm::{ConfigureEvm, EvmEnv};
use revm::{
    context::{BlockEnv, CfgEnv},
    primitives::hardfork::SpecId,
};

const CHAIN_ID: u64 = 421_614;
const BASE_FEE: u64 = 100_000_000;

/// ArbRetryableTx precompile address (0x6e).
const ARB_RETRYABLE_TX: Address = address!("000000000000000000000000000000000000006e");

const SENDER: Address = address!("00000000000000000000000000000000d52983fa");
const BENEFICIARY: Address = address!("00000000000000000000000000000000beef8888");
const RETRY_TO: Address = address!("00000000000000000000000000000000DEC0DEDA");

#[test]
fn filtered_submit_retryable_emits_ticket_created() {
    let mut harness = ArbosHarness::new()
        .with_arbos_version(ARBOS_VERSION_TRANSACTION_FILTERING)
        .with_chain_id(CHAIN_ID)
        .initialize();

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
        retry_data: Bytes::new(),
    };
    let tx = ArbTransactionSigned::new_unhashed(
        ArbTypedTransaction::SubmitRetryable(submit),
        Signature::new(U256::ZERO, U256::ZERO, false),
    );
    let ticket_id = tx.trie_hash();
    {
        let arb_state = ArbosState::open(harness.state(), SystemBurner::new(None, false))
            .expect("open arbos state");
        let mut backend = arb_state.backing_storage.clone();
        arb_state
            .filtered_transactions
            .set(&mut backend, ticket_id, true)
            .expect("mark filtered");
    }

    let cfg = ArbEvmConfig::new(Arc::new(ChainSpec::default()));
    let mut env: EvmEnv<SpecId> = EvmEnv {
        cfg_env: CfgEnv::default(),
        block_env: BlockEnv::default(),
    };
    env.cfg_env.chain_id = CHAIN_ID;
    env.cfg_env.disable_base_fee = true;
    env.block_env.timestamp = U256::from(1_700_000_000u64);
    env.block_env.basefee = BASE_FEE;
    env.block_env.gas_limit = 30_000_000;
    env.block_env.number = U256::from(1u64);

    let evm = cfg
        .block_executor_factory()
        .evm_factory()
        .create_evm(harness.state(), env);
    let exec_ctx = EthBlockExecutionCtx {
        tx_count_hint: Some(1),
        parent_hash: B256::ZERO,
        parent_beacon_block_root: None,
        ommers: &[],
        withdrawals: None,
        slot_number: None,
        extra_data: vec![0u8; 32].into(),
    };
    let mut executor = cfg
        .block_executor_factory()
        .create_arb_executor(evm, exec_ctx, CHAIN_ID);
    executor.arb_ctx.block_timestamp = 1_700_000_000;
    executor.arb_ctx.basefee = U256::from(BASE_FEE);
    executor.arb_ctx.l2_block_number = 1;
    executor.apply_pre_execution_changes().expect("pre");

    let result = executor
        .execute_transaction_without_commit(Recovered::new_unchecked(tx, SENDER))
        .expect("exec");
    let result = &result.result.result;

    assert!(
        !result.is_success(),
        "filtered submit must produce a status-0 receipt"
    );
    let logs: Vec<_> = result
        .logs()
        .iter()
        .map(|log| (log.address, log.topics().to_vec()))
        .collect();
    let ticket_created = keccak256(b"TicketCreated(bytes32)");
    assert_eq!(logs, [(ARB_RETRYABLE_TX, vec![ticket_created, ticket_id])]);
}
