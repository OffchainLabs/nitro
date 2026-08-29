// Copyright 2022-2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

use std::{
    collections::HashMap,
    fs::File,
    io::{self, BufReader, BufWriter, ErrorKind, Read},
    net::TcpStream,
    path::PathBuf,
    sync::{Arc, Mutex, MutexGuard},
    time::Instant,
};

use arbutil::{Bytes32, Color, PreimageType, crypto};
use caller_env::{
    GoRuntimeState,
    arbcrypto::host::{ecrecovery, keccak256},
    brotli::host::{brotli_compress, brotli_decompress},
    wasip1_stub::host as wasi,
    wasmer_traits::HasMemory,
    wavmio::{HasInput, host as wavmio},
};
use eyre::{ErrReport, Report, Result, bail};
use prover::programs::config::CompileConfig;
use thiserror::Error;
use validation::{ValidationInput, local_target, transfer::receive_validation_input};
use wasmer::{
    Engine, Function, FunctionEnv, FunctionEnvMut, Instance, Memory, Module, RuntimeError, Store,
    imports, sys::CompilerConfig,
};
use wasmer_compiler_cranelift::Cranelift;

use crate::{InputMode, LocalInput, Opts, ValidatorOpts, program, stylus_backend::CothreadHandler};

/// A pre-compiled WASM module bundled with the Engine that produced it.
///
/// Cheap to clone (both `Module` and `Engine` are Arc-based internally).
/// Safe to share across threads (`Send + Sync`).
///
/// Use [`compile_module`] to create one, then [`instantiate`] to create
/// per-request instances cheaply.
#[derive(Clone)]
pub struct CompiledModule {
    module: Module,
    engine: Engine,
}

/// Compiles a WASM binary into a reusable [`CompiledModule`].
///
/// This is the expensive operation that should be done once and cached.
/// The resulting `CompiledModule` can be passed to [`instantiate`] to create
/// per-request instances without re-compiling.
pub fn compile_module(validator: &ValidatorOpts) -> Result<CompiledModule> {
    let engine = make_engine(validator.cranelift);
    let wasm = std::fs::read(&validator.binary)?;
    let module = Module::new(&engine, wasm)?;
    Ok(CompiledModule { module, engine })
}

/// Creates a new WASM instance from a pre-compiled module and per-request options.
///
/// This is the cheap, per-request operation. It creates a fresh `Store` from the
/// compiled module's `Engine`, builds the `WasmEnv`, and instantiates the module.
pub fn instantiate(
    compiled: &CompiledModule,
    opts: &Opts,
) -> Result<(Instance, FunctionEnv<WasmEnv>, Store)> {
    let mut store = Store::new(compiled.engine.clone());

    let env = WasmEnv::try_from(opts)?;
    let func_env = FunctionEnv::new(&mut store, env);

    let mut imports = imports(&mut store, &func_env);

    // With a machine directory, the Stylus host comes from the machine's own
    // library modules rather than from jit. Replacing the namespace wholesale
    // means there is no path by which jit's native implementation can service
    // a call once the loaded one is in play.
    if let Some(dir) = opts.validator.machine_dir.clone() {
        let programs =
            crate::loaded_host::programs_namespace(&mut store, &func_env, &compiled.module, &dir)?;
        imports.register_namespace("programs", programs);
    }

    let instance = Instance::new(&mut store, &compiled.module, &imports)?;

    let memory = instance.exports.get_memory("memory")?.clone();
    func_env.as_mut(&mut store).memory = Some(memory);

    Ok((instance, func_env, store))
}

/// Creates a WASM instance by compiling the binary and instantiating it.
///
/// This is a convenience function that combines [`compile_module`] and [`instantiate`].
/// For repeated executions with the same binary, prefer caching the result of
/// `compile_module()` and calling `instantiate()` directly.
pub fn create(opts: &Opts) -> Result<(Instance, FunctionEnv<WasmEnv>, Store)> {
    let compiled = compile_module(&opts.validator)?;
    instantiate(&compiled, opts)
}

fn make_engine(cranelift: bool) -> Engine {
    match cranelift {
        true => make_cranelift_engine(),
        false => make_llvm_engine(),
    }
}

fn make_cranelift_engine() -> Engine {
    let mut compiler = Cranelift::new();
    compiler.canonicalize_nans(true);
    compiler.enable_verifier();

    Engine::from(compiler)
}

