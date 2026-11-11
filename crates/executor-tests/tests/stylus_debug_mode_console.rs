// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

#[cfg(target_arch = "x86_64")]
#[unsafe(no_mangle)]
#[allow(clippy::missing_safety_doc)]
pub unsafe extern "C" fn __rust_probestack() {}

use std::sync::Arc;

use alloy_evm::{
    EvmFactory,
    block::{BlockExecutor, BlockExecutorFactory},
    eth::EthBlockExecutionCtx,
};
use alloy_primitives::{Address, B256, Bytes, TxKind, U256, address};
use arb_evm::{TryCommitTransaction, config::ArbEvmConfig};
use arb_executor_tests::helpers::{
    alice, alice_key, deploy_contract, fund_account, recover, sign_1559,
};
use arb_test_utils::ArbosHarness;
use reth_chainspec::ChainSpec;
use reth_evm::{ConfigureEvm, EvmEnv};
use revm::primitives::hardfork::SpecId;

const CHAIN_ID: u64 = 421614;
const ARBOS_VERSION: u64 = 60;
const ARBWASM: Address = address!("0000000000000000000000000000000000000071");
const ACTIVATE_PROGRAM_SELECTOR: [u8; 4] = [0x58, 0xc7, 0x80, 0xc2];
const BLOCK_NUMBER: u64 = 1_000;
const BLOCK_TIMESTAMP: u64 = 1_771_225_381;
const ACTIVATION_VALUE: u128 = 1_000_000_000_000_000_000;

const PROGRAM: Address = address!("1111111111111111111111111111111111111111");
const PROGRAM_WAT: &str = r#"
(module
    (import "console" "tee_i32" (func $tee_i32 (param i32) (result i32)))
    (memory (export "memory") 0 0)
    (func (export "user_entrypoint") (param $args_len i32) (result i32)
        (call $tee_i32 (i32.const 0))))
"#;

/// Returns `None` when activation fails, or else whether calling the program succeeded.
fn activate_then_call(allow_debug_precompiles: bool) -> Option<bool> {
    let mut harness = ArbosHarness::new()
        .with_arbos_version(ARBOS_VERSION)
        .with_chain_id(CHAIN_ID)
        .initialize();

    fund_account(harness.state(), alice(), U256::from(1u128 << 100));
    let wasm = wat::parse_str(PROGRAM_WAT).expect("program WAT parses");
    let code = arb_stylus::compress_classic_program_code(&wasm).expect("program compresses");
    deploy_contract(harness.state(), PROGRAM, code, U256::ZERO);
    harness
        .state()
        .merge_transitions(revm::database::states::bundle_state::BundleRetention::Reverts);

    let cfg = ArbEvmConfig::with_allow_debug_precompiles(
        Arc::new(ChainSpec::default()),
        allow_debug_precompiles,
    );
    let mut env: EvmEnv<SpecId> = EvmEnv {
        cfg_env: revm::context::CfgEnv::default(),
        block_env: revm::context::BlockEnv::default(),
    };
    env.cfg_env.chain_id = CHAIN_ID;
    env.cfg_env.disable_base_fee = true;
    env.cfg_env.tx_gas_limit_cap = Some(u64::MAX);
    env.block_env.timestamp = U256::from(BLOCK_TIMESTAMP);
    env.block_env.basefee = 100_000_000;
    env.block_env.gas_limit = 1_125_899_906_842_624;
    env.block_env.number = U256::from(BLOCK_NUMBER);

    let evm_factory = cfg.block_executor_factory().evm_factory();
    let block_ctx = arb_context::BlockCtx::new(
        ARBOS_VERSION,
        BLOCK_TIMESTAMP,
        BLOCK_NUMBER,
        BLOCK_NUMBER,
        allow_debug_precompiles,
    );
    evm_factory.stage_ctx(Arc::new(arb_context::ArbPrecompileCtx::with_block(
        Arc::new(block_ctx),
    )));
    let evm = evm_factory.create_evm(harness.state(), env);
    let exec_ctx = EthBlockExecutionCtx {
        tx_count_hint: Some(2),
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
    executor
        .apply_pre_execution_changes()
        .expect("pre-execution changes");

    let mut activate_calldata = ACTIVATE_PROGRAM_SELECTOR.to_vec();
    activate_calldata.extend_from_slice(PROGRAM.into_word().as_slice());
    let activate = sign_1559(
        CHAIN_ID,
        0,
        200_000_000,
        1,
        30_000_000,
        TxKind::Call(ARBWASM),
        U256::from(ACTIVATION_VALUE),
        activate_calldata.into(),
        alice_key(),
    );
    let activation = executor
        .execute_transaction_without_commit(recover(activate))
        .expect("execute activation");
    if !activation.result.result.is_success() {
        return None;
    }
    executor
        .try_commit_transaction(activation)
        .expect("commit activation");

    let call = sign_1559(
        CHAIN_ID,
        1,
        200_000_000,
        1,
        30_000_000,
        TxKind::Call(PROGRAM),
        U256::ZERO,
        Bytes::new(),
        alice_key(),
    );
    let called = executor
        .execute_transaction_without_commit(recover(call))
        .expect("execute call")
        .result
        .result
        .is_success();
    Some(called)
}

#[test]
fn console_program_runs_only_when_debug_precompiles_are_allowed() {
    assert_eq!(activate_then_call(true), Some(true));
    assert_eq!(activate_then_call(false), None);
}
