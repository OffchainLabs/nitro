// Copyright 2021-2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

//! A just-in-time runner for the same machine the prover proves.
//!
//! # The two stores
//!
//! A validation runs on **two wasmer stores**, and almost every type and module
//! in this crate belongs to one of them. Naming which is the first thing each
//! module doc does.
//!
//! - The **replay store** lives on the main thread and holds `replay.wasm` and
//!   `program_exec.wasm`. Its host state is [`machine::WasmEnv`], and
//!   [`machine::instantiate`] builds it.
//! - The **Stylus host store** lives on a cothread and holds the machine's
//!   `user_host.wasm`, `forward.wasm` and every Stylus program linked into
//!   them. Its host state is `stylus_host::StylusHostEnv`, and
//!   `stylus_host::build_store` builds it.
//!
//! Only one of those two env types is named for its store. `WasmEnv` predates
//! the split and is shared with upstream nitro, so it keeps that name to hold
//! the diff down; the store it serves is named here instead.
//!
//! The split is not a design preference. A Stylus program calls back into Go
//! part-way through executing, and wasmer cannot suspend a call, so the program
//! has to be parked on a second real thread while the host services it.
//! `bridge::StylusHostBridge` is the main thread's handle on that thread; see
//! `bridge` for why a store cannot simply be shared.
//!
//! # Where each module sits
//!
//! | module | store |
//! |---|---|
//! | [`machine`] | the replay store: its env, lifecycle and import table |
//! | `programs` | the replay store's `programs` namespace — the main-thread side of the bridge |
//! | `bridge` | the boundary between the two |
//! | `stylus_host` | the Stylus host store: its env, hostios and construction |
//! | `link` | neither — the prover's linking rule, applied when building either |

use std::{io::BufWriter, net::TcpStream, path::PathBuf, time::Duration};

use arbutil::Bytes32;
use clap::{Args, Parser, Subcommand};
use wasmer::{FrameInfo, FunctionEnv, Instance, Pages, Store};

use crate::machine::Escape;

pub(crate) mod bridge;
pub(crate) mod link;
pub mod machine;
pub(crate) mod programs;
pub(crate) mod stylus_host;
mod test;

pub use machine::CompiledModule;

#[derive(Clone, Debug, Parser)]
pub struct Opts {
    /// General validator configuration
    #[command(flatten)]
    pub validator: ValidatorOpts,
    /// How the validation inputs are provided
    #[command(subcommand)]
    pub input_mode: InputMode,
}

#[derive(Clone, Debug, Args)]
pub struct ValidatorOpts {
    /// The machine directory to validate against: `replay.wasm` plus the
    /// library modules it was built with.
    ///
    /// The directory is the unit, not the replay binary. jit runs the Stylus
    /// host by executing that machine's own `user_host.wasm`, `forward.wasm`
    /// and `program_exec.wasm`, so its hostio semantics follow the machine
    /// rather than the version jit itself was built at — which only holds if
    /// all four files come from one build. Naming the directory is what makes
    /// mixing them inexpressible.
    #[clap(short, long)]
    pub machine_dir: PathBuf,
    /// Use Cranelift backend
    #[clap(long, default_value_t = true)]
    pub cranelift: bool,
    /// Enable debug output
    #[clap(long)]
    pub debug: bool,
    /// Require that the validation succeeds
    #[clap(long)]
    pub require_success: bool,
}

#[derive(Clone, Debug, Subcommand)]
pub enum InputMode {
    /// Use a local JSON file containing the inputs
    Json {
        /// Path to the JSON input file
        #[clap(long)]
        inputs: PathBuf,
    },
    /// Use flag values and local files for inputs
    Local(LocalInput),
    /// Use direct Rust objects
    #[command(skip)]
    Native(validation::ValidationInput),
    /// Continuously read new inputs from TCP connections
    Continuous,
}

#[derive(Clone, Debug, Args)]
pub struct LocalInput {
    #[clap(flatten)]
    pub old_state: GlobalState,
    #[clap(long, default_value = "0")]
    pub delayed_inbox_position: u64,
    #[clap(long)]
    pub inbox: Vec<PathBuf>,
    #[clap(long)]
    pub delayed_inbox: Vec<PathBuf>,
    #[clap(long)]
    pub preimages: Option<PathBuf>,
}

