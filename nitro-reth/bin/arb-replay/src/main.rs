// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
//! Seed of the classic replay entrypoint (replay.wasm design doc, P3).
//!
//! Reads the chain the host serves and derives the next block's header from it.
//! Alongside, it activates a Stylus program and runs it through the request loop,
//! against whatever `programs` host the runner provides.

use alloy_primitives::B256;
use arb_replay::programs::{ACTIVATE_FIXTURE_WAT, ACTIVATION_PARAMS, INVALID_FIXTURE_WAT};
use arbos::programs::types::ActivationResult;
use cfg_if::cfg_if;
#[cfg(target_family = "wasm")]
use {
    alloy_primitives::hex,
    arb_chain_state::{BlockStateDb, OracleResolver},
    arb_replay::programs::{
        CALLER_FIXTURE_WAT, NEW_PROGRAM_PARAMS, PREPARE_MAX_WASM_SIZE, PROGRAM_PARAMS,
        SET_RESPONSE_PARAMS, contract_call_response, evm_data, parse_contract_call,
    },
    arb_replay::{
        execute::{execute_block, slot_reader},
        replay::{derive_new_block_header, next_message},
    },
    // Wasm-only: natively there is no `wavmio` host to read any of this from.
    arb_wavmio::{HostOracle, WavmioOracle},
    arbos::header::{read_chain_id, read_l2_base_fee},
    nitro_arbutil::evm::{
        api::{EvmApiMethod, Gas, VecReader},
        req::RequestHandler,
        user::UserOutcome,
    },
};

fn main() {
    // TEMPORARY (NIT-5968): remove once the real MEL driver takes over the `mel` build.
    if cfg!(all(feature = "mel", target_family = "wasm")) {
        #[cfg(all(feature = "mel", target_family = "wasm"))]
        {
            // Same host imports as the full build.
            arb_crypto::install();
            let mut oracle = HostOracle::ready();
            let target_parent_chain_block_hash = read_mel_inputs(oracle);
            arb_replay::exit_early::jump_to_recorded_end_state(
                &mut oracle,
                target_parent_chain_block_hash,
            );
        }
        return;
    }
    cfg_if! {
        if #[cfg(target_family = "wasm")] {
            let module_hash = stylus_activation();
            if cfg!(feature = "test-nested-program") {
                let caller = activate(CALLER_FIXTURE_WAT).0.module_hash;
                let mut handler = NestedCall { callee: module_hash };
                stylus_program_lifecycle(caller, CALLER_FIXTURE_WAT, &mut handler);
            } else {
                let mut handler = SET_RESPONSE_PARAMS;
                stylus_program_lifecycle(module_hash, ACTIVATE_FIXTURE_WAT, &mut handler);
            }
            replay_block();
        } else {
            stylus_activation();
        }
    }
}

/// Reads the two parent-chain inputs MEL extraction runs up to, and echoes them
/// so the harness can assert both ends of each call. Returns the target
/// parent-chain block hash, the only one the exit-early stand-in needs.
///
/// An input the host never set (all ones, or zero) traps rather than being used.
/// A config word with non-zero high 12 bytes traps too: it is not an address
/// the host could have padded, so truncating it would hide a host bug.
#[cfg(all(feature = "mel", target_family = "wasm"))]
fn read_mel_inputs(oracle: impl WavmioOracle) -> alloy_primitives::B256 {
    let target_parent_chain_block_hash = oracle.target_parent_chain_block_hash();
    let mel_config_address = oracle.mel_config_address();
    println!(
        "arb-replay mel inputs: ok (target parent-chain block hash {target_parent_chain_block_hash}, mel config {mel_config_address})"
    );
    target_parent_chain_block_hash
}

/// Activates the fixture program and echoes the result, so the harness can assert
/// the ABI end to end. On wasm this reaches the runner through
/// `programs.activate_v2`; natively the same call runs real prover activation on
/// the same bytes.
fn stylus_activation() -> B256 {
    let fixture = if cfg!(feature = "test-invalid-program") {
        INVALID_FIXTURE_WAT
    } else {
        ACTIVATE_FIXTURE_WAT
    };
    let (result, gas) = activate(fixture);
    println!(
        "arb-replay stylus activation: ok (module {}, footprint {}, init {}, cached {}, asm {}, gas left {})",
        result.module_hash,
        result.footprint,
        result.init_gas,
        result.cached_init_gas,
        result.asm_estimate,
        gas
    );
    result.module_hash
}

fn activate(wat: &str) -> (ActivationResult, u64) {
    let p = ACTIVATION_PARAMS;
    let wasm = wat::parse_str(wat).expect("compile activation fixture");
    let mut gas = p.gas;
    let result = arb_stylus::activate_program(
        &wasm,
        &p.codehash,
        p.stylus_version,
        p.arbos_version,
        p.page_limit,
        p.debug,
        &mut gas,
    )
    .expect("activation failed");
    (result, gas)
}

