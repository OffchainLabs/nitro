// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
//! Executes `arb-replay.wasm` — rewritten to the machine host ABI by
//! `arb-replay-abi` — under a JIT-style wasmer runner with *mocked*
//! `arbcompress`, `arbcrypto`, and `programs` imports. The mocks are only
//! consistent with each other (marker framing instead of real compression,
//! marker-prefixed keccak digests, a canned recovery pubkey), so the guest's
//! sections succeed only if every call crossed the import boundary — silently
//! reaching any real implementation would produce mismatched output. The mocks
//! also record the guest's arguments, pinning each ABI end to end.

#![cfg(not(target_family = "wasm"))]

use std::{env, path::PathBuf, process::Command};

use alloy_primitives::{Address, B256};
use caller_env::{
    ExecEnv, GuestPtr, MemAccess,
    wasip1_stub::host as wasi,
    wasmer_traits::{HasMemory, WasmerMem},
};
use nitro_brotli::{BrotliStatus, DEFAULT_WINDOW_SIZE, Dictionary};
use wasmer::{
    Function, FunctionEnv, FunctionEnvMut, Imports, Instance, Memory, Module, RuntimeError, Store,
    imports,
};

/// Prefix the mock compressor frames its output with.
const MOCK_MARKER: &[u8] = b"MOCK";

#[derive(Default)]
struct RunnerEnv {
    memory: Option<Memory>,
    time: u64,
    rand_state: u32,
    stdout: Vec<u8>,
    compress_params: Option<(u32, u32, Dictionary)>,
    decompress_dictionary: Option<Dictionary>,
    activation: Option<ActivationCall>,
    fail_activation: bool,
    keccak_preimages: Vec<Vec<u8>>,
    ecrecover_calls: Vec<([u8; 32], [u8; 65])>,
    fail_ecrecovery: bool,
}

/// Everything the guest passed to `programs.activate_v2`, for ABI pinning.
#[derive(Debug, PartialEq)]
struct ActivationCall {
    wasm: Vec<u8>,
    codehash: [u8; 32],
    stylus_version: u32,
    arbos_version: u64,
    debug: u32,
    page_limit: u16,
    gas: u64,
    err_buf_len: u32,
}

/// Canned results the mock runner reports back through the out-pointers.
const MOCK_MODULE_HASH: [u8; 32] = [0x42; 32];
const MOCK_FOOTPRINT: u16 = 77;
const MOCK_ASM_ESTIMATE: u32 = 0xAABB_CCDD;
const MOCK_INIT_GAS: u16 = 0x1234;
const MOCK_CACHED_INIT_GAS: u16 = 0x0567;
const MOCK_ACTIVATION_GAS_COST: u64 = 12_345;
const MOCK_ACTIVATION_ERROR: &[u8] = b"mock activation rejection";

/// The canned public key the ecrecovery mock always answers with.
fn mock_pubkey() -> [u8; 65] {
    let mut pubkey = [0x42; 65];
    pubkey[0] = 0x04; // SEC1 uncompressed tag
    pubkey
}

/// The keccak mock's answer: deterministically wrong (marker-prefixed), so a
/// guest digest matching it can only have come from the host.
fn marked_keccak(preimage: &[u8]) -> B256 {
    alloy_primitives::keccak256([MOCK_MARKER, preimage].concat())
}

/// Mock `arbcrypto.keccak256`: records the preimage, answers marked.
fn mock_keccak256(
    mut ctx: FunctionEnvMut<RunnerEnv>,
    in_buf_ptr: GuestPtr,
    in_buf_len: u32,
    out_buf_ptr: GuestPtr,
) {
    let (data, store) = ctx.data_and_store_mut();
    let mut mem = WasmerMem::new(data.memory(), store);
    let preimage = mem.read_slice(in_buf_ptr, in_buf_len as usize);
    mem.write_slice(out_buf_ptr, marked_keccak(&preimage).as_slice());
    data.keccak_preimages.push(preimage);
}

