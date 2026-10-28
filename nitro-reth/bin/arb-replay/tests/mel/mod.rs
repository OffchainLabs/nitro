// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
//! TEMPORARY (NIT-5968): delete this file once the real MEL driver lands.
//!
//! The MEL stand-in's runner tests, a module of `tests/wasm_runner.rs` rather
//! than a test binary of its own. It shares that harness but nothing else: a different guest build
//! (`--features mel`), a different oracle, and a contract of its own — jump to the recorded end
//! state without executing anything.

use arb_replay::{
    assertion_end::GENESIS_TARGET_PARENT_CHAIN_BLOCK_HASH,
    exit_early::{END_GLOBAL_STATE_LEN, EndGlobalState, STANDIN_PAYLOAD_LEN, StandinPayload},
};
use arb_wavmio::HaltStatus;
use mel_chain_storage::test_utils::record_batch_count;

use super::*;

/// What the Go recorder (`validator/melstandin`) serves as the target block
/// hash, the two preimages under it, and the MEL config address word.
struct Served {
    standin_payload_hash: B256,
    end_global_state_hash: B256,
    preimages: HashMap<B256, Vec<u8>>,
    mel_config_word: B256,
    start_batch: u64,
    start_batch_pos: u64,
}

/// Distinctive, so a word served to the wrong input shows up in the echo.
const MEL_CONFIG: Address = mel_chain_storage::test_utils::MEL_CONFIG;

const BATCH_COUNT: u64 = 3;

fn serve(target_parent_chain_block_hash: B256, end: &EndGlobalState) -> Served {
    let end_global_state = end.to_bytes().to_vec();
    let end_global_state_hash = keccak256(&end_global_state);
    let payload = StandinPayload {
        target_parent_chain_block_hash,
        end_global_state_hash,
    }
    .to_bytes()
    .to_vec();
    let standin_payload_hash = keccak256(&payload);
    Served {
        standin_payload_hash,
        end_global_state_hash,
        preimages: HashMap::from([
            (standin_payload_hash, payload),
            (end_global_state_hash, end_global_state),
        ]),
        mel_config_word: B256::left_padding_from(MEL_CONFIG.as_slice()),
        start_batch: 0,
        start_batch_pos: 0,
    }
}

fn serve_counted(end: &EndGlobalState) -> (B256, Served) {
    let (preimages, target_block_hash) = record_batch_count(BATCH_COUNT);
    let mut served = serve(target_block_hash, end);
    served.preimages.extend(preimages.into_values().flatten());
    (target_block_hash, served)
}

/// The real target block hash and end global state the MEL stand-in tests
/// serve, with distinctive fills so a misrouted register shows up.
fn mel_fixture() -> (B256, EndGlobalState) {
    (B256::repeat_byte(0x70), end_at(0x7373, 0x74))
}

fn end_at(batch: u64, pos_in_batch: u64) -> EndGlobalState {
    EndGlobalState {
        block_hash: B256::repeat_byte(0x71),
        send_root: B256::repeat_byte(0x72),
        batch,
        pos_in_batch,
    }
}

/// A runner serving exactly `served`.
fn mel_env(served: &Served) -> RunnerEnv {
    RunnerEnv {
        oracle: Box::new(MelOracle {
            target_parent_chain_block_hash: served.standin_payload_hash,
            preimages: served.preimages.clone(),
            batch: served.start_batch,
            batch_pos: served.start_batch_pos,
        }),
        mel_config_word: served.mel_config_word,
        ..RunnerEnv::default()
    }
}

/// The preimages the MEL stand-in resolves, behind the same trait the
/// classic chain is served through.
///
/// Everything else is `unimplemented!`: the stand-in links only the imports it
/// needs, so a guest reaching further is a bug worth hearing about.
struct MelOracle {
    target_parent_chain_block_hash: B256,
    preimages: HashMap<B256, Vec<u8>>,
    batch: u64,
    batch_pos: u64,
}

