// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
//! Seed of the classic replay entrypoint (replay.wasm design doc, P3).
//!
//! Reads the chain the host serves and derives the next block's header from it.
//! A Stylus activation and request loop still run alongside, against mocked
//! `programs` imports, until wasm-side execution lands (NIT-5603).

use arb_replay::programs::{ACTIVATE_FIXTURE_WAT, ACTIVATION_PARAMS};

fn main() {
    // TEMPORARY (NIT-5968): remove once the real MEL driver takes over the `mel` build.
    if cfg!(all(feature = "mel", target_family = "wasm")) {
        #[cfg(all(feature = "mel", target_family = "wasm"))]
        {
            // Same host imports as the full build.
            arb_crypto::install();
            arb_replay::exit_early::jump_to_recorded_end_state(&mut arb_wavmio::HostOracle::ready());
        }
        return;
    }
    stylus_activation();
    #[cfg(target_family = "wasm")]
    stylus_program_lifecycle();
    #[cfg(target_family = "wasm")]
    last_block();
}

/// Opens the state of the block the host pinned, reads the message that
/// follows it, and derives the header of the block they imply.
///
/// Wasm-only: natively there is no `wavmio` host to read any of it from.
#[cfg(target_family = "wasm")]
fn last_block() {
    // Routes signature recovery through `arbcrypto.ecrecovery`. Nothing on this
    // path recovers yet — execution does, in NIT-6060 — but the provider has to
    // be installed before anything asks, so it is installed with the rest.
    arb_crypto::install();

    use arb_replay::replay::{
        derive_header, next_message, open_last_block, report_derived_block, report_last_block,
    };

    let db = open_last_block(arb_wavmio::HostOracle::ready());
    report_last_block(db.header());

    // The database keeps reading through the same host, so the inbox gets its
    // own handle to it rather than taking the one the state is open over.
    let message = next_message(arb_wavmio::HostOracle::ready(), 0);
    let (derived, header) = derive_header(db.header(), &message);
    report_derived_block(&derived, &header);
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
    use alloy_primitives::hex;
    use arb_replay::programs::{
        EVM_DATA, NEW_PROGRAM_PARAMS, PREPARE_MAX_WASM_SIZE, PROGRAM_PARAMS, SET_RESPONSE_PARAMS,
    };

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