/// Mock `arbcrypto.ecrecovery`: records the arguments (pinning the 32/65-byte
/// ABI), then answers with the canned pubkey — or the RecoveryFailed status.
fn mock_ecrecovery(
    mut ctx: FunctionEnvMut<RunnerEnv>,
    hash_ptr: GuestPtr,
    hash_len: u32,
    sig_ptr: GuestPtr,
    sig_len: u32,
    pub_ptr: GuestPtr,
) -> u32 {
    let (data, store) = ctx.data_and_store_mut();
    let fail = data.fail_ecrecovery;
    let mut mem = WasmerMem::new(data.memory(), store);
    assert_eq!(hash_len, 32, "guest passed a non-standard hash length");
    assert_eq!(sig_len, 65, "guest passed a non-standard sig length");
    data.ecrecover_calls
        .push((mem.read_fixed(hash_ptr), mem.read_fixed(sig_ptr)));
    if fail {
        return 4; // RecoveryFailed
    }
    mem.write_slice(pub_ptr, &mock_pubkey());
    0 // success
}

/// Mock `programs.activate_v2`: records every argument and writes distinctive
/// values through each out-pointer, so the guest's echo pins the whole ABI.
#[allow(clippy::too_many_arguments)]
fn mock_activate_v2(
    mut ctx: FunctionEnvMut<RunnerEnv>,
    wasm_ptr: GuestPtr,
    wasm_size: u32,
    pages_ptr: GuestPtr,
    asm_estimate_ptr: GuestPtr,
    init_gas_ptr: GuestPtr,
    cached_init_gas_ptr: GuestPtr,
    stylus_version: u32,
    arbos_version: u64,
    debug: u32,
    codehash: GuestPtr,
    module_hash_ptr: GuestPtr,
    gas_ptr: GuestPtr,
    err_buf: GuestPtr,
    err_buf_len: u32,
) -> u32 {
    let (data, store) = ctx.data_and_store_mut();
    let fail = data.fail_activation;
    let mut mem = WasmerMem::new(data.memory(), store);

    let gas = mem.read_u64(gas_ptr);
    data.activation = Some(ActivationCall {
        wasm: mem.read_slice(wasm_ptr, wasm_size as usize),
        codehash: mem.read_fixed(codehash),
        stylus_version,
        arbos_version,
        debug,
        page_limit: mem.read_u16(pages_ptr),
        gas,
        err_buf_len,
    });

    if fail {
        assert!(MOCK_ACTIVATION_ERROR.len() as u32 <= err_buf_len);
        mem.write_slice(err_buf, MOCK_ACTIVATION_ERROR);
        mem.write_u64(gas_ptr, 0);
        mem.write_u16(pages_ptr, 0);
        mem.write_u32(asm_estimate_ptr, 0);
        mem.write_u16(init_gas_ptr, 0);
        mem.write_u16(cached_init_gas_ptr, 0);
        mem.write_slice(module_hash_ptr, &[0u8; 32]);
        return MOCK_ACTIVATION_ERROR.len() as u32;
    }

    mem.write_u16(pages_ptr, MOCK_FOOTPRINT);
    mem.write_u32(asm_estimate_ptr, MOCK_ASM_ESTIMATE);
    mem.write_u16(init_gas_ptr, MOCK_INIT_GAS);
    mem.write_u16(cached_init_gas_ptr, MOCK_CACHED_INIT_GAS);
    mem.write_slice(module_hash_ptr, &MOCK_MODULE_HASH);
    mem.write_u64(gas_ptr, gas - MOCK_ACTIVATION_GAS_COST);
    0 // success
}

impl HasMemory for RunnerEnv {
    fn memory(&self) -> Memory {
        self.memory.clone().expect("memory not set in RunnerEnv")
    }
}

impl ExecEnv for RunnerEnv {
    fn advance_time(&mut self, ns: u64) {
        self.time += ns;
    }

    fn get_time(&self) -> u64 {
        self.time
    }

    fn next_rand_u32(&mut self) -> u32 {
        self.rand_state = self.rand_state.wrapping_add(1);
        self.rand_state
    }

    fn print_string(&mut self, bytes: &[u8]) {
        self.stdout.extend_from_slice(bytes);
    }
}

/// Writes `data` to the guest's output buffer, honoring the in/out length pointer.
fn write_output(mem: &mut WasmerMem, out_buf_ptr: GuestPtr, out_len_ptr: GuestPtr, data: &[u8]) {
    let capacity = mem.read_u32(out_len_ptr);
    assert!(
        data.len() as u32 <= capacity,
        "guest output buffer too small: {} > {capacity}",
        data.len()
    );
    mem.write_slice(out_buf_ptr, data);
    mem.write_u32(out_len_ptr, data.len() as u32);
}

