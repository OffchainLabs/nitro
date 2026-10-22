// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
//! Seed of the classic replay entrypoint (replay.wasm design doc, P3).
//!
//! Reads the chain the host serves and derives the next block's header from it.
//! Alongside, it activates a Stylus program and runs it through the request loop,
//! against whatever `programs` host the runner provides.

use alloy_primitives::B256;
use arb_replay::programs::{ACTIVATE_FIXTURE_WAT, ACTIVATION_PARAMS, INVALID_FIXTURE_WAT};
use cfg_if::cfg_if;
#[cfg(target_family = "wasm")]
use {
    alloy_primitives::hex,
    arb_chain_state::{BlockStateDb, OracleResolver},
    arb_replay::programs::{
        NEW_PROGRAM_PARAMS, PREPARE_MAX_WASM_SIZE, PROGRAM_PARAMS, SET_RESPONSE_PARAMS, evm_data,
    },
    arb_replay::replay::{derive_new_block_header, next_message},
    // Wasm-only: natively there is no `wavmio` host to read any of this from.
    arb_wavmio::{HostOracle, WavmioOracle},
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
            stylus_program_lifecycle(module_hash);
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
    let p = ACTIVATION_PARAMS;
    let fixture = if cfg!(feature = "test-invalid-program") {
        INVALID_FIXTURE_WAT
    } else {
        ACTIVATE_FIXTURE_WAT
    };
    let wasm = wat::parse_str(fixture).expect("compile activation fixture");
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

/// Prepares the program activated under `module_hash` and runs it through the request loop;
/// echoes each request while answering it with the fixture response, then the outcome.
#[cfg(target_family = "wasm")]
fn stylus_program_lifecycle(module_hash: B256) {
    let activation = ACTIVATION_PARAMS;
    let params = NEW_PROGRAM_PARAMS;
    let mut response = SET_RESPONSE_PARAMS;
    arb_stylus::prepare_program(
        &module_hash.0,
        &activation.codehash,
        PREPARE_MAX_WASM_SIZE,
        activation.page_limit,
        activation.debug,
        activation.stylus_version,
        || wat::parse_str(ACTIVATE_FIXTURE_WAT).expect("compile activation fixture"),
    );
    let (gas_left, outcome) = arb_stylus::call_program_loop(
        &module_hash.0,
        params.calldata,
        params.gas,
        &evm_data(module_hash),
        &PROGRAM_PARAMS,
        &mut response,
    );
    let (status, output) = outcome.into_data();
    println!(
        "arb-replay stylus program: ok (gas left {}, status {}, output {})",
        gas_left.0,
        u8::from(status),
        hex::encode(&output),
    );
}

/// The actual replay body. Currently, just a fraction of the final work.
///
/// Opens the state of the block provided by the host, reads the next message,
/// and derives the block header.
#[cfg(target_family = "wasm")]
fn replay_block() {
    arb_crypto::install();

    // 1. Open the state of the block the host pinned in register 0.
    let wavmio_oracle = HostOracle::ready();
    let last_block_hash = wavmio_oracle.last_block_hash();
    let db = BlockStateDb::open(OracleResolver::new(wavmio_oracle), last_block_hash)
        .expect("the host must serve the block it pinned in register 0");
    let parent = db.header();
    println!(
        "arb-replay last block: ok (number {}, state root {}, mix hash {})",
        parent.number, parent.state_root, parent.mix_hash,
    );

    // 2. Read the message to process, and derive the header it implies.
    let delayed_messages_read = u64::from_be_bytes(parent.nonce.0);
    let message = next_message(wavmio_oracle, delayed_messages_read);
    let (derived, header) = derive_new_block_header(parent, &message);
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
}
