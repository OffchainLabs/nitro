# Full programs support: wasm-side Stylus execution via the request loop

Follows activation (NIT-5599). arb-replay.wasm sits in Go's seat: declare the remaining
`programs` imports in `nitro-reth/crates/arb-stylus/src/programs.rs` next to `activate_v2` and
port `CallProgramLoop` (`arbos/programs/wasm.go:212`) generic over Go's `RequestHandler` shape.
Proof rides the arb-replay harness (`nitro-reth/bin/arb-replay/tests/wasm_runner.rs`) with a
mocked `programs` session. No real runner exists yet.

Ticket: NIT-5603, closed by PRs 1 to 5 plus this design record (scope decision Sept 29 2026: the
ticket text names the imports, the loop, the session bookkeeping, a design pass and mocked
harness proof; arb-evm is not named). The request handler (Go `newApiClosures`) and wiring
arb-evm's wasm arm (`nitro-reth/crates/arb-evm/src/evm.rs:1530`) off `StylusRunAbort::Fatal`
moved to NIT-5924 (https://linear.app/offchain-labs/issue/NIT-5924). The wire format table and
findings 2, 3 below are NIT-5924's design record.

File history: this file was truncated by a bad write on Sept 30 2026 and rebuilt from the
conversation record the same day; the Linear copy (`programs_request_loop_linear.md`) was
removed by the user after posting.

## Where things live

- Go reference: `arbos/programs/wasm.go` (imports `:111-154`, loop `:212-261`, prepare `:156-186`),
  `wasm_api.go` (handles), `api.go:63-548` `newApiClosures` (request decoder),
  `programs.go:791-831` `userStatus.toResult`. Call chain: `programs.go:196` `CallProgram`
  -> `:267` `handleProgramPrepare` -> `:269` `EvmData` -> `:291` `callProgram` (`wasm.go:188`).
- Runner side of the same imports. wavm: `crates/wasm-libraries/user-host/src/link.rs`
  (`programs__*`), `program.rs` (`UserHostRequester`, `RequesterProxy`, `send_request`),
  `crates/wasm-libraries/program-exec/lib.rs` (`start_program`, `send_response`,
  `check_program_done`). JIT: `crates/jit/src/programs.rs` (namespace generated from replay.wasm's
  import list), `stylus_host.rs` (park/dispatch), `bridge.rs` (cothread).
  wavm: `programs.*` resolve to the `programs__*` exports of user-host/program-exec; the
  `hostio` ABI they sit on (`program_call_main`, `program_request`, `program_continue`) is pinned
  at `crates/prover/src/host.rs:155-165`.
- Program-side protocol encoder: `crates/arbutil/src/evm/req.rs` `EvmApiRequestor`,
  method ids `evm/api.rs:34-50`, offset `0x10000000` `api.rs:55`.
- arb-stylus wasm build today: `programs.rs` (`activate_v2` and the imports below), everything
  execution-related is `cfg(not(wasm))` (`lib.rs:24-41`); `evm_api_impl.rs` is unconditional.
- CI: `cargo wasm-check` (`nitro-reth/.cargo/config.toml:26`),
  `cargo test -p arb-replay --release --test wasm_runner -- --ignored` (`_nitro-reth-test.yml:49`).

## Import surface (11), Go trace per method

### Program lifecycle

- `new_program(hash_ptr, calldata_ptr, calldata_len u32, config u64, evm_data u64, gas u64) -> module u32`
  `wasm.go:111`, called `:223` with `gas = scope.Contract.Gas.RegularGas`. Runner `link.rs:117`:
  unboxes both handles (consumed, use once), `gas_to_ink`, `wavm_link_module(hash)` (asm for hash
  must already be in runner), `program_set_ink`, `program_set_stack`, `Program::push_new`.
- `start_program(module u32) -> req_id u32` `wasm.go:150`, called once `:231`. Runner
  `program-exec/lib.rs:47`: `args_len` then `program_call_main`; return `< 0x100` is a terminal
  status -> `set_done(status)` (`link.rs:244`) synthesizes a request with `req_type = status`,
  data `gas_left u64 BE ++ outs`, after `early_exit`, `ink_status != 0 -> OutOfInk`,
  `stack_left == 0 -> OutOfStack`.
- `pop()` `wasm.go:138`, called `:238` only on the terminal request, before decoding status.
  Runner `link.rs:222`: `Program::pop` + `wavm_unlink_module`. Pairs 1:1 with `new_program`.

### EvmApi request loop

Loop `wasm.go:232-260`. Terminal test `req_type < 0x10000000` (`api.go:61`), otherwise
`RequestType = req_type - offset` (`api.go:30-46`, 15 methods, same order as `EvmApiMethod`).

- `get_request(id u32, len_out_ptr) -> req_type u32` `wasm.go:144`. Runner `link.rs:174`: panics
  unless `id` is last issued; writes len if ptr nonzero.
- `get_request_data(id u32, buf_ptr)` `wasm.go:147`; Go allocates `reqLen` first. Runner
  `link.rs:191`: `take_request`, one-shot.
- `set_response(id u32, gas u64, result_ptr, result_len u32, raw_ptr, raw_len u32)` `wasm.go:141`,
  passes `(result, rawData, cost)` from `reqHandler`. Runner `link.rs:202`: stores
  `(result, VecReader(raw), Gas)`, panics on id mismatch. Must precede `send_response`.
- `send_response(id u32) -> next_req_id u32` `wasm.go:153`. Runner `program-exec/lib.rs:59`:
  `program_continue(id)` -> `check_program_done`. Program side `program.rs:154` verifies id, takes answer.

Terminal handling `wasm.go:239-248`: `gasLeft = data[:8]`, `status.toResult(data[8:])`,
`userSystemError` -> panic, `userFailure && debug` -> `log.Warn`. Ids start at `0x10001`, always
"last issued".

Wire format (decoder `api.go:339-540`, encoder `req.rs`). Response = `(result, raw_data, cost)`.

| Method | Request | Result | Raw | Cost |
|---|---|---|---|---|
| GetBytes32 | key32 | value32 | none | sload cost |
| SetTrieSlots | gas_left u64 ++ (key32 value32)* | `apiStatus` u8 | none | gas used |
| GetTransientBytes32 | key32 | value32 | none | 0 |
| SetTransientBytes32 | key32 value32 | `apiStatus` u8 | none | 0 |
| Contract/Delegate/StaticCall | addr20 value32 gas_left u64 gas_req u64 ++ input | `UserOutcomeKind` u8 (Go emits 0 or 2) | return data | base + used |
| Create1/2 | gas u64 endowment32 [salt32] ++ code | `1 ++ addr20` or `0 ++ err` | revert data | cost, or `gas` on error |
| EmitLog | topics u32 ++ topic32* ++ data | empty or err string | none | 0 |
| AccountBalance | addr20 | balance32 | none | touch cost |
| AccountCode | addr20 gas_left u64 | empty | code | touch cost |
| AccountCodeHash | addr20 | hash32 | none | touch cost |
| AddPages | pages u16 | empty | none | memory model gas or MaxUint64 penalty |
| CaptureHostIO | start_ink u64 end_ink u64 name_len u32 args_len u32 outs_len u32 ++ name args outs | empty | none | 0 |

`apiStatus` (`api.go:50-55`, Rust `EvmApiStatus` `api.rs:13`): Success 0, Failure 1, OutOfGas 2,
WriteProtection 3. Read-only -> 3; OOG on SetTrieSlots -> 1 below ArbOS 50, else 2 (`api.go:109-114`).
Program side maps 3 -> Revert, 2 -> OutOfInk, 1 -> `bail!` (`req.rs:145-149`). Never emit
`UserOutcomeKind` here: `StylusEvmApi` returns `UserOutcomeKind::Failure` (=2) on read-only
(`evm_api_impl.rs:520, 579`), which the program would read as OutOfGas.

Storage cache and `last_code` cache live on the program side (`EvmApiRequestor` inside
user-host.wasm). Go responder is dumb: raw journal ops plus gas costing.

CaptureHostIO is unreachable here: `create_evm_data_v3` builds `EvmData` with `tracing: false`
(`link.rs:371`), so user-host never emits it. Responder drains the bytes and returns empty; do not
port `captureHostio`.

### Target preparation

- `program_requires_prepare(module_hash_ptr) -> u32` `wasm.go:121`, called `:157`.
  Runner `link.rs:149` returns 0 always.
- `program_prepare(wasm_ptr, wasm_len u64, module_hash_ptr, codehash_ptr, max_wasm_size u32, page_limit u32, debug u32, stylus_version u32)`
  `wasm.go:126`, called `:173` only if previous nonzero. Runner `link.rs:156` no-op.
  Go passes `&wasm` (slice header), harmless because dead; the Rust port passes the data pointer.

### Config and EvmData handles

- `create_stylus_config(version u32, max_depth u32, ink_price u32, debug u32) -> u64`
  `wasm_api.go:17`, via `ProgParams.createHandler` `:42` (`InkPrice` is `uint24`).
  Runner `link.rs:281`: `StylusConfig::new(version as u16, max_depth, ink_price)`, `debug` dropped, `heapify`.
- `create_evm_data_v3(arbos_version u64, basefee ptr32, chainid u64, coinbase ptr20, gas_limit u64, block_number u64, timestamp u64, contract ptr20, module_hash ptr32, sender ptr20, value ptr32, gas_price ptr32, origin ptr20, cached u32, reentrant u32, storage_cache_limit u32) -> u64`
  `wasm_api.go:22`, via `EvmData.createHandler` `:47`. Runner `link.rs:334`: builds `EvmData`
  with `return_data_len 0`, `tracing false`, `heapify`.

Both handles are runner heap pointers freed by `new_program`. Never reuse, never drop without it.
Handle type: plain `u64`. Go's `stylusConfigHandler`/`evmDataHandler` are bare `uint64` aliases;
no newtypes.

## Design findings

1. Ticket wording "wasm side reduces to a `RequestHandler` impl" is right only in Go vocabulary:
   Go's `RequestHandler` (`api.go:25`) is the responder closure `newApiClosures` returns. Rust's
   `req::RequestHandler` is the sender; `EvmApiRequestor` is the program-side encoder, already
   running inside user-host.wasm. arb-replay.wasm is the responder: decode bytes -> journal op ->
   encode reply. No such decoder exists in Rust (native Rust hands bytes to Go via
   `NativeRequestHandler`, `native_api.go:60`). Wasm side is a port of `newApiClosures`' switch.
2. `StylusEvmApi` (`arb-stylus/src/evm_api_impl.rs:280`) is the responder minus three methods.
   Only `get_bytes32` (`:442`), `flush_storage_cache` (`:492`), `account_code` (`:935`) carry
   program-side caching (`StorageCache`, `last_code`, `read_gas` surcharges `:250-266`); calling
   them would double-cache and double-charge. Calls, creates, `emit_log`, balance, codehash,
   `add_pages`, transient are already raw. The struct already holds `multi_gas`, `sub_call_gas`,
   `sstore_refund`, `pages`, `do_call`, `do_create`, `read_only`. Decoder = `StylusEvmApi` plus
   three raw ops in the same file: `sload_raw`, `sstore_raw(entries, gas_left)`,
   `account_code_raw`, reusing `sstore_gas_cost`/`sstore_refund` (`:1028-1084`). The wasm arm
   already constructs it with trampolines (`evm.rs:1467-1479`) and discards it (`:1533`); the
   decoder consumes it. `evm_api_impl.rs` is unconditional in `lib.rs:10`, compiles on wasm.
3. Outcome mapping. Terminal status is `UserOutcomeKind` (8 variants). nitro-reth `UserOutcome`
   (`nitro-reth/crates/arbos/src/programs/types.rs:8`) has 5. Go wasm path: `SystemError` ->
   panic (`wasm.go:243`); `NativeStackOverflow`, `StorageCacheLimitExceeded` -> `toResult`
   (`programs.go:816-826`) non-revert errors, EVM zeroes gas. FilterTx is `native.go` only.
   Neither can occur here: no native stack in wavm/JIT, storage cache limit is 0 (finding 4).
   Keep arbos `UserOutcome` at 5 variants; the loop returns arbutil's 8-variant `UserOutcome`
   (port of `toResult`, review Sept 29), panics on `SystemError` like `wasm.go:243`, warns on
   `Failure` in debug like `:246`; the arb-evm caller maps 5, 6 onto `StylusRunAbort::Fatal`.
   Output shape for wasm arm is `StylusRunOutput` (`evm.rs:1314`); `gas_left` comes from the
   terminal frame's first 8 bytes; `sstore_refund`, `multi_gas`, `sub_call_gas`
   (`evm.rs:1319-1321`, consumed by `attribute_wasm_computation` `:1586`) come from the
   `StylusEvmApi` accessors, same as the native arm. `AddPages` mutates its tracker
   (`pages.rs:29`); after the loop the wasm arm calls `write_pages(parent_open, pages_ever())`
   like the native arm (`evm.rs:1524`).
4. nitro-reth `EvmData` gained `storage_cache_limit` on master (#755, Sept 24); arb-evm forwards
   it and `build_evm_data` sets 0 (`evm.rs:1476`, `:1796`). The loop forwards
   `evm_data.storage_cache_limit` like Go's `data.storageCacheLimit`; the guest fixture sets 0.
   Go's `stylusStorageCacheLimit` (`node_config.go:143`) returns 0 for on-chain non-sequencing
   runCtx, and `StorageCache::new(0)` disables the cap (`arbutil/src/evm/storage.rs:42`).
5. Nesting. Stylus -> Stylus call: responder's `ContractCall` runs the revm trampoline -> new
   Stylus frame -> nested `new_program`/`start_program` while outer parked. Go does this by
   recursion inside `reqHandler`. user-host `PROGRAMS`/`REQUESTERS` stacks and JIT nested dispatch
   (`stylus_host.rs:275-292`) support it. `current_requester()` is the last pushed; nested `pop`
   restores the outer, so the outer's `set_response(reqId)` matches again. Session bookkeeping is
   recursion depth only.
6. arb-evm wasm arm already holds `calldata, evm_api, evm_data, stylus_config, gas_for_wasm`
   (`evm.rs:1530-1544`); `module_hash` at `:1436`.
7. Harness: mock the `programs` namespace in `wasm_runner.rs` alongside `mock_activate_v2`.
   Scripted request sequence per `start_program`/`send_response`, record every argument of every
   call, assert ordering: `set_response(id)` precedes `send_response(id)`, `get_request_data` once
   per id, `pop` exactly once after the terminal frame, nothing after `pop`.
8. Import names are unchecked by this PR's CI. JIT resolves `programs__{name}` at call time
   (`jit/programs.rs` `rpc`), wavm at machine build; neither runs here. Pin: harness test reads
   arb-replay.wasm's `programs` imports and asserts equality with the literal 12-name list from
   `wasm.go`/`wasm_api.go`. Also mock `program_requires_prepare` -> 1 in one scenario so
   `program_prepare`'s ABI is exercised.
9. `EvmApiMethod` (`api.rs:33-35`) has no `TryFrom<u32>`; Go does `RequestType(id - offset)`.
   Add `TryFromPrimitive` derive in `crates/arbutil` (in-repo path dep, `nitro-reth/Cargo.toml:244`),
   same as `UserOutcomeKind` (`user.rs:24`).
10. Loop signature takes `&ProgParams` (`arbos::programs::types::ProgParams`, Go's mirror, unused
   until now) and returns/accepts `Gas` like arbutil's `RequestHandler` (review, Sept 28;
   supersedes the earlier `StylusConfig` + `debug` shape). NIT-5924's arb-evm wiring builds a
   `ProgParams` next to the arm's `stylus_config` (`evm.rs:1430`). Fixtures share one debug mode:
   `ACTIVATION_PARAMS.debug` is `true` and feeds activation, prepare and config, pinning the
   bool-to-1 conversion.

Go counterpart map (asked Sept 25): `CallProgram` (`programs.go:196`) = `execute_stylus_program`
(`evm.rs:1335`); native `callProgram` (`native.go:569`) = `load_module` + `run_program`
(`evm.rs:1615`, `:1682`); wasm `callProgram` (`wasm.go:188`) = the `cfg(wasm)` arm
(`evm.rs:1530-1544`); `CallProgramLoop` = `call_program_loop`; `newApiClosures` = NIT-5924's handler.
Prepare runs only from the wasm arm; the native arm compiles in `load_module`.

## Steps

Stacked PRs, one per import group (user decision, Sept 24 2026), one commit per import, changelog
fragment `changelog/mrogachev-nit-5603-<group>.md` under `Internal` with the last commit of each
PR. Unused `extern "C"` declarations trip `dead_code` (checked with rustc on wasm32), so every
import is declared `pub` in the existing extern block and called directly from the guest or the
loop, as Go's `CallProgramLoop` does. No wrappers, no `mod host`. Each commit: extern in
`programs.rs`, wasm-only guest fn `stylus_program_lifecycle()` in `main.rs` next to
`stylus_activation()`, fixture in `lib.rs`, recording mock + asserts in `wasm_runner.rs`.

Settled conventions: guest imports `use arb_stylus::programs;` and calls `programs::<import>`
(no itemized import list) while the imports were called directly; fixture locals named
`params`, `response`, `activation`, never `p`/`r`; fixture consts are the real types where one
exists (`EvmData`, `ProgParams`), else a `*Params` struct with a one-line `/// Fixture arguments
for `programs.<x>`.` doc and no doc on the const; call-record structs in the harness get a
one-line doc saying what they hold beyond field names (`ActivationCall`, `NewProgramCall`,
`SetResponseCall`, `StylusConfigCall`, `EvmDataCall`, `PrepareCall`); mock docs follow
`Mock `programs.<x>`: records ... and hands back ...`; extern docs one line, two max, stating
what the signature cannot; doc lines under 100 columns, format strings may exceed (file
precedent); `tracing::` macros fully qualified, target `"stylus"`, as `host.rs` and arb-evm do.
Test section comment is one line. One commit per import; the changelog rides the last commit.

Status (Sept 30 2026):

1. PR 1 #905 `wasm-side-stylus-new-program`, MERGED Sept 25. Commits `f242d199f` new_program,
   `a2a7fdacb` start_program, `a885928a7` pop + changelog
   `mrogachev-nit-5603-programs-lifecycle-imports.md`. Guest links `NEW_PROGRAM_PARAMS`, starts,
   pops; mocks record; asserts `start_program` got `MOCK_MODULE_INDEX`, `pop` once.
2. PR 2 #919 `wasm-side-stylus-request-response`, MERGED Sept 28. Commits get_request,
   get_request_data, set_response (also: `programs::` calls, `params`/`response` locals,
   call-record docs), send_response + changelog
   `mrogachev-nit-5603-programs-request-loop-imports.md`. Guest: start -> get_request ->
   get_request_data -> set_response -> send_response -> pop, Go's order; echoes type, len,
   payload hex, next id. abba pr-gate was red three times from the CI baseline skew (see CI
   findings); green after rebasing the stack onto master.
3. PR 3 #936 `wasm-side-create-stylus-config`, MERGED Sept 28. `create_stylus_config`:
   `StylusConfigParams` fixture, guest builds the handle and feeds `new_program`, `config`
   fixture constant removed, mock returns `MOCK_CONFIG_HANDLE`, test asserts the four args and
   that `new_program` got that handle. `create_evm_data_v3` (16 args, `storage_cache_limit` 0,
   mock reads the eight pointed-to values) + changelog `...-programs-handle-imports.md`. Fixtures
   later replaced by real-type consts in PR 5.
4. PR 4 #938 `wasm-side-program-prepare`, MERGED Sept 29: `program_requires_prepare`,
   `program_prepare`; `prepare_program` (port of `handleProgramPrepare`, wasm bytes via closure
   only on nonzero). Mock scenarios 0 and 1 (`replay_wasm_prepares_when_the_runner_asks`). Two
   commits + changelog + the `EVM_DATA_PARAMS` ArbOS 60 fixture tweak.
5. PR 5 #958 `wasm-side-call-program-loop`, APPROVED by KolbyML, pmikolajczyk41 pending
   re-review. Commits: `fdc502563` loop (+ `TryFromPrimitive` on `EvmApiMethod`, finding 9),
   `68961481a` real-type fixtures, `94ae82ab7` review fixes round 1; round 2 (KolbyML) in the
   working tree, uncommitted. Code as it stands:
   - `crates/arbutil/src/evm/user.rs`: `UserOutcome::from_data(kind, &[u8])`, inverse of
     `into_data`, port of `toResult` (payload via `Utf8OrHex`); `EvmApiMethod` derives
     `TryFromPrimitive`.
   - `programs.rs`: `pub struct Response { result, raw_data, cost: Gas }`;
     `create_config_handler(&ProgParams)` / `create_data_handler(&EvmData)` (ports of Go's
     `createHandler` methods); `call_program_loop(module_hash, calldata, gas, &EvmData,
     &ProgParams, FnMut(EvmApiMethod, &[u8]) -> Response) -> (Gas, UserOutcome)`, locals
     `request_id`/`request_len`/`request_type`/`request_data`, panics on `SystemError` with Go's
     message (`wasm.go:243`), `tracing::warn!(target: "stylus")` on `Failure` in debug mode
     (`:246`), done frame via `split_first_chunk::<8>`.
   - `arb-replay/src/lib.rs`: fixtures are the real types as consts: `EVM_DATA: EvmData`,
     `PROGRAM_PARAMS: ProgParams` (`debug_mode: ACTIVATION_PARAMS.debug`),
     `PREPARE_MAX_WASM_SIZE`, shared `MODULE_HASH`; `alloy-primitives` + `arbos` unconditional deps.
   - `main.rs`: `stylus_program_lifecycle()` imports the fixtures with `use arb_replay::{...}`,
     prepares, runs `call_program_loop` with a handler that prints each `(method, payload)` and
     answers `SET_RESPONSE_PARAMS`, echoes `(gas_left, u8::from(kind), output)` from
     `outcome.into_data()`.
   - `wasm_runner.rs`: `scripted_request` (request 0 = SetTransientBytes32 + MOCK_REQUEST_DATA,
     request 1 = done frame with `done_status`, default 0), `expect_id`, `enum Call { GetRequest,
     GetRequestData, SetResponse(SetResponseCall), SendResponse, Pop }` asserted as the exact
     CallProgramLoop sequence, `GO_PROGRAMS_IMPORTS` pin, `MOCK_SYSTEM_ERROR_STATUS`, local
     `program_params`; tests: main lifecycle, `replay_wasm_imports_every_programs_entry_point`,
     `replay_wasm_panics_on_stylus_system_error`, prepare scenario, activation error. 5/5.
   - Review threads, pmikolajczyk41 (Sept 29): L197 1:1 with Go, kept as the rule; L253 status
     handling inside the loop as Go, applied; L232 boilerplate out of the entrypoint, applied as
     the two `createHandler` ports; L204 tuples -> structs, handler half applied (`Response`),
     return half resolved by `UserOutcome` instead of a struct.
   - Review threads, KolbyML (approved Sept 29, fixes Sept 30): `to_result` moved to arbutil as
     `UserOutcome::from_data` (applied); `req_*` locals -> `request_*` (applied); fixture
     `PROG_PARAMS` -> `PROGRAM_PARAMS`, local `program_params` (applied; the arbos type stays
     `ProgParams`, Go's name); guest imports the fixtures with `use` (applied);
     `create_config_handler`/`create_data_handler` questioned, kept as ports of Go's
     `createHandler` and per pmikolajczyk's L232 (declined); `use tracing::warn` declined, crate
     and arb-evm use fully-qualified `tracing::` macros; lib.rs const layout called unorganized,
     pre-existing, tidy as a separate small PR. KolbyML asked for thumbs-up on pmikolajczyk's
     resolved threads.

NIT-5924 (follow-up ticket, opened Sept 29): request handler + arb-evm wiring. Shape agreed
Sept 30, two PRs, five commits. Starts after #958 merges.

Placement:
- `handle_request(&mut StylusEvmApi, EvmApiMethod, &[u8]) -> Response` in a new
  target-independent module `arb-stylus/src/request_handler.rs`; `Response` moves there
  verbatim from the wasm-only `programs.rs`, which imports it back. Native compile is required
  for the test.
- Raw ops are `pub(crate)` methods on `StylusEvmApi` in `evm_api_impl.rs` (private fields:
  journal, address, read_only, multi_gas). Extracted verbatim out of the existing bodies, not
  duplicated: `get_bytes32` (`:442`) = cache check else `sload_raw` + insert;
  `flush_storage_cache` (`:492`) = collect dirty then `sstore_raw`; `account_code` (`:935`) =
  `last_code` check else `account_code_raw`. Native behaviour unchanged, still covered by the
  existing tests and arb-fuzz. `sstore_raw(entries, gas_left) -> (EvmApiStatus, Gas)`; native
  flush maps `EvmApiStatus` back onto the `UserOutcomeKind` it returns today.

Per-method mapping (Go `api.go:380-486`):
- Delegate to `StylusEvmApi` as is: GetTransientBytes32, SetTransientBytes32, Contract/Delegate/
  StaticCall, Create1/2, EmitLog, AccountBalance, AccountCodeHash, AddPages.
- Raw ops: GetBytes32 (`sload_raw`, cost = sload cost only; program side adds `read_gas` and
  `evm_api_gas_to_use`, `req.rs:104-117`), SetTrieSlots (`sstore_raw`: read_only ->
  WriteProtection before any write; per slot cost > gas_left -> stop, cost = all gas, status
  Failure below ArbOS 50 else OutOfGas, `api.go:109-114`; Go's `Recording()` branch has no
  arb-reth counterpart), AccountCode (`account_code_raw`: touch cost, empty code when
  gas_left < cost).
- Status bytes: calls emit `UserOutcomeKind` (Go 0 or 2; user-host parses that enum); the two
  set methods emit `EvmApiStatus` 0..3 (user-host maps 3 -> Revert). Never cast one as the other.
- Creates: `1 ++ addr20` or `0 ++ err`; raw = revert data; on the error path Go charges the full
  requested `gas` from the payload (`api.go:435`), handler-level, not `StylusEvmApi`'s cost.
- Call return data: `StylusEvmApi` stores it; handler reads `get_return_data().slice()` into raw.
- CaptureHostIO: drain, empty result, cost 0 (unreachable, `tracing: false` in the runner).
- Trampolines: the arm's existing `DoCallFn`/`DoCreateFn`; the test supplies canned fn pointers.

Differential test (native, no wasm build):
- (a) `StylusEvmApi` driven directly through the `EvmApi` trait, as wasmer hostios do; (b)
  `EvmApiRequestor<VecReader, H>` with `H: RequestHandler<VecReader>` wrapping `handle_request`
  over a second `StylusEvmApi`, both on identical in-memory revm journals. Same call sequence;
  assert equal values, costs, `multi_gas`, `sstore_refund`. Costs match exactly because both
  sides run the same program-side `read_gas` schedule (`storage.rs:54`, `evm_api_impl.rs:250`).
- Run on a writable frame and avoid partial-OOG flushes: native flush walks a `HashMap` in
  arbitrary order, arbutil's cache flushes in key order, so write order differs.
- FINDING, native divergences from Go the test would expose (wasm handler follows Go, replay is
  consensus; file a native-parity ticket): read-only tstore and flush return `Failure`
  (`evm_api_impl.rs:520, 579`) where Go returns WriteProtection -> user-host Revert; create under
  write protection costs 0 (`:781`) where Go charges `gas`.
- Open before commit 1: can arb-stylus tests build a `revm::Journal` over an in-memory DB today,
  or does it need a dev-dependency (crib from arb-fuzz's flush tests).

arb-evm wasm arm (`evm.rs:1530-1544`), replacing the `Fatal` stub:
- Arm already has `evm_api` with trampolines, `evm_data` (right type), `stylus_config`,
  `gas_for_wasm`, `pages`, `fragment_reader`, `write_pages`. Add `ProgParams` beside
  `stylus_config` with `debug_mode: false` (what the native arm passes to `CompileConfig`,
  `evm.rs:1695`).
- `prepare_program(&module_hash.0, &code_hash.0, params.max_wasm_size, params.page_limit, false,
  params.version, || wasm)`; wasm bytes reconstructed as `load_module` does (classic:
  `decompress_wasm`; root: `get_wasm_from_root` with `fragment_reader`, enforce false). Extract a
  helper from `load_module` only if it is not one already.
- `evm_api.set_pages(pages)`, `write_pages(pages.open, pages.ever)` before; loop with
  `|m, p| handle_request(&mut evm_api, m, p)`; `write_pages(parent_open,
  evm_api.pages_ever().max(pages.ever))` after, as the native arm.
- Outcome: arbutil `UserOutcome` -> arbos `UserOutcome` + output: Success/Revert carry the bytes,
  Failure -> Failure with empty output, OutOfInk/OutOfStack as is, NativeStackOverflow and
  StorageCacheLimitExceeded -> `Err(StylusRunAbort::Fatal)`, SystemError already panicked in the
  loop. `StylusRunOutput { outcome, output, gas_left: gas_left.0, sstore_refund, multi_gas,
  sub_call_gas }` from the accessors.
- Proof: `cargo wasm-check` only; no runner executes arb-evm on wasm. Nesting (trampoline
  re-entry into `execute_stylus_program`) untested.

Commits:
- PR 1 `wasm-side-request-handler` (atop #958): (1) move `Response` into `request_handler.rs`;
  (2) extract the three raw ops, native methods call them; (3) `handle_request`, fifteen arms;
  (4) differential test + changelog.
- PR 2 `wasm-side-arb-evm-wiring` (atop PR 1): (5) the arm, stub removed, changelog.

CI findings (Sept 25):

- abba pr-gate on a stacked PR builds the baseline from master, not `github.base_ref`: run
  36122757226 job "build-baseline / build release binaries" checkout printed no `ref:` input and
  ran `git checkout -B master refs/remotes/origin/master`; feature build used
  `refs/pull/919/merge`. `_nitro-reth-bench-pr.yml` passes `ref: ${{ github.base_ref }}` to
  `_nitro-reth-build-release.yml` (`ref` input default ""). Report to CI owners; not this stack.
- #789 (merged 09:44 UTC) changed `genesis/arbitrum-sepolia.json` (`config`/`alloc` ->
  `chain-config`/`genesis`), `arb-node` genesis parsing and the bench driver's
  `build_custom_genesis` together. Old driver + new node = node never ready; the bench swallows
  node stderr unless `ARBRETH_BENCH_STREAM_LOGS=1` (`ARBRETH_BENCH_NODE_LOG` sets the filter).
  Reruns reuse first-attempt artifacts. Local repro of the CI command on HEAD passes (node ready
  in ~1 s). Baseline artifact downloaded and confirmed a proper x86-64 `arb-reth` with the flags.
- Earlier reds on the same PRs were flakes: `arb-bench::end_to_end abba_full_round_trip`
  (wall-clock A/B/B/A with 1 iteration, passes 3/3 locally) and an `arb-spec-tests` arbreth
  startup probe timeout (90 s, `runner.rs:246`, knob `ARB_SPEC_STARTUP_TIMEOUT`), both passed on
  rerun.

## Open questions

- Finding 1: the Go-vocabulary reading of "RequestHandler" is stated in NIT-5924's description;
  no objection from the ticket owner so far. Re-confirm before the handler PR.