/// Mock `arbcompress.brotli_compress`: frames the input as `MOCK + input`.
#[allow(clippy::too_many_arguments)]
fn mock_compress(
    mut ctx: FunctionEnvMut<RunnerEnv>,
    in_buf_ptr: GuestPtr,
    in_buf_len: u32,
    out_buf_ptr: GuestPtr,
    out_len_ptr: GuestPtr,
    level: u32,
    window_size: u32,
    dictionary: Dictionary,
) -> BrotliStatus {
    let (data, store) = ctx.data_and_store_mut();
    data.compress_params = Some((level, window_size, dictionary));
    let mut mem = WasmerMem::new(data.memory(), store);

    let input = mem.read_slice(in_buf_ptr, in_buf_len as usize);
    let framed = [MOCK_MARKER, &input].concat();
    write_output(&mut mem, out_buf_ptr, out_len_ptr, &framed);
    BrotliStatus::Success
}

/// Mock `arbcompress.brotli_decompress`: strips the `MOCK` frame.
fn mock_decompress(
    mut ctx: FunctionEnvMut<RunnerEnv>,
    in_buf_ptr: GuestPtr,
    in_buf_len: u32,
    out_buf_ptr: GuestPtr,
    out_len_ptr: GuestPtr,
    dictionary: Dictionary,
) -> BrotliStatus {
    let (data, store) = ctx.data_and_store_mut();
    data.decompress_dictionary = Some(dictionary);
    let mut mem = WasmerMem::new(data.memory(), store);

    let input = mem.read_slice(in_buf_ptr, in_buf_len as usize);
    let payload = input
        .strip_prefix(MOCK_MARKER)
        .expect("guest passed data the mock compressor did not produce");
    write_output(&mut mem, out_buf_ptr, out_len_ptr, payload);
    BrotliStatus::Success
}

/// Extracts `(in, out)` from the guest's "(<in> -> <out> bytes)" report.
fn parse_sizes(stdout: &str) -> (usize, usize) {
    let (_, tail) = stdout.split_once('(').expect("no sizes in guest output");
    let (in_len, tail) = tail.split_once(" -> ").expect("malformed size report");
    let (out_len, _) = tail.split_once(" bytes").expect("malformed size report");
    (in_len.parse().unwrap(), out_len.parse().unwrap())
}

/// Builds `arb-replay.wasm` in release mode (the profile we ship) and returns its path.
fn build_wasm() -> PathBuf {
    let manifest_dir = PathBuf::from(env!("CARGO_MANIFEST_DIR"));
    let workspace_root = manifest_dir.parent().unwrap().parent().unwrap();
    let status = Command::new(env::var("CARGO").unwrap_or_else(|_| "cargo".into()))
        .args([
            "build",
            "-p",
            "arb-replay",
            "--release",
            "--target",
            "wasm32-wasip1",
        ])
        .current_dir(workspace_root)
        .status()
        .expect("failed to spawn cargo");
    assert!(status.success(), "wasm build failed");

    let target_dir = env::var_os("CARGO_TARGET_DIR")
        .map(PathBuf::from)
        .unwrap_or_else(|| workspace_root.join("target"));
    let built = target_dir.join("wasm32-wasip1/release/arb-replay.wasm");

    // Apply the machine host ABI (vm_hooks rename + import-table validation) —
    // the same transform the machine build pipeline runs on this artifact.
    let wasm = std::fs::read(&built).expect("read arb-replay.wasm");
    let rewritten = arb_replay_abi::apply_host_abi(&wasm).expect("apply host ABI");
    let out = built.with_extension("machine.wasm");
    std::fs::write(&out, rewritten).expect("write machine wasm");
    out
}

/// Binds everything the module imports: the mocked `arbcompress` pair plus
/// the stubbed WASI namespace with a runner-specific `proc_exit`.
fn build_imports(store: &mut Store, func_env: &FunctionEnv<RunnerEnv>) -> Imports {
    macro_rules! func {
        ($func:expr) => {
            Function::new_typed_with_env(store, func_env, $func)
        };
    }
    let mut imports = imports! {
        "arbcompress" => {
            "brotli_compress" => func!(mock_compress),
            "brotli_decompress" => func!(mock_decompress),
        },
        "arbcrypto" => {
            "keccak256" => func!(mock_keccak256),
            "ecrecovery" => func!(mock_ecrecovery),
        },
        "programs" => {
            "activate_v2" => func!(mock_activate_v2),
        },
    };
    let mut wasi_ns = wasi::exports(store, func_env);
    wasi_ns.insert(
        "proc_exit",
        func!(|_: FunctionEnvMut<RunnerEnv>, code: u32| {
            Err::<(), _>(RuntimeError::new(format!("proc_exit({code})")))
        }),
    );
    imports.register_namespace("wasi_snapshot_preview1", wasi_ns);
    imports
}

