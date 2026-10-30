// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
//! Seed of the classic replay entrypoint (replay.wasm design doc, P3).
//!
//! Reads the chain the host serves, produces the next block from it, and reports
//! that block back through the global state.
//! A Stylus activation and request loop still run alongside, against mocked
//! `programs` imports, until wasm-side execution lands (NIT-5603).

use arb_replay::programs::{ACTIVATE_FIXTURE_WAT, ACTIVATION_PARAMS};
#[cfg(target_family = "wasm")]
use {
    alloy_primitives::hex,
    arb_replay::programs::{
        EVM_DATA, NEW_PROGRAM_PARAMS, PREPARE_MAX_WASM_SIZE, PROGRAM_PARAMS, SET_RESPONSE_PARAMS,
    },
    arb_replay::replay::{ReplayedBlock, replay_block},
    // Wasm-only: natively there is no `wavmio` host to read any of this from.
    arb_wavmio::{HostOracle, WavmioOracle},
};

fn main() {
    // TEMPORARY (NIT-5968): remove once the real MEL driver takes over the `mel` build.
    if cfg!(all(feature = "mel", target_family = "wasm")) {
        #[cfg(all(feature = "mel", target_family = "wasm"))]
        arb_replay::mel_driver::run();
    }
    stylus_activation();
    #[cfg(target_family = "wasm")]
    stylus_program_lifecycle();
    #[cfg(target_family = "wasm")]
    replay_and_report();
}

/// Activates the fixture program and echoes the result, so the harness can assert
/// the ABI end to end. On wasm this reaches the runner through `programs.activate_v2`;
/// natively the same call runs real prover activation on the same bytes.
fn stylus_activation() {
    let p = ACTIVATION_PARAMS;
    let wasm = wat::parse_str(ACTIVATE_FIXTURE_WAT).expect("compile activation fixture");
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
}

/// Prepares the fixture program and runs it through the request loop; echoes each request while
/// answering it with the fixture response, then the outcome.
#[cfg(target_family = "wasm")]
fn stylus_program_lifecycle() {
    let activation = ACTIVATION_PARAMS;
    let params = NEW_PROGRAM_PARAMS;
    let mut response = SET_RESPONSE_PARAMS;
    arb_stylus::prepare_program(
        &params.module_hash,
        &activation.codehash,
        PREPARE_MAX_WASM_SIZE,
        activation.page_limit,
        activation.debug,
        activation.stylus_version,
        || wat::parse_str(ACTIVATE_FIXTURE_WAT).expect("compile activation fixture"),
    );
    let (gas_left, outcome) = arb_stylus::call_program_loop(
        &params.module_hash,
        params.calldata,
        params.gas,
        &EVM_DATA,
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
/// Runs [`replay_block`], echoes what it produced, and reports the new block hash
/// and send root back through the global state.
#[cfg(target_family = "wasm")]
fn replay_and_report() {
    arb_crypto::install();

    let mut oracle = HostOracle::ready();
    let ReplayedBlock {
        parent,
        derived,
        executed,
    } = replay_block(oracle);

    println!(
        "arb-replay last block: ok (number {}, state root {}, mix hash {})",
        parent.number, parent.state_root, parent.mix_hash,
    );
    println!(
        "arb-replay next block: ok (number {}, timestamp {}, l1 block {}, arbos {}, delayed read {}, beneficiary {}, parent {})",
        derived.number,
        derived.timestamp,
        derived.l1_block_number,
        derived.arbos_version,
        u64::from_be_bytes(executed.header.nonce.0),
        executed.header.beneficiary,
        executed.header.parent_hash,
    );

    println!(
        "arb-replay executed: ok (txs {}, receipts {}, gas used {}, send root {}, receipts root {}, state root {})",
        executed.transactions.len(),
        executed.receipts.len(),
        executed.header.gas_used,
        executed.send_root,
        executed.header.receipts_root,
        executed.header.state_root,
    );

    // Report it. The host reads these two registers back; everything above exists to produce
    // them. The inbox position is not among them — the multiplexer already advanced it while
    // popping the message.
    oracle.set_last_block_hash(executed.header.hash());
    oracle.set_send_root(executed.send_root);
    println!(
        "arb-replay global state: ok (block hash {}, send root {})",
        executed.header.hash(),
        executed.send_root,
    );
}