impl WavmioOracle for MelOracle {
    fn target_parent_chain_block_hash(&self) -> B256 {
        self.target_parent_chain_block_hash
    }

    fn resolve_typed_preimage(&self, _ty: PreimageType, hash: B256) -> Vec<u8> {
        self.preimages
            .get(&hash)
            .unwrap_or_else(|| panic!("the stand-in serves no preimage under {hash}"))
            .clone()
    }

    fn last_block_hash(&self) -> B256 {
        unimplemented!("the MEL stand-in reads no last block hash")
    }

    fn set_last_block_hash(&mut self, _hash: B256) {}

    fn set_send_root(&mut self, _root: B256) {}

    fn mel_config_address(&self) -> Address {
        unreachable!("the runner serves the raw word from `RunnerEnv::mel_config_word`")
    }

    fn inbox_position(&self) -> u64 {
        self.batch
    }

    fn set_inbox_position(&mut self, pos: u64) {
        self.batch = pos;
    }

    fn position_within_message(&self) -> u64 {
        self.batch_pos
    }

    fn set_position_within_message(&mut self, pos: u64) {
        self.batch_pos = pos;
    }

    fn read_inbox_message(&self, _msg_num: u64) -> Vec<u8> {
        unimplemented!("the stand-in reads no inbox")
    }

    fn read_delayed_inbox_message(&self, _seq_num: u64) -> Vec<u8> {
        unimplemented!("the stand-in reads no inbox")
    }

    fn validate_certificate(&self, _ty: PreimageType, _hash: B256) -> bool {
        unimplemented!("the stand-in validates no certificates")
    }
}

/// Runs the stand-in against `served` and asserts the guest trapped with
/// `reason` before writing any register.
fn assert_mel_traps(served: &Served, reason: &str) {
    let wasm = build_wasm(&["mel"]);
    let mut store = Store::default();
    let func_env = FunctionEnv::new(&mut store, mel_env(served));

    let instance = instantiate_guest(&mut store, &wasm, &func_env);
    let trap = run_guest(&mut store, &instance).expect_err("guest must not report success");

    let stdout = guest_stdout(&store, &func_env);
    let w = &func_env.as_ref(&store).wavmio;
    assert!(
        stdout.contains(reason),
        "trap reason missing from guest output: {stdout:?} (trap: {trap})"
    );
    assert!(
        w.bytes32_writes.is_empty() && w.u64_writes.is_empty(),
        "a rejected preimage must leave the global state untouched"
    );
    assert!(w.halts.is_empty(), "a trap must not halt with a status");
}

struct MelRun {
    result: Result<(), RuntimeError>,
    stdout: String,
    wavmio: WavmioState,
    // Set if the guest reached the classic path's Stylus activation, i.e. ran past its MEL halt.
    activated: bool,
}

fn run_mel(served: &Served) -> MelRun {
    let wasm = build_wasm(&["mel"]);
    let mut store = Store::default();
    let func_env = FunctionEnv::new(&mut store, mel_env(served));

    let instance = instantiate_guest(&mut store, &wasm, &func_env);
    let result = run_guest(&mut store, &instance);
    let stdout = guest_stdout(&store, &func_env);
    let env = func_env.as_mut(&mut store);
    MelRun {
        result,
        stdout,
        wavmio: std::mem::take(&mut env.wavmio),
        activated: env.activation.is_some(),
    }
}

impl MelRun {
    fn assert_halted(&self, status: HaltStatus) {
        let err = self
            .result
            .as_ref()
            .expect_err("a MEL run must halt, not return");
        assert!(
            err.to_string().contains("halted with status"),
            "{err}: {:?}",
            self.stdout
        );
        assert_eq!(self.wavmio.halts, vec![status], "exactly one halt");
    }

    fn assert_finished(&self) {
        self.assert_halted(HaltStatus::Finished);
    }