/// Compiles the module, resolves its imports, and wires the exported memory
/// back into the runner env so host functions can reach guest memory.
fn instantiate_guest(
    store: &mut Store,
    wasm: &[u8],
    func_env: &FunctionEnv<RunnerEnv>,
) -> Instance {
    let module = Module::new(store, wasm).expect("compile module");
    let imports = build_imports(store, func_env);
    let instance = Instance::new(store, &module, &imports).expect("instantiate");

    let memory = instance
        .exports
        .get_memory("memory")
        .expect("exported memory")
        .clone();
    func_env.as_mut(store).memory = Some(memory);
    instance
}

/// Runs the guest's entrypoint to completion.
fn run_guest(store: &mut Store, instance: &Instance) -> Result<(), RuntimeError> {
    let start = instance
        .exports
        .get_typed_function::<(), ()>(store, "_start")
        .expect("_start export");
    start.call(store)
}

/// Returns everything the guest printed.
fn guest_stdout(store: &Store, func_env: &FunctionEnv<RunnerEnv>) -> String {
    String::from_utf8(func_env.as_ref(store).stdout.clone()).expect("utf8 stdout")
}

#[test]
#[ignore = "needs the wasm32-wasip1 target; run by the wasm-replay CI job"]
fn replay_wasm_routes_brotli_through_the_runner_imports() {
    let wasm = std::fs::read(build_wasm()).expect("read arb-replay.wasm");
    let mut store = Store::default();
    let func_env = FunctionEnv::new(&mut store, RunnerEnv::default());

    let instance = instantiate_guest(&mut store, &wasm, &func_env);
    run_guest(&mut store, &instance).expect("wasm execution");

    let stdout = guest_stdout(&store, &func_env);
    let env = func_env.as_ref(&store);

    // The guest prints "(<in> -> <out> bytes)". The mock's framing makes
    // out == in + marker exactly — a size real brotli cannot hit on the guest's
    // repetitive payload, so this proves whose output the guest saw.
    let (in_len, out_len) = parse_sizes(&stdout);
    assert!(
        stdout.contains("arb-replay brotli round-trip: ok"),
        "unexpected wasm output: {stdout:?}"
    );
    assert_eq!(
        out_len,
        in_len + MOCK_MARKER.len(),
        "guest did not see the mock's output: {stdout:?}"
    );
    assert_eq!(
        env.compress_params,
        Some((11, DEFAULT_WINDOW_SIZE, Dictionary::Empty)),
        "guest passed unexpected compress arguments"
    );
    assert_eq!(env.decompress_dictionary, Some(Dictionary::Empty));

    // The activation section pins the `programs.activate_v2` ABI: the recorded
    // arguments prove the ordering the guest marshaled, and the echoed line
    // proves each out-pointer landed in the right field.
    assert_eq!(
        env.activation,
        Some(ActivationCall {
            wasm: wat::parse_str(arb_replay::ACTIVATE_FIXTURE_WAT).expect("compile fixture wat"),
            codehash: arb_replay::ACTIVATION_PARAMS.codehash,
            stylus_version: u32::from(arb_replay::ACTIVATION_PARAMS.stylus_version),
            arbos_version: arb_replay::ACTIVATION_PARAMS.arbos_version,
            debug: u32::from(arb_replay::ACTIVATION_PARAMS.debug),
            page_limit: arb_replay::ACTIVATION_PARAMS.page_limit,
            gas: arb_replay::ACTIVATION_PARAMS.gas,
            err_buf_len: 1024,
        }),
        "guest passed unexpected activation arguments"
    );
    let expected = format!(
        "arb-replay stylus activation: ok (module 0x{}, footprint {MOCK_FOOTPRINT}, init {MOCK_INIT_GAS}, cached {MOCK_CACHED_INIT_GAS}, asm {MOCK_ASM_ESTIMATE}, gas left {})",
        "42".repeat(32),
        arb_replay::ACTIVATION_PARAMS.gas - MOCK_ACTIVATION_GAS_COST,
    );
    assert!(
        stdout.contains(&expected),
        "activation echo mismatch: {stdout:?}"
    );

    // Keccak: the printed digest must equal the mock's marked answer (proving
    // the guest surfaced the host's result, not an in-wasm hash), and the
    // recorded preimage pins the argument bytes.
    let expected_digest = marked_keccak(arb_replay::KECCAK_PAYLOAD);
    assert!(
        stdout.contains(&format!(
            "arb-replay keccak256: ok (digest {expected_digest})"
        )),
        "keccak digest is not the mock's marked answer: {stdout:?}"
    );
    assert!(
        env.keccak_preimages
            .contains(&arb_replay::KECCAK_PAYLOAD.to_vec()),
        "keccak payload preimage not recorded: {:?}",
        env.keccak_preimages
    );

    // Ecrecovery: the recorded call pins the r ‖ s ‖ parity signature layout,
    // and the printed signer must be the canned pubkey's address — derived
    // through the same marked keccak, which also proves the provider's address
    // derivation used the host.
    let f = &arb_replay::ECRECOVER_FIXTURE;
    let mut expected_sig = [0u8; 65];
    expected_sig[..32].copy_from_slice(f.r.as_slice());
    expected_sig[32..64].copy_from_slice(f.s.as_slice());
    expected_sig[64] = f.odd_y_parity as u8;
    assert_eq!(
        env.ecrecover_calls,
        vec![(f.hash.0, expected_sig)],
        "guest passed unexpected ecrecovery arguments"
    );
    assert!(
        env.keccak_preimages.contains(&mock_pubkey()[1..].to_vec()),
        "address derivation did not hash the host's pubkey: {:?}",
        env.keccak_preimages
    );
    let expected_signer = Address::from_slice(&marked_keccak(&mock_pubkey()[1..])[12..]);
    assert!(
        stdout.contains(&format!(
            "arb-replay ecrecovery: ok (signer {expected_signer})"
        )),
        "ecrecovery signer mismatch: {stdout:?}"
    );
}

