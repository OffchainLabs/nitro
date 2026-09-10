// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
//! Seed of the classic replay entrypoint (replay.wasm design doc, P3).
//!
//! For now it only proves the wasm build works end to end: brotli round-trips through
//! the `arbcompress` host imports, and Stylus activation reaches the `programs` host
//! module — both resolved by whichever runner instantiates the module.

use std::mem::MaybeUninit;

use nitro_brotli::{DEFAULT_WINDOW_SIZE, Dictionary};

fn main() {
    brotli_round_trip();
    stylus_activation();
}

/// Round-trips a payload through the raw `arbcompress` host imports.
fn brotli_round_trip() {
    let payload = b"arb-replay brotli test payload ".repeat(16);

    let compressed = nitro_brotli::compress(&payload, 11, DEFAULT_WINDOW_SIZE, Dictionary::Empty)
        .expect("compress failed");

    let mut buf = vec![MaybeUninit::<u8>::uninit(); payload.len() + 64];
    let decompressed = nitro_brotli::decompress_fixed(&compressed, &mut buf, Dictionary::Empty)
        .expect("decompress failed");
    assert_eq!(decompressed, payload, "brotli round-trip mismatch");

    println!(
        "arb-replay brotli round-trip: ok ({} -> {} bytes)",
        payload.len(),
        compressed.len()
    );
}

/// Activates the fixture program and echoes the result, so the harness can assert
/// the ABI end to end. On wasm this reaches the runner through `programs.activate_v2`;
/// natively the same call runs real prover activation on the same bytes.
fn stylus_activation() {
    let p = arb_replay::ACTIVATION_PARAMS;
    let wasm =
        wat::parse_str(arb_replay::ACTIVATE_FIXTURE_WAT).expect("compile activation fixture");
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
