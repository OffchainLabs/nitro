// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
//! A Stylus upfront-abort under a Stylus ancestor stays in the v60 refund gas,
//! because only an outermost Stylus frame's abort is left out, so no v60 refund
//! is due. A Stylus caller forwards through an EVM forwarder into a fresh callee
//! capped below its upfront cost, and the sender's net charge must stay
//! `base_fee * gas_used`.

#[cfg(target_arch = "x86_64")]
#[unsafe(no_mangle)]
#[allow(clippy::missing_safety_doc)]
pub unsafe extern "C" fn __rust_probestack() {}

use std::sync::Arc;

use alloy_consensus::{TxLegacy, transaction::Recovered};
use alloy_evm::{
    EvmFactory,
    block::{BlockExecutor, BlockExecutorFactory},
    eth::EthBlockExecutionCtx,
};
use alloy_primitives::{Address, B256, Bytes, Signature, TxKind, U256, address, hex, keccak256};
use arb_alloy_consensus::tx::{ArbInternalTx, ArbRetryTx};
use arb_chainspec::arbos_version::{ARBOS_VERSION_60, ARBOS_VERSION_61};
use arb_context::{ArbPrecompileCtx, BlockCtx};
use arb_evm::{TryCommitTransaction, config::ArbEvmConfig};
use arb_executor_tests::helpers::{deploy_contract, fund_account};
use arb_primitives::{ArbTransactionSigned, TX_MIN_GAS, signed_tx::ArbTypedTransaction};
use arb_storage::{set_account_code, write_storage_at};
use arb_stylus::{activate_program, decompress_wasm};
use arb_test_utils::{ArbosHarness, EmptyDb};
use arbos::{
    arbos_state::ArbosState,
    burn::SystemBurner,
    internal_tx::encode_start_block,
    programs::{Program, hours_since_arbitrum},
};
use reth_chainspec::ChainSpec;
use reth_evm::{ConfigureEvm, EvmEnv};
use revm::{
    context::{BlockEnv, CfgEnv},
    database::{State, states::bundle_state::BundleRetention},
    primitives::hardfork::SpecId,
};

const CHAIN_ID: u64 = 421614;
const BLOCK_NUMBER: u64 = 1_000;
const BLOCK_TIMESTAMP: u64 = 1_781_272_123;
const BASE_FEE: u128 = 100_000_000;
const L1_BLOCK_NUMBER: u64 = 0x100;
const PARENT_HASH: B256 = B256::ZERO;
const SEQUENCER: Address = address!("a4b000000000000000000073657175656e636572");
const ARBOS_ADDRESS: Address = address!("00000000000000000000000000000000000A4B05");
const NETWORK_FEE_ACCOUNT: Address = address!("71b61c2e250afa05dfc36304d6c91501be0965d8");

const SENDER: Address = address!("d708654494bc0aa70d85579b16471b635b38a304");
const FORWARDER: Address = address!("00000000000000000000000000000000f0f0f0f0");
const PROGRAM: Address = address!("2dc1bad4e0a3af9acf003d65dea54dc568e787d2");
const CALLER: Address = address!("00000000000000000000000000000000cafecafe");
const STORAGE_CLEARER: Address = address!("00000000000000000000000000000000c1ea4e00");
const REFUND_TO: Address = address!("0000000000000000000000000000000000000b0b");
const TICKET_ID: B256 = B256::repeat_byte(0xab);
const RETRY_GAS: u64 = 100_000;

const PROGRAM_HEX: &str = include_str!(concat!(
    "../../spec-tests/fixtures/regression/stylus_nested_oog/program.hex"
));
const CALLER_HEX: &str = include_str!(concat!(
    "../../spec-tests/fixtures/regression/stylus_nested_oog/sol_caller.hex"
));

/// Forwarded gas cap, well below the program's upfront cost.
const GAS_CAP: u16 = 8_000;

const CALLDATA_LEN: u64 = 2_000;
const FLOOR_GAS: u64 = 21_000 + 10 * CALLDATA_LEN;
const SSTORE_CLEARS_REFUND: u64 = 4_800;

