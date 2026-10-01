// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
//! Seed of the classic replay entrypoint (replay.wasm design doc, P3).
//!
//! For now it only proves the wasm build works end to end: brotli round-trips through
//! the `arbcompress` host imports, Stylus activation reaches the `programs` host
//! module, and the replay driver's inputs flow through the `wavmio` imports.
//! Built with a stand-in flag (`--features mel_0`) it runs that stand-in and stops.

use std::mem::MaybeUninit;

use alloy_primitives::{Signature, U256, keccak256};
use nitro_brotli::{DEFAULT_WINDOW_SIZE, Dictionary};

fn main() {
    // TEMPORARY (NIT-5889): goes away with `exit_early.rs` once the real MEL0
    // driver takes over the `mel_0` build. `if cfg!` rather than a bare `#[cfg]`
    // block keeps the sections below reachable to the compiler in that build.
    if cfg!(all(feature = "mel_0", target_family = "wasm")) {
        #[cfg(all(feature = "mel_0", target_family = "wasm"))]
        arb_replay::exit_early::jump_to_recorded_end_state(&mut arb_wavmio::HostOracle::ready());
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

/// Hashes a fixture payload through `alloy_primitives::keccak256` — the same
/// funnel revm, alloy-trie, and tx hashing use. On wasm (with `native-keccak`
/// plus the import rename) the digest comes from the `arbcrypto.keccak256`
/// host import; natively it is computed in-process.
fn keccak_hashing() {
    let digest = keccak256(arb_replay::KECCAK_PAYLOAD);
    println!("arb-replay keccak256: ok (digest {digest})");
}

/// Recovers a fixture signature through alloy's provider-aware funnel — the
/// exact path sender recovery takes in production. On wasm, `arb_crypto`'s
/// installed provider routes it through `arbcrypto.ecrecovery`.
fn signature_recovery() {
    #[cfg(target_family = "wasm")]
    arb_crypto::install();

    let f = &arb_replay::ECRECOVER_FIXTURE;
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

/// Prepares, configures, links and starts the fixture program, answers its first request, pops it;
/// echoes each result.
#[cfg(target_family = "wasm")]
fn stylus_program_lifecycle() {
    use alloy_primitives::hex;
    use arb_stylus::programs;

    let activation = arb_replay::ACTIVATION_PARAMS;
    let prepare = arb_replay::PREPARE_PARAMS;
    let config = arb_replay::STYLUS_CONFIG_PARAMS;
    let evm_data = arb_replay::EVM_DATA_PARAMS;
    let params = arb_replay::NEW_PROGRAM_PARAMS;
    let response = arb_replay::SET_RESPONSE_PARAMS;
    arb_stylus::prepare_program(
        &params.module_hash,
        &activation.codehash,
        prepare.max_wasm_size,
        activation.page_limit,
        activation.debug,
        activation.stylus_version,
        || wat::parse_str(arb_replay::ACTIVATE_FIXTURE_WAT).expect("compile activation fixture"),
    );
    let mut req_len = 0u32;
    let (module, req_id, req_type, req_data, next_id) = unsafe {
        let config_handle = programs::create_stylus_config(
            u32::from(config.version),
            config.max_depth,
            config.ink_price,
            u32::from(config.debug),
        );
        let evm_data_handle = programs::create_evm_data_v3(
            evm_data.arbos_version,
            evm_data.block_basefee.as_ptr(),
            evm_data.chain_id,
            evm_data.block_coinbase.as_ptr(),
            evm_data.block_gas_limit,
            evm_data.block_number,
            evm_data.block_timestamp,
            evm_data.contract_address.as_ptr(),
            params.module_hash.as_ptr(),
            evm_data.msg_sender.as_ptr(),
            evm_data.msg_value.as_ptr(),
            evm_data.tx_gas_price.as_ptr(),
            evm_data.tx_origin.as_ptr(),
            u32::from(evm_data.cached),
            evm_data.reentrant,
            0,
        );
        let module = programs::new_program(
            params.module_hash.as_ptr(),
            params.calldata.as_ptr(),
            params.calldata.len() as u32,
            config_handle,
            evm_data_handle,
            params.gas,
        );
        let req_id = programs::start_program(module);
        let req_type = programs::get_request(req_id, &mut req_len);
        let mut req_data = vec![0u8; req_len as usize];
        programs::get_request_data(req_id, req_data.as_mut_ptr());
        programs::set_response(
            req_id,
            response.gas,
            response.result.as_ptr(),
            response.result.len() as u32,
            response.raw_data.as_ptr(),
            response.raw_data.len() as u32,
        );
        let next_id = programs::send_response(req_id);
        programs::pop();
        (module, req_id, req_type, req_data, next_id)
    };
    println!(
        "arb-replay stylus lifecycle: ok (module {module}, req {req_id}, type {req_type}, len {req_len}, data {}, next {next_id})",
        hex::encode(&req_data),
    );
}

/// Exercises every `wavmio` import through the oracle trait. Reads are echoed
/// in the report so the runner can assert the guest saw the mock's data; writes
/// land in the runner's recorded state — together they pin both directions of
/// each call. Wasm-only: natively there is no wavmio host, by design.
#[cfg(target_family = "wasm")]
fn wavmio_smoke_test() {
    use alloy_primitives::{B256, hex};
    use arb_wavmio::{HostOracle, PreimageType, WavmioOracle};

    let p = arb_replay::WAVMIO_PARAMS;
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