#[test]
#[ignore = "needs the wasm32-wasip1 target; run by the wasm-replay CI job"]
fn replay_wasm_surfaces_activation_errors() {
    let wasm = std::fs::read(build_wasm()).expect("read arb-replay.wasm");
    let mut store = Store::default();
    let func_env = FunctionEnv::new(
        &mut store,
        RunnerEnv {
            fail_activation: true,
            ..RunnerEnv::default()
        },
    );

    let instance = instantiate_guest(&mut store, &wasm, &func_env);
    let trap = run_guest(&mut store, &instance)
        .expect_err("guest must not report success when activation fails");

    let stdout = guest_stdout(&store, &func_env);
    assert!(
        stdout.contains("arb-replay brotli round-trip: ok"),
        "unexpected wasm output: {stdout:?}"
    );
    assert!(
        !stdout.contains("stylus activation: ok"),
        "guest reported success despite the host failing activation: {stdout:?}"
    );
    assert!(
        stdout.contains(r#"Activation("mock activation rejection")"#),
        "host-written error missing from guest output: {stdout:?} (trap: {trap})"
    );
    assert!(
        func_env.as_ref(&store).activation.is_some(),
        "activation arguments were not recorded"
    );
}

#[test]
#[ignore = "needs the wasm32-wasip1 target; run by the wasm-replay CI job"]
fn replay_wasm_surfaces_ecrecovery_errors() {
    let wasm = std::fs::read(build_wasm()).expect("read arb-replay.wasm");
    let mut store = Store::default();
    let func_env = FunctionEnv::new(
        &mut store,
        RunnerEnv {
            fail_ecrecovery: true,
            ..RunnerEnv::default()
        },
    );

    let instance = instantiate_guest(&mut store, &wasm, &func_env);
    let trap = run_guest(&mut store, &instance)
        .expect_err("guest must not report success when ecrecovery fails");

    let stdout = guest_stdout(&store, &func_env);
    assert!(
        !stdout.contains("ecrecovery: ok"),
        "guest reported success despite the host failing recovery: {stdout:?}"
    );
    assert!(
        stdout.contains("ecrecovery failed"),
        "host-driven failure missing from guest output: {stdout:?} (trap: {trap})"
    );
    assert!(
        !func_env.as_ref(&store).ecrecover_calls.is_empty(),
        "ecrecovery arguments were not recorded"
    );
}