#[derive(Clone, Debug, Args)]
pub struct GlobalState {
    #[clap(long, value_parser = cli_parsing::parse_hex)]
    pub last_block_hash: Bytes32,
    #[clap(long, value_parser = cli_parsing::parse_hex)]
    pub last_send_root: Bytes32,
    #[clap(long, default_value = "0")]
    pub inbox_position: u64,
    #[clap(long, default_value = "0")]
    pub position_within_message: u64,
}

impl From<validation::GoGlobalState> for GlobalState {
    fn from(state: validation::GoGlobalState) -> Self {
        Self {
            last_block_hash: state.block_hash,
            last_send_root: state.send_root,
            inbox_position: state.batch,
            position_within_message: state.pos_in_batch,
        }
    }
}

impl From<GlobalState> for validation::GoGlobalState {
    fn from(state: GlobalState) -> Self {
        Self {
            block_hash: state.last_block_hash,
            send_root: state.last_send_root,
            batch: state.inbox_position,
            pos_in_batch: state.position_within_message,
        }
    }
}

/// Result of running the JIT validation.
pub struct RunResult {
    /// Amount of memory used by the Wasm instance.
    pub memory_used: Pages,
    /// Total runtime of the Wasm instance (measured from the first wavmio instruction to finish).
    pub runtime: Duration,

    /// New global state after running the Wasm instance. May be invalid, if `self.error` is
    /// `Some`.
    pub new_state: GlobalState,

    /// Error encountered during execution, if any.
    pub error: Option<Escape>,
    /// Stack trace of the error, if any.
    pub trace: Vec<FrameInfo>,
    /// Optional socket to report results back to the spawner, if `InputMode` was `Continuous`.
    pub socket: Option<BufWriter<TcpStream>>,
}

/// Runs JIT validation, compiling the binary fresh each time.
///
/// For repeated executions with the same binary, prefer [`run_with_module`]
/// with a cached [`CompiledModule`].
pub fn run(opts: &Opts) -> eyre::Result<RunResult> {
    let (instance, env, mut store) = machine::create(opts)?;
    run_instance(instance, env, &mut store)
}

/// Runs JIT validation using a pre-compiled module.
///
/// This avoids re-compiling the WASM binary on every call. The caller is
/// responsible for caching the [`CompiledModule`] (e.g. per `module_root`).
pub fn run_with_module(compiled: &CompiledModule, opts: &Opts) -> eyre::Result<RunResult> {
    let (instance, env, mut store) = machine::instantiate(compiled, opts)?;
    run_instance(instance, env, &mut store)
}

/// Runs a fully-instantiated WASM instance and collects the result.
fn run_instance(
    instance: Instance,
    env: FunctionEnv<machine::WasmEnv>,
    store: &mut Store,
) -> eyre::Result<RunResult> {
    let outcome = instance.exports.get_function("_start")?.call(store, &[]);

    let memory_used = instance.exports.get_memory("memory")?.view(store).size();
    let env = env.as_mut(store);

    let mut result = RunResult {
        memory_used,
        runtime: env.process.timestamp.elapsed(),
        new_state: GlobalState {
            last_block_hash: Bytes32(env.input.large_globals[0]),
            last_send_root: Bytes32(env.input.large_globals[1]),
            inbox_position: env.input.small_globals[0],
            position_within_message: env.input.small_globals[1],
        },
        error: None,
        trace: vec![],
        // It is okay to take the socket ownership here because `env` will be dropped after this
        // function returns.
        socket: env.process.socket.take().map(|(w, _)| w),
    };

    match outcome {
        Ok(value) => {
            // The proper way `_start` returns successfully is by trapping with an exit code `0`,
            // not by returning a value.
            result.error = Some(Escape::UnexpectedReturn(value.to_vec()));
        }
        Err(err) => {
            result.trace = err.trace().to_vec();
            match Escape::from(err) {
                Escape::Exit(0) => {}
                escape => {
                    result.error = Some(escape);
                }
            }
        }
    }

    Ok(result)
}

mod cli_parsing {
    use arbutil::Bytes32;

    pub fn parse_hex(mut arg: &str) -> eyre::Result<Bytes32> {
        if arg.starts_with("0x") {
            arg = &arg[2..];
        }
        let mut bytes32 = [0u8; 32];
        hex::decode_to_slice(arg, &mut bytes32)?;
        Ok(bytes32.into())
    }
}
