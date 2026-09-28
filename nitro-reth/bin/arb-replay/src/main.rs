// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
//! Seed of the classic replay entrypoint (replay.wasm design doc, P3).
//!
//! For now it only proves the wasm build works end to end: brotli round-trips through
//! the `arbcompress` host imports, Stylus activation reaches the `programs` host
//! module, and the replay driver's inputs flow through the `wavmio` imports.

use std::mem::MaybeUninit;

use nitro_brotli::{DEFAULT_WINDOW_SIZE, Dictionary};

fn main() {
    brotli_round_trip();
    stylus_activation();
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

/// Prepares the fixture program and runs it through the request loop; echoes each request while
/// answering it with the fixture response, then the outcome.
#[cfg(target_family = "wasm")]
fn stylus_program_lifecycle() {
    use alloy_primitives::{Address, B256, hex};
    use arb_stylus::Gas;
    use arbos::programs::types::{EvmData, ProgParams};

    let activation = arb_replay::ACTIVATION_PARAMS;
    let prepare = arb_replay::PREPARE_PARAMS;
    let config = arb_replay::STYLUS_CONFIG_PARAMS;
    let evm_data_params = arb_replay::EVM_DATA_PARAMS;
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
    let prog_params = ProgParams {
        version: config.version,
        max_depth: config.max_depth,
        ink_price: config.ink_price,
        debug_mode: activation.debug,
    };
    let evm_data = EvmData {
        arbos_version: evm_data_params.arbos_version,
        block_basefee: B256::from(evm_data_params.block_basefee),
        chain_id: evm_data_params.chain_id,
        block_coinbase: Address::from(evm_data_params.block_coinbase),
        block_gas_limit: evm_data_params.block_gas_limit,
        block_number: evm_data_params.block_number,
        block_timestamp: evm_data_params.block_timestamp,
        contract_address: Address::from(evm_data_params.contract_address),
        module_hash: B256::from(params.module_hash),
        msg_sender: Address::from(evm_data_params.msg_sender),
        msg_value: B256::from(evm_data_params.msg_value),
        tx_gas_price: B256::from(evm_data_params.tx_gas_price),
        tx_origin: Address::from(evm_data_params.tx_origin),
        reentrant: evm_data_params.reentrant,
        cached: evm_data_params.cached,
        tracing: false,
        storage_cache_limit: 0,
    };
    let (gas_left, status, output) = arb_stylus::call_program_loop(
        &params.module_hash,
        params.calldata,
        params.gas,
        &evm_data,
        &prog_params,
        |method, payload| {
            println!(
                "arb-replay stylus request: {method:?} {}",
                hex::encode(payload)
            );
            (
                response.result.to_vec(),
                response.raw_data.to_vec(),
                Gas(response.gas),
            )
        },
    );
    println!(
        "arb-replay stylus program: ok (gas left {}, status {}, output {})",
        gas_left.0,
        status as u8,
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
    use arb_wavmio::{HostOracle, PreimageType, WavmioOracle};

    let p = arb_replay::WAVMIO_PARAMS;
    let mut oracle = HostOracle;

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