/// Runs the program activated under `module_hash` with the fixture calldata and echoes the
/// outcome.
#[cfg(target_family = "wasm")]
fn stylus_program_lifecycle(
    module_hash: B256,
    wat: &str,
    handler: &mut impl RequestHandler<VecReader>,
) {
    let params = NEW_PROGRAM_PARAMS;
    let (gas_left, outcome) = run_program(module_hash, wat, params.calldata, params.gas, handler);
    let (status, output) = outcome.into_data();
    println!(
        "arb-replay stylus program: ok (gas left {}, status {}, output {})",
        gas_left.0,
        u8::from(status),
        hex::encode(&output),
    );
}

/// Ports of `handleProgramPrepare` and `CallProgramLoop`, as Go's `callProgram` runs them.
#[cfg(target_family = "wasm")]
fn run_program(
    module_hash: B256,
    wat: &str,
    calldata: &[u8],
    gas: u64,
    handler: &mut impl RequestHandler<VecReader>,
) -> (Gas, UserOutcome) {
    let activation = ACTIVATION_PARAMS;
    arb_stylus::prepare_program(
        &module_hash.0,
        &activation.codehash,
        PREPARE_MAX_WASM_SIZE,
        activation.page_limit,
        activation.debug,
        activation.stylus_version,
        || wat::parse_str(wat).expect("compile activation fixture"),
    );
    arb_stylus::call_program_loop(
        &module_hash.0,
        calldata,
        gas,
        &evm_data(module_hash),
        &PROGRAM_PARAMS,
        handler,
    )
}

/// Answers a `ContractCall` by running the `callee` program with the call's
/// calldata and gas.
#[cfg(target_family = "wasm")]
struct NestedCall {
    callee: B256,
}

#[cfg(target_family = "wasm")]
impl RequestHandler<VecReader> for NestedCall {
    fn request(
        &mut self,
        method: EvmApiMethod,
        data: impl AsRef<[u8]>,
    ) -> (Vec<u8>, VecReader, Gas) {
        assert!(
            matches!(method, EvmApiMethod::ContractCall),
            "the caller fixture made a {method:?} request"
        );
        let (calldata, gas) = parse_contract_call(data.as_ref());
        let mut response = SET_RESPONSE_PARAMS;
        let (gas_left, outcome) = run_program(
            self.callee,
            ACTIVATE_FIXTURE_WAT,
            calldata,
            gas,
            &mut response,
        );
        let (status, output) = outcome.into_data();
        contract_call_response(gas, gas_left.0, u8::from(status), output)
    }
}

/// The actual replay body. Currently, just a fraction of the final work.
///
/// Opens the state of the block provided by the host, reads the next message,
/// derives the block header, and executes the block — everything but the state
/// root.
#[cfg(target_family = "wasm")]
fn replay_block() {
    arb_crypto::install();

    // 1. Open the state of the block the host pinned in register 0.
    let wavmio_oracle = HostOracle::ready();
    let last_block_hash = wavmio_oracle.last_block_hash();
    let db = BlockStateDb::open(OracleResolver::new(wavmio_oracle), last_block_hash)
        .expect("the host must serve the block it pinned in register 0");
    let parent = db.header().clone();
    println!(
        "arb-replay last block: ok (number {}, state root {}, mix hash {})",
        parent.number, parent.state_root, parent.mix_hash,
    );

    // 2. Read the message to process, and derive the header it implies.
    let delayed_messages_read = u64::from_be_bytes(parent.nonce.0);
    let message = next_message(wavmio_oracle, delayed_messages_read);
    let base_fee = read_l2_base_fee(&slot_reader(&db)).expect("infallible reads");
    let (derived, header) = derive_new_block_header(&parent, &message, base_fee);
    println!(
        "arb-replay next block: ok (number {}, timestamp {}, l1 block {}, arbos {}, delayed read {}, beneficiary {}, parent {})",
        derived.number,
        derived.timestamp,
        derived.l1_block_number,
        derived.arbos_version,
        u64::from_be_bytes(header.nonce.0),
        header.beneficiary,
        header.parent_hash,
    );

    // 3. Execute it.
    let chain_id = read_chain_id(&slot_reader(&db))
        .expect("infallible reads")
        .expect("ArbOS state must carry a chain id");
    let executed = execute_block(db, &parent, header, &derived, &message, chain_id);
    println!(
        "arb-replay executed: ok (txs {}, receipts {}, gas used {}, send root {}, receipts root {})",
        executed.transactions.len(),
        executed.receipts.len(),
        executed.header.gas_used,
        executed.send_root,
        executed.header.receipts_root,
    );
}