fn decode_hex_fixture(fixture: &str) -> Vec<u8> {
    hex::decode(fixture.trim().trim_start_matches("0x")).expect("hex fixture")
}

/// Runtime that copies its calldata to memory, CALLs `target` with `gas_cap`
/// and a zero value, pops the result and STOPs — committing the outer tx
/// regardless of the inner outcome.
fn forwarder_runtime(target: Address, gas_cap: u16) -> Vec<u8> {
    let mut c = Vec::new();
    c.extend_from_slice(&[0x36, 0x60, 0x00, 0x60, 0x00, 0x37]); // CALLDATACOPY(0,0,CALLDATASIZE)
    c.extend_from_slice(&[0x60, 0x00]); // retLen
    c.extend_from_slice(&[0x60, 0x00]); // retOff
    c.push(0x36); // argLen = CALLDATASIZE
    c.extend_from_slice(&[0x60, 0x00]); // argOff
    c.extend_from_slice(&[0x60, 0x00]); // value
    c.push(0x73); // PUSH20 addr
    c.extend_from_slice(target.as_slice());
    c.push(0x61); // PUSH2 gas_cap
    c.extend_from_slice(&gas_cap.to_be_bytes());
    c.push(0xf1); // CALL
    c.push(0x50); // POP
    c.push(0x00); // STOP
    c
}

fn seed_pricing(state: &mut State<EmptyDb>, base_fee: u128) {
    {
        let arb_state =
            ArbosState::open(state, SystemBurner::new(None, false)).expect("open arbos state");
        let mut backend = arb_state.backing_storage.clone();
        arb_state
            .l1_pricing_state
            .set_price_per_unit(&mut backend, U256::ZERO)
            .expect("set l1 price");
        let l2 = &arb_state.l2_pricing_state;
        l2.set_min_base_fee_wei(&mut backend, U256::from(BASE_FEE))
            .expect("min base fee");
        l2.set_base_fee_wei(&mut backend, U256::from(base_fee))
            .expect("base fee");
    }
    state.merge_transitions(BundleRetention::Reverts);
}

fn activate_and_seed_program(state: &mut State<EmptyDb>, code: &[u8], version: u16) {
    let arbos_version = ArbosState::open(state, SystemBurner::new(None, false))
        .expect("open arbos state")
        .arbos_version();
    let code_hash = keccak256(code);
    let wasm = decompress_wasm(code).expect("decompress");
    let mut gas = u64::MAX;
    let activation = activate_program(
        &wasm,
        code_hash.as_ref(),
        version,
        arbos_version,
        u16::MAX,
        false,
        &mut gas,
    )
    .expect("activate");
    {
        let arb_state =
            ArbosState::open(state, SystemBurner::new(None, false)).expect("open arbos state");
        let mut backend = arb_state.backing_storage.clone();
        let mut params = arb_state
            .programs
            .params(&mut backend)
            .expect("load params");
        while params.version < version {
            let next = params.version + 1;
            params.upgrade_to_version(next).expect("upgrade params");
        }
        arb_state
            .programs
            .save_params(&mut backend, &params)
            .expect("save params");
        arb_state
            .programs
            .set_module_hash(&mut backend, code_hash, activation.module_hash)
            .expect("set module hash");
        arb_state
            .programs
            .set_program(
                &mut backend,
                code_hash,
                Program {
                    version,
                    init_cost: activation.init_gas,
                    cached_cost: activation.cached_init_gas,
                    footprint: activation.footprint,
                    asm_estimate_kb: activation.asm_estimate.div_ceil(1024),
                    activated_at: hours_since_arbitrum(BLOCK_TIMESTAMP),
                    age_seconds: 0,
                    cached: false,
                },
            )
            .expect("set program");
    }
    state.merge_transitions(BundleRetention::Reverts);
}

fn read_balance(state: &mut State<EmptyDb>, a: Address) -> U256 {
    state
        .cache
        .accounts
        .get(&a)
        .and_then(|c| c.account.as_ref())
        .map(|x| x.info.balance)
        .unwrap_or(U256::ZERO)
}