    fn assert_yielded(&self) {
        self.assert_halted(HaltStatus::Yielded);
    }

    fn assert_wrote(&self, end: &EndGlobalState) {
        let w = &self.wavmio;
        assert_eq!(
            w.bytes32_writes,
            vec![(0, end.block_hash.0), (1, end.send_root.0)],
            "unexpected bytes32 register writes"
        );
        assert_eq!(
            w.u64_writes,
            vec![(0, end.batch), (1, end.pos_in_batch)],
            "unexpected u64 register writes"
        );
    }

    fn assert_wrote_nothing(&self) {
        let w = &self.wavmio;
        assert!(
            w.bytes32_writes.is_empty() && w.u64_writes.is_empty(),
            "the run must leave the global state untouched: {:?} {:?}",
            w.bytes32_writes,
            w.u64_writes
        );
    }
}

#[test]
#[ignore = "needs the wasm32-wasip1 target; run by the wasm-replay CI job"]
fn replay_wasm_mel_yields_after_jumping_short_of_the_batch_count() {
    let end = end_at(BATCH_COUNT - 1, 0x74);
    let (target_parent_chain_block_hash, served) = serve_counted(&end);
    let run = run_mel(&served);
    run.assert_yielded();

    let (stdout, w) = (&run.stdout, &run.wavmio);
    // The inputs and the stand-in are the driver's only I/O: the checkpoint fires
    // once, before the first parent-chain read, and nothing runs after the stand-in.
    // Any other wavmio call would have failed at instantiation (see `WavmioState`).
    assert_eq!(w.hook_fires, 1, "beforeFirstIO must fire exactly once");
    assert!(
        w.hook_fired_first,
        "beforeFirstIO must precede the parent-chain reads"
    );
    assert!(
        !run.activated,
        "guest ran past the exit-early point: {stdout:?}"
    );
    assert_eq!(
        w.parent_chain_reads, 2,
        "one read per parent-chain input; the stand-in reuses the target word"
    );
    let inputs = format!(
        "arb-replay mel inputs: ok (target parent-chain block hash {}, mel config {MEL_CONFIG})",
        served.standin_payload_hash
    );
    assert!(
        stdout.contains(&inputs),
        "mel inputs echo mismatch: {stdout:?}"
    );

    // Both hops resolve as Keccak256 under the 32-byte chunk protocol: the
    // 64-byte stand-in payload ends on an empty chunk, the 80-byte end global
    // state on a short one.
    let standin_payload_hash = served.standin_payload_hash.0;
    let end_global_state_hash = served.end_global_state_hash.0;
    assert_eq!(
        w.preimage_reads[..6],
        [
            (0, standin_payload_hash, 0),
            (0, standin_payload_hash, 32),
            (0, standin_payload_hash, 64),
            (0, end_global_state_hash, 0),
            (0, end_global_state_hash, 32),
            (0, end_global_state_hash, 64),
        ],
        "unexpected preimage resolution calls"
    );
    assert!(
        w.preimage_reads[6..]
            .iter()
            .any(|(_, hash, _)| *hash == target_parent_chain_block_hash.0),
        "the target block's header must be read"
    );

    // The four registers receive exactly the committed end state.
    run.assert_wrote(&end);
    let expected = format!(
        "arb-replay mel exit-early: ok (target block {target_parent_chain_block_hash}, {end})"
    );
    assert!(stdout.contains(&expected), "mel echo mismatch: {stdout:?}");
}

#[test]
#[ignore = "needs the wasm32-wasip1 target; run by the wasm-replay CI job"]
fn replay_wasm_mel_finishes_after_jumping_to_the_batch_count() {
    let end = end_at(BATCH_COUNT, 0);
    let (_, served) = serve_counted(&end);
    let run = run_mel(&served);
    run.assert_finished();
    run.assert_wrote(&end);
}

