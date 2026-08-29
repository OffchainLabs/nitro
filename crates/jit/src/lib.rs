// Copyright 2021-2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

use std::{io::BufWriter, net::TcpStream, path::PathBuf, time::Duration};

use arbutil::Bytes32;
use clap::{Args, Parser, Subcommand};
use wasmer::{FrameInfo, FunctionEnv, Instance, Pages, Store};

use crate::machine::Escape;

mod caller_env;
pub mod cothread;
pub mod link;
pub mod loaded_host;
pub mod machine;
pub mod program;
pub mod stylus_backend;
mod test;
pub mod wavm_env;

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
    /// Path to the `replay.wasm` binary
    #[clap(short, long)]
    pub binary: PathBuf,
    /// Directory holding `user_host.wasm`, `forward.wasm` and
    /// `program_exec.wasm`. Defaults to the directory containing `--binary`,
    /// where a machine's libraries sit alongside its `replay.wasm`.
    ///
    /// jit runs the Stylus host by executing these modules, so its hostio
    /// semantics follow the machine being validated rather than the version
    /// jit itself was built at.
    #[clap(long)]
    pub machine_dir: Option<PathBuf>,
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

impl ValidatorOpts {
    /// Where to load the library modules from.
    ///
    /// A machine directory holds `replay.wasm` beside the libraries it was
    /// built with, so the default keeps the two in step: pointing jit at a
    /// replay binary implicitly selects the matching Stylus host.
    pub fn machine_dir(&self) -> eyre::Result<PathBuf> {
        if let Some(dir) = &self.machine_dir {
            return Ok(dir.clone());
        }
        match self.binary.parent() {
            Some(dir) => Ok(dir.to_path_buf()),
            None => eyre::bail!(
                "--binary {:?} has no parent directory to load the \
                                 library modules from; pass --machine-dir",
                self.binary
            ),
        }
    }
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