#[cfg(not(feature = "llvm"))]
fn make_llvm_engine() -> Engine {
    panic!("Please rebuild with the \"llvm\" feature for LLVM support");
}
#[cfg(feature = "llvm")]
fn make_llvm_engine() -> Engine {
    let mut compiler = wasmer_compiler_llvm::LLVM::new();
    compiler.canonicalize_nans(true);
    compiler.opt_level(wasmer_compiler_llvm::LLVMOptLevel::Aggressive);
    compiler.enable_verifier();
    Engine::from(compiler)
}

fn imports(store: &mut Store, func_env: &FunctionEnv<WasmEnv>) -> wasmer::Imports {
    macro_rules! func {
        ($func:expr_2021) => {
            Function::new_typed_with_env(store, func_env, $func)
        };
    }
    let mut imports = imports! {
        "arbcompress" => {
            "brotli_compress" => func!(brotli_compress::<WasmEnv>),
            "brotli_decompress" => func!(brotli_decompress::<WasmEnv>),
        },
        "arbcrypto" => {
            "ecrecovery" => func!(ecrecovery::<WasmEnv>),
            "keccak256" => func!(keccak256::<WasmEnv>),
        },
        "hooks" => {
            "beforeFirstIO" => func!(|_: WasmEnvMut|{}),
        },
        "wavmio" => {
            "getGlobalStateBytes32" => func!(wavmio::get_global_state_bytes32::<WasmEnv>),
            "setGlobalStateBytes32" => func!(wavmio::set_global_state_bytes32::<WasmEnv>),
            "getGlobalStateU64" => func!(wavmio::get_global_state_u64::<WasmEnv>),
            "setGlobalStateU64" => func!(wavmio::set_global_state_u64::<WasmEnv>),
            "readInboxMessage" => func!(wavmio::read_inbox_message::<WasmEnv>),
            "readDelayedInboxMessage" => func!(wavmio::read_delayed_inbox_message::<WasmEnv>),
            "resolvePreImage" => func!(wavmio::resolve_keccak_preimage::<WasmEnv>),
            "resolveTypedPreimage" => func!(wavmio::resolve_typed_preimage::<WasmEnv>),
            "validateCertificate" => func!(wavmio::validate_certificate::<WasmEnv>),
        },
        "programs" => {
            "program_prepare" => func!(program::program_prepare),
            "program_requires_prepare" => func!(program::program_requires_prepare),
            "new_program" => func!(program::new_program),
            "pop" => func!(program::pop),
            "set_response" => func!(program::set_response),
            "get_request" => func!(program::get_request),
            "get_request_data" => func!(program::get_request_data),
            "start_program" => func!(program::start_program),
            "send_response" => func!(program::send_response),
            "create_stylus_config" => func!(program::create_stylus_config),
            "create_evm_data" => func!(program::create_evm_data),
            "create_evm_data_v2" => func!(program::create_evm_data_v2),
            "create_evm_data_v3" => func!(program::create_evm_data_v3),
            "activate" => func!(program::activate),
            "activate_v2" => func!(program::activate_v2),
        },
    };
    let mut wasi_ns = wasi::exports(store, func_env);
    wasi_ns.insert(
        "proc_exit",
        func!(|_: WasmEnvMut, code: u32| Err::<(), Escape>(Escape::Exit(code))),
    );
    imports.register_namespace("wasi_snapshot_preview1", wasi_ns);
    imports
}

#[derive(Error, Debug)]
pub enum Escape {
    #[error("program exited with status code `{0}`")]
    Exit(u32),
    #[error("jit failed with `{0}`")]
    Failure(String),
    #[error("hostio failed with `{0}`")]
    HostIO(String),
    #[error("comms with child instance failed with `{0}`")]
    Child(ErrReport),
    #[error("hostio socket failed with `{0}`")]
    SocketError(#[from] io::Error),
    #[error("unexpected return from _start `{0:?}`")]
    UnexpectedReturn(Vec<wasmer::Value>),
}

pub type MaybeEscape = Result<(), Escape>;

impl Escape {
    pub fn exit(code: u32) -> MaybeEscape {
        Err(Self::Exit(code))
    }