#[test]
#[ignore = "needs the wasm32-wasip1 target; run by the wasm-replay CI job"]
fn replay_wasm_mel_finishes_without_jumping_when_started_at_the_batch_count() {
    let (_, mut served) = serve_counted(&end_at(BATCH_COUNT + 1, 0));
    served.start_batch = BATCH_COUNT;
    let run = run_mel(&served);
    run.assert_finished();
    run.assert_wrote_nothing();
}

#[test]
#[ignore = "needs the wasm32-wasip1 target; run by the wasm-replay CI job"]
fn replay_wasm_mel_finishes_at_genesis_without_reading_a_header() {
    let served = serve(GENESIS_TARGET_PARENT_CHAIN_BLOCK_HASH, &end_at(1, 0));
    let run = run_mel(&served);
    run.assert_finished();
    run.assert_wrote_nothing();
    assert_eq!(
        run.wavmio.preimage_reads.len(),
        6,
        "only the two stand-in hops: genesis names no block"
    );
}

#[test]
#[ignore = "needs the wasm32-wasip1 target; run by the wasm-replay CI job"]
fn replay_wasm_mel_traps_at_genesis_past_the_start() {
    let mut served = serve(GENESIS_TARGET_PARENT_CHAIN_BLOCK_HASH, &end_at(1, 0));
    served.start_batch = 1;
    assert_mel_traps(&served, "position (1, 0) is past the target batch count 0");
}

#[test]
#[ignore = "needs the wasm32-wasip1 target; run by the wasm-replay CI job"]
fn replay_wasm_mel_traps_on_a_payload_of_the_wrong_length() {
    let (target_parent_chain_block_hash, end) = mel_fixture();
    let mut served = serve(target_parent_chain_block_hash, &end);
    served
        .preimages
        .get_mut(&served.standin_payload_hash)
        .unwrap()
        .truncate(STANDIN_PAYLOAD_LEN - 1);
    assert_mel_traps(&served, "stand-in payload preimage has the wrong length");
}

#[test]
#[ignore = "needs the wasm32-wasip1 target; run by the wasm-replay CI job"]
fn replay_wasm_mel_traps_on_an_end_global_state_of_the_wrong_length() {
    let (target_parent_chain_block_hash, end) = mel_fixture();
    let mut served = serve(target_parent_chain_block_hash, &end);
    served
        .preimages
        .get_mut(&served.end_global_state_hash)
        .unwrap()
        .truncate(END_GLOBAL_STATE_LEN - 1);
    assert_mel_traps(&served, "end global state preimage has the wrong length");
}

#[test]
#[ignore = "needs the wasm32-wasip1 target; run by the wasm-replay CI job"]
fn replay_wasm_mel_traps_on_an_absent_target_parent_chain_block_hash() {
    let (target_parent_chain_block_hash, end) = mel_fixture();
    let mut served = serve(target_parent_chain_block_hash, &end);
    served.standin_payload_hash = arb_wavmio::ABSENT_INPUT;
    assert_mel_traps(&served, "the target parent-chain block hash was not set");
}

#[test]
#[ignore = "needs the wasm32-wasip1 target; run by the wasm-replay CI job"]
fn replay_wasm_mel_traps_on_an_absent_mel_config_address() {
    let (target_parent_chain_block_hash, end) = mel_fixture();
    let mut served = serve(target_parent_chain_block_hash, &end);
    served.mel_config_word = arb_wavmio::ABSENT_INPUT;
    assert_mel_traps(&served, "the MEL config address was not set");
}

#[test]
#[ignore = "needs the wasm32-wasip1 target; run by the wasm-replay CI job"]
fn replay_wasm_mel_traps_on_a_mel_config_word_with_high_bytes_set() {
    let (target_parent_chain_block_hash, end) = mel_fixture();
    let mut served = serve(target_parent_chain_block_hash, &end);
    served.mel_config_word[0] = 1;
    assert_mel_traps(&served, "is not a left-padded address");
}