fn seed_stylus_contracts(state: &mut State<EmptyDb>) {
    let program_code = decode_hex_fixture(PROGRAM_HEX);
    set_account_code(state, PROGRAM, Bytes::from(program_code.clone())).expect("set account code");
    activate_and_seed_program(state, &program_code, 3);
    let caller_code = decode_hex_fixture(CALLER_HEX);
    set_account_code(state, CALLER, Bytes::from(caller_code.clone())).expect("set account code");
    activate_and_seed_program(state, &caller_code, 3);
    deploy_contract(
        state,
        FORWARDER,
        forwarder_runtime(PROGRAM, GAS_CAP),
        U256::ZERO,
    );
}

fn seed_storage_clearer(state: &mut State<EmptyDb>) {
    deploy_contract(
        state,
        STORAGE_CLEARER,
        vec![0x60, 0x00, 0x60, 0x00, 0x55, 0x00],
        U256::ZERO,
    );
    write_storage_at(state, STORAGE_CLEARER, U256::ZERO, U256::from(1)).expect("seed storage slot");
    {
        let arb_state =
            ArbosState::open(state, SystemBurner::new(None, false)).expect("open arbos state");
        let mut backend = arb_state.backing_storage.clone();
        arb_state
            .features
            .set_calldata_price_increase(&mut backend, true)
            .expect("enable calldata price increase");
    }
    state.merge_transitions(BundleRetention::Reverts);
}

fn execute_in_block(
    arbos_version: u64,
    seed: impl FnOnce(&mut State<EmptyDb>),
    base_fee: u128,
    tx: ArbTransactionSigned,
    sender: Address,
    account: Address,
) -> (u64, U256, U256) {
    let mut harness = ArbosHarness::new()
        .with_arbos_version(arbos_version)
        .with_chain_id(CHAIN_ID)
        .with_network_fee_account(NETWORK_FEE_ACCOUNT)
        .initialize();
    seed(harness.state());
    fund_account(
        harness.state(),
        SENDER,
        U256::from(10u128).pow(U256::from(18u64)),
    );
    seed_pricing(harness.state(), base_fee);
    let account_before = read_balance(harness.state(), account);

    let chain_spec: Arc<ChainSpec> = Arc::new(ChainSpec::default());
    let cfg = ArbEvmConfig::new(chain_spec);

    let mut env: EvmEnv<SpecId> = EvmEnv {
        cfg_env: CfgEnv::default(),
        block_env: BlockEnv::default(),
    };
    env.cfg_env.chain_id = CHAIN_ID;
    env.cfg_env.disable_base_fee = true;
    env.cfg_env.disable_eip7623 = true;
    env.cfg_env.tx_gas_limit_cap = Some(u64::MAX);
    env.block_env.timestamp = U256::from(BLOCK_TIMESTAMP);
    env.block_env.basefee = base_fee as u64;
    env.block_env.gas_limit = 1_125_899_906_842_624;
    env.block_env.number = U256::from(BLOCK_NUMBER);
    env.block_env.prevrandao = Some(B256::from(U256::from(1u64)));
    env.block_env.difficulty = U256::from(1u64);
    env.block_env.beneficiary = SEQUENCER;

    let evm_factory = cfg.block_executor_factory().evm_factory();
    let block_ctx = BlockCtx::new(
        arbos_version,
        BLOCK_TIMESTAMP,
        BLOCK_NUMBER,
        L1_BLOCK_NUMBER,
        false,
    );
    evm_factory.stage_ctx(Arc::new(ArbPrecompileCtx::with_block(Arc::new(block_ctx))));

    let evm = evm_factory.create_evm(harness.state(), env);
    let exec_ctx = EthBlockExecutionCtx {
        tx_count_hint: Some(2),
        parent_hash: PARENT_HASH,
        parent_beacon_block_root: None,
        ommers: &[],
        withdrawals: None,
        slot_number: None,
        extra_data: vec![0u8; 32].into(),
    };
    let mut executor = cfg
        .block_executor_factory()
        .create_arb_executor(evm, exec_ctx, CHAIN_ID);
    executor.arb_ctx.block_timestamp = BLOCK_TIMESTAMP;
    executor.arb_ctx.basefee = U256::from(base_fee);
    executor.arb_ctx.l2_block_number = BLOCK_NUMBER;
    executor.arb_ctx.l1_block_number = L1_BLOCK_NUMBER;
    executor.apply_pre_execution_changes().expect("pre-exec");

    let sb = ArbTransactionSigned::new_unhashed(
        ArbTypedTransaction::Internal(ArbInternalTx {
            chain_id: U256::from(CHAIN_ID),
            data: encode_start_block(U256::ZERO, L1_BLOCK_NUMBER, BLOCK_NUMBER, 0).into(),
        }),
        Signature::new(U256::ZERO, U256::ZERO, false),
    );
    let r = executor
        .execute_transaction_without_commit(Recovered::new_unchecked(sb, ARBOS_ADDRESS))
        .expect("startblock");
    executor.try_commit_transaction(r).expect("commit sb");

    let result = executor
        .execute_transaction_without_commit(Recovered::new_unchecked(tx, sender))
        .expect("tx");
    assert!(result.result.result.is_success(), "tx must succeed");
    let gas_used = result.result.result.tx_gas_used();
    executor.try_commit_transaction(result).expect("commit tx");
    let _ = executor.finish().expect("finish");

    let account_after = read_balance(harness.state(), account);
    (gas_used, account_before, account_after)
}

