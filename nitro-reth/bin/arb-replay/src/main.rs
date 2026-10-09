// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
//! Seed of the classic replay entrypoint (replay.wasm design doc, P3).
//!
//! For now it only proves the wasm build works end to end: brotli round-trips through
//! the `arbcompress` host imports, a Stylus program activates and runs through the
//! `programs` host module, and the replay driver's inputs flow through the `wavmio` imports.

use std::mem::MaybeUninit;

use alloy_primitives::{Signature, U256, keccak256};
use arb_replay::{
    arbcrypto::{ECRECOVER_FIXTURE, KECCAK_PAYLOAD},
    programs::{ACTIVATE_FIXTURE_WAT, ACTIVATION_PARAMS},
};
use nitro_brotli::{DEFAULT_WINDOW_SIZE, Dictionary};

fn main() {
    // TEMPORARY (NIT-5968): remove once the real MEL0 driver takes over the `mel_0` build.
    if cfg!(all(feature = "mel_0", target_family = "wasm")) {
        #[cfg(all(feature = "mel_0", target_family = "wasm"))]
        {
            // Same host imports as the full build.
            arb_crypto::install();
            arb_replay::exit_early::jump_to_recorded_end_state(&mut arb_wavmio::HostOracle::ready());
        }
        return;
    }
    brotli_round_trip();
    stylus_activation();
    keccak_hashing();
    signature_recovery();
    #[cfg(target_family = "wasm")]
    stylus_program_lifecycle();
    #[cfg(target_family = "wasm")]
    wavmio_smoke_test();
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

/// Hashes a fixture payload through `alloy_primitives::keccak256` — the same
/// funnel revm, alloy-trie, and tx hashing use. On wasm (with `native-keccak`
/// plus the import rename) the digest comes from the `arbcrypto.keccak256`
/// host import; natively it is computed in-process.
fn keccak_hashing() {
    let digest = keccak256(KECCAK_PAYLOAD);
    println!("arb-replay keccak256: ok (digest {digest})");
}

/// Recovers a fixture signature through alloy's provider-aware funnel — the
/// exact path sender recovery takes in production. On wasm, `arb_crypto`'s
/// installed provider routes it through `arbcrypto.ecrecovery`.
fn signature_recovery() {
    #[cfg(target_family = "wasm")]
    arb_crypto::install();

    let f = &ECRECOVER_FIXTURE;
    let sig = Signature::new(
        U256::from_be_bytes(f.r.0),
        U256::from_be_bytes(f.s.0),
        f.odd_y_parity,
    );
    let signer = alloy_consensus::crypto::secp256k1::recover_signer_unchecked(&sig, f.hash)
        .expect("ecrecovery failed");

    // Under the mocked runner the host answers with a canned key and the
    // harness asserts the derived address; natively (and under real runners)
    // recovery must reproduce the fixture's signer.
    #[cfg(not(target_family = "wasm"))]
    assert_eq!(signer, f.signer, "ecrecovery signer mismatch");

    println!("arb-replay ecrecovery: ok (signer {signer})");
}

/// Prepares the fixture program and runs it through the request loop; echoes each request while
/// answering it with the fixture response, then the outcome.
#[cfg(target_family = "wasm")]
fn stylus_program_lifecycle() {
    use alloy_primitives::hex;
    use arb_replay::programs::{
        EVM_DATA, NEW_PROGRAM_PARAMS, PREPARE_MAX_WASM_SIZE, PROGRAM_PARAMS, SET_RESPONSE_PARAMS,
    };
    use arb_stylus::{Gas, Response};

    let activation = ACTIVATION_PARAMS;
    let params = NEW_PROGRAM_PARAMS;
    let response = SET_RESPONSE_PARAMS;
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
        |method, payload| {
            println!(
                "arb-replay stylus request: {method:?} {}",
                hex::encode(payload)
            );
            Response {
                result: response.result.to_vec(),
                raw_data: response.raw_data.to_vec(),
                cost: Gas(response.gas),
            }
        },
    );
    let (status, output) = outcome.into_data();
    println!(
        "arb-replay stylus program: ok (gas left {}, status {}, output {})",
        gas_left.0,
        u8::from(status),
        hex::encode(&output),
    );
}

/// Exercises every `wavmio` import through the oracle trait. Reads are echoed
/// in the report so the runner can assert the guest saw the mock's data; writes
/// land in the runner's recorded state — together they pin both directions of
/// each call. Wasm-only: natively there is no wavmio host, by design.
#[cfg(target_family = "wasm")]
fn wavmio_smoke_test() {
    use alloy_primitives::{B256, hex};
    use arb_replay::wavmio::WAVMIO_PARAMS;
    use arb_wavmio::{HostOracle, PreimageType, WavmioOracle};

    let p = WAVMIO_PARAMS;
    let mut oracle = HostOracle::ready();

    let last_block = oracle.last_block_hash();
    let inbox_pos = oracle.inbox_position();
    let pos_within = oracle.position_within_message();

    let seq_msg = oracle.read_inbox_message(inbox_pos);
    let delayed_msg = oracle.read_delayed_inbox_message(p.delayed_seq_num);
    let preimage =
        oracle.resolve_typed_preimage(PreimageType::Keccak256, B256::from(p.preimage_hash));
    let cert_ok = oracle.validate_certificate(PreimageType::DACertificate, B256::from(p.cert_hash));

    oracle.set_position_within_message(pos_within + 1);
    oracle.advance_inbox_message();
    oracle.set_last_block_hash(B256::from(p.next_block_hash));
    oracle.set_send_root(B256::from(p.send_root));

    println!(
        "arb-replay wavmio: ok (block {last_block}, inbox {inbox_pos}, pos {pos_within}, seq {}, delayed {}, preimage {}, cert {cert_ok})",
        hex::encode(&seq_msg),
        hex::encode(&delayed_msg),
        hex::encode(&preimage),
    );
}