    pub fn hostio<T, S: AsRef<str>>(message: S) -> Result<T, Escape> {
        Err(Self::HostIO(message.as_ref().to_string()))
    }
}

impl From<caller_env::wavmio::WavmioError> for Escape {
    fn from(e: caller_env::wavmio::WavmioError) -> Self {
        Self::HostIO(e.0)
    }
}

impl From<RuntimeError> for Escape {
    fn from(outcome: RuntimeError) -> Self {
        outcome
            .downcast()
            .unwrap_or_else(|outcome| Escape::Failure(format!("unknown runtime error: {outcome}")))
    }
}

pub type WasmEnvMut<'a> = FunctionEnvMut<'a, WasmEnv>;
pub type ModuleAsm = Arc<[u8]>;

#[derive(Default)]
pub struct WasmEnv {
    /// Mechanism for reading and writing the module's memory
    pub memory: Option<Memory>,
    /// Go's general runtime state.
    ///
    /// Shared with the store holding `user_host.wasm`: the proof machine
    /// serves both modules from one `wasi_stub.wasm` instance, so a single
    /// monotonic clock and PRNG stream covers them both. Two independent
    /// copies would diverge the moment user_host drew from its own.
    pub go_state: Arc<Mutex<GoRuntimeState>>,
    /// Validation input (globals, inbox, preimages). Note: module_asms is drained
    /// into the `module_asms` field below during loading, so it will be empty at runtime.
    pub input: ValidationInput,
    /// Arc-wrapped module assemblies, drained from `input.module_asms` to allow
    /// cheap cloning when passing modules to stylus program threads.
    pub module_asms: HashMap<Bytes32, ModuleAsm>,
    /// The purpose and connections of this process
    pub process: ProcessEnv,
    /// Machine directory to load `user_host.wasm` and friends from. When set,
    /// the Stylus host comes from these modules instead of from jit.
    pub machine_dir: Option<PathBuf>,
    /// The second stack the library modules park on, started on first use.
    pub cothread: Option<Arc<crate::cothread::Cothread>>,
    // threads
    pub threads: Vec<CothreadHandler>,
}

impl WasmEnv {
    /// Engine used to deserialize activated Stylus programs.
    ///
    /// The Stylus middleware runs at compile time and `deserialize_unchecked`
    /// skips the artifact's header check, so what matters here is the target
    /// and compiler backend, not the Stylus version an artifact was compiled
    /// at — which jit no longer sees, since `create_stylus_config` is now
    /// handled inside the loaded `user_host.wasm`.
    pub(crate) fn stylus_engine(&self) -> Result<wasmer::Engine> {
        Ok(CompileConfig::default().engine(stylus::target_cache::target_native()))
    }

    /// The clock and PRNG shared with the store holding `user_host.wasm`.
    pub(crate) fn go_state(&self) -> MutexGuard<'_, GoRuntimeState> {
        self.go_state.lock().expect("go runtime state poisoned")
    }

    /// Ensures the [`ValidationInput`] is loaded and returns a mutable reference to it.
    ///
    /// On the first wavmio call: reads a validator address from stdin, forks, connects to
    /// the socket, and loads the input. Subsequent calls return immediately.
    pub(crate) fn acquire_input(&mut self) -> Result<&mut ValidationInput, Escape> {
        let debug = self.process.debug;

        if !self.process.reached_wavmio {
            if debug {
                let time = format!("{}ms", self.process.timestamp.elapsed().as_millis());
                println!("Created the machine in {}.", time.pink());
            }
            self.process.timestamp = Instant::now();
            self.process.reached_wavmio = true;
        }

        if self.process.already_has_input {
            return Ok(&mut self.input);
        }

        // SAFETY: signal() is async-signal-safe; SIG_IGN is a valid handler that
        // suppresses SIGCHLD and prevents child processes from becoming zombies.
        unsafe {
            libc::signal(libc::SIGCHLD, libc::SIG_IGN);
        }

        let stdin = io::stdin();
        let mut address = String::new();

        loop {
            if let Err(error) = stdin.read_line(&mut address) {
                return match error.kind() {
                    ErrorKind::UnexpectedEof => Err(Escape::Exit(0)),
                    error => Err(Escape::HostIO(format!("Error reading stdin: {error}"))),
                };
            }

            address.pop(); // pop the newline
            if address.is_empty() {
                return Err(Escape::Exit(0));
            }
            if debug {
                println!("Child will connect to {address}");
            }

            // SAFETY: fork() is called in a single-threaded context (this is the
            // machine's setup loop before any worker threads are spawned), so
            // duplicating the process state is safe. The child breaks immediately
            // without returning to async-unsafe code paths.
            unsafe {
                match libc::fork() {
                    -1 => return Err(Escape::HostIO("Failed to fork".into())),
                    0 => break,                   // we're the child process
                    _ => address = String::new(), // we're the parent process
                }
            }
        }

        self.process.timestamp = Instant::now();
        if debug {
            println!("Connecting to {address}");
        }
        let socket = TcpStream::connect(&address)?;
        socket.set_nodelay(true)?;

        let mut reader = BufReader::new(socket.try_clone()?);
        let input = receive_validation_input(&mut reader)?;
        load_validation_input(self, input);

        let writer = BufWriter::new(socket);
        self.process.socket = Some((writer, reader));
        Ok(&mut self.input)
    }
}