fn run_user_tx(
    arbos_version: u64,
    seed: impl FnOnce(&mut State<EmptyDb>),
    base_fee: u128,
    to: Address,
    call_data: Vec<u8>,
) -> (u64, U256) {
    let tx = ArbTransactionSigned::new_unhashed(
        ArbTypedTransaction::Legacy(TxLegacy {
            chain_id: Some(CHAIN_ID),
            nonce: 0,
            gas_price: base_fee,
            gas_limit: 2_000_000,
            to: TxKind::Call(to),
            value: U256::ZERO,
            input: Bytes::from(call_data),
        }),
        Signature::new(U256::ZERO, U256::ZERO, false),
    );
    let (gas_used, sender_before, sender_after) =
        execute_in_block(arbos_version, seed, base_fee, tx, SENDER, SENDER);
    (gas_used, sender_before - sender_after)
}

fn seed_retryable(state: &mut State<EmptyDb>) {
    fund_account(
        state,
        NETWORK_FEE_ACCOUNT,
        U256::from(10u128).pow(U256::from(18u64)),
    );
    {
        let arb_state =
            ArbosState::open(state, SystemBurner::new(None, false)).expect("open arbos state");
        let mut backend = arb_state.backing_storage.clone();
        arb_state
            .retryable_state
            .create_retryable(
                &mut backend,
                TICKET_ID,
                BLOCK_TIMESTAMP + 604_800,
                SENDER,
                Some(FORWARDER),
                U256::ZERO,
                REFUND_TO,
                &[],
            )
            .expect("create retryable");
    }
    state.merge_transitions(BundleRetention::Reverts);
}

fn run_retry_tx(arbos_version: u64, base_fee: u128) -> (u64, U256) {
    let retry = ArbTransactionSigned::new_unhashed(
        ArbTypedTransaction::Retry(ArbRetryTx {
            chain_id: U256::from(CHAIN_ID),
            nonce: 0,
            from: SENDER,
            gas_fee_cap: U256::from(base_fee),
            gas: RETRY_GAS,
            to: Some(FORWARDER),
            value: U256::ZERO,
            data: Bytes::new(),
            ticket_id: TICKET_ID,
            refund_to: REFUND_TO,
            max_refund: U256::from(10u128).pow(U256::from(18u64)),
            submission_fee_refund: U256::ZERO,
        }),
        Signature::new(U256::ZERO, U256::ZERO, false),
    );
    let (gas_used, refund_to_before, refund_to_after) = execute_in_block(
        arbos_version,
        seed_retryable,
        base_fee,
        retry,
        SENDER,
        REFUND_TO,
    );
    (gas_used, refund_to_after - refund_to_before)
}

#[test]
fn nested_upfront_oog_under_stylus_earns_no_refund() {
    let mut call_data = keccak256(b"forward(address,bytes)")[..4].to_vec();
    let data_offset = U256::from(0x40);
    let data_length = U256::ZERO;
    call_data.extend_from_slice(FORWARDER.into_word().as_slice());
    call_data.extend_from_slice(&data_offset.to_be_bytes::<32>());
    call_data.extend_from_slice(&data_length.to_be_bytes::<32>());
    let (gas_used, paid) = run_user_tx(
        ARBOS_VERSION_60,
        seed_stylus_contracts,
        BASE_FEE,
        CALLER,
        call_data,
    );
    let expected = U256::from(gas_used) * U256::from(BASE_FEE);
    assert_eq!(
        paid,
        expected,
        "sender net charge must equal base_fee * gas_used (no refund); gas_used={gas_used} paid={paid} expected={expected}, over-refund={}",
        expected.saturating_sub(paid),
    );
}

#[test]
fn upfront_oog_without_stylus_ancestor_is_refunded() {
    let (gas_used, paid) = run_user_tx(
        ARBOS_VERSION_60,
        seed_stylus_contracts,
        BASE_FEE,
        FORWARDER,
        Vec::new(),
    );
    let expected = U256::from(gas_used - u64::from(GAS_CAP)) * U256::from(BASE_FEE);
    assert_eq!(
        paid, expected,
        "the gas drained by the outermost Stylus abort must be refunded; gas_used={gas_used} paid={paid} expected={expected}",
    );
}

#[test]
fn floor_priced_tx_is_refunded_on_floor_plus_storage_refund() {
    let (gas_used, paid) = run_user_tx(
        ARBOS_VERSION_60,
        seed_storage_clearer,
        2 * BASE_FEE,
        STORAGE_CLEARER,
        vec![0u8; CALLDATA_LEN as usize],
    );
    assert_eq!(gas_used, FLOOR_GAS, "the calldata floor must set gas used");
    let expected = U256::from(FLOOR_GAS + SSTORE_CLEARS_REFUND) * U256::from(BASE_FEE);
    assert_eq!(
        paid, expected,
        "sender must pay the floor plus the storage refund at the state base fee; paid={paid} expected={expected}",
    );
}

#[test]
fn upfront_oog_without_stylus_ancestor_is_not_refunded_at_arbos_61() {
    let (gas_used, paid) = run_user_tx(
        ARBOS_VERSION_61,
        seed_stylus_contracts,
        BASE_FEE,
        FORWARDER,
        Vec::new(),
    );
    assert_eq!(paid, U256::from(gas_used) * U256::from(BASE_FEE));
}

#[test]
fn floor_priced_tx_is_not_refunded_at_arbos_61() {
    let (gas_used, paid) = run_user_tx(
        ARBOS_VERSION_61,
        seed_storage_clearer,
        2 * BASE_FEE,
        STORAGE_CLEARER,
        vec![0u8; CALLDATA_LEN as usize],
    );
    assert_eq!(gas_used, FLOOR_GAS);
    assert_eq!(paid, U256::from(FLOOR_GAS) * U256::from(2 * BASE_FEE));
}

#[test]
fn retry_is_refunded_at_arbos_60_and_not_at_arbos_61() {
    let block_base_fee = 2 * BASE_FEE;
    let (gas_used_at_60, refund_at_60) = run_retry_tx(ARBOS_VERSION_60, block_base_fee);
    let (gas_used_at_61, refund_at_61) = run_retry_tx(ARBOS_VERSION_61, block_base_fee);
    assert_eq!(gas_used_at_60, TX_MIN_GAS);
    assert_eq!(gas_used_at_61, TX_MIN_GAS);
    let unused_gas_refund = U256::from(RETRY_GAS - TX_MIN_GAS) * U256::from(block_base_fee);
    assert_eq!(refund_at_61, unused_gas_refund);
    assert_eq!(
        refund_at_60,
        unused_gas_refund + U256::from(TX_MIN_GAS) * U256::from(block_base_fee - BASE_FEE)
    );
}