impl HasInput for WasmEnv {
    type Escape = Escape;

    fn input(&mut self) -> Result<&mut ValidationInput, Escape> {
        self.acquire_input()
    }
}

impl HasMemory for WasmEnv {
    fn memory(&self) -> Memory {
        self.memory.clone().expect("memory not set in WasmEnv")
    }
}

impl TryFrom<&Opts> for WasmEnv {
    type Error = Report;

    fn try_from(opts: &Opts) -> Result<Self> {
        let mut env = Self::default();
        env.process.debug = opts.validator.debug;
        env.machine_dir = opts.validator.machine_dir.clone();

        match &opts.input_mode {
            InputMode::Json { inputs } => {
                let file = File::open(inputs)?;
                let req = validation::ValidationRequest::from_reader(BufReader::new(file))?;
                let input = ValidationInput::from_request(&req, local_target())
                    .map_err(|e| eyre::eyre!(e))?;
                load_validation_input(&mut env, input);
            }
            InputMode::Local(local) => prepare_env_from_files(&mut env, local)?,
            InputMode::Native(vi) => load_validation_input(&mut env, vi.clone()),
            InputMode::Continuous => {}
        }
        Ok(env)
    }
}

fn prepare_env_from_files(env: &mut WasmEnv, input: &LocalInput) -> Result<()> {
    let mut vi = ValidationInput {
        small_globals: [
            input.old_state.inbox_position,
            input.old_state.position_within_message,
        ],
        large_globals: [
            input.old_state.last_block_hash.0,
            input.old_state.last_send_root.0,
        ],
        ..Default::default()
    };

    let mut inbox_position = input.old_state.inbox_position;
    let mut delayed_position = input.delayed_inbox_position;

    for path in &input.inbox {
        let mut msg = vec![];
        File::open(path)?.read_to_end(&mut msg)?;
        vi.sequencer_messages.insert(inbox_position, msg);
        inbox_position += 1;
    }
    for path in &input.delayed_inbox {
        let mut msg = vec![];
        File::open(path)?.read_to_end(&mut msg)?;
        vi.delayed_messages.insert(delayed_position, msg);
        delayed_position += 1;
    }

    if let Some(path) = &input.preimages {
        let mut file = BufReader::new(File::open(path)?);
        let mut preimages = Vec::new();
        let filename = path.to_string_lossy();
        loop {
            let mut size_buf = [0u8; 8];
            match file.read_exact(&mut size_buf) {
                Ok(()) => {}
                Err(err) if err.kind() == ErrorKind::UnexpectedEof => break,
                Err(err) => bail!("Failed to parse {filename}: {}", err),
            }
            let size = u64::from_le_bytes(size_buf) as usize;
            let mut buf = vec![0u8; size];
            file.read_exact(&mut buf)?;
            preimages.push(buf);
        }
        let keccak_preimages = vi
            .preimages
            .entry(PreimageType::Keccak256 as u8)
            .or_default();
        for preimage in preimages {
            let hash = crypto::keccak(&preimage);
            keccak_preimages.insert(hash, preimage);
        }
    }

    load_validation_input(env, vi);
    Ok(())
}

pub(crate) fn load_validation_input(env: &mut WasmEnv, mut input: ValidationInput) {
    env.process.already_has_input = true;
    let module_asms = std::mem::take(&mut input.module_asms);
    for (module_hash, module_asm) in module_asms {
        env.module_asms
            .insert(Bytes32(module_hash), module_asm.into());
    }
    env.input = input;
}

pub struct ProcessEnv {
    /// Whether the validation input is already available or do we have to fork and read it
    pub already_has_input: bool,
    /// Whether to print debugging info
    pub debug: bool,
    /// Mechanism for asking for preimages and returning results
    pub socket: Option<(BufWriter<TcpStream>, BufReader<TcpStream>)>,
    /// A timestamp that helps with printing at various moments
    pub timestamp: Instant,
    /// Whether the machine has reached the first wavmio instruction
    pub reached_wavmio: bool,
}

impl Default for ProcessEnv {
    fn default() -> Self {
        Self {
            already_has_input: false,
            debug: false,
            socket: None,
            timestamp: Instant::now(),
            reached_wavmio: false,
        }
    }
}
