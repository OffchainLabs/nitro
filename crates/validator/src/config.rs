// Copyright 2025-2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

//! Server Configuration and CLI Argument Parsing.
//!
//! This module defines the command-line interface (CLI) and configuration structures
//! for the validation server. It utilizes `clap` to parse arguments and environment variables
//! into strongly-typed configuration objects used throughout the application.

use std::{
    collections::HashMap,
    env,
    net::SocketAddr,
    path::{Path, PathBuf},
};

use alloy_rpc_types_engine::JwtSecret;
use anyhow::{Context as _, Result, anyhow};
use clap::{Parser, ValueEnum};
use tracing::info;

use crate::{
    engine::{
        DEFAULT_JIT_CRANELIFT, ModuleRoot, machine::JitProcessManager,
        machine_locator::MachineLocator, replay_binary,
    },
    jwt,
};

/// Mode-specific execution state, built at startup.
pub enum ExecutionMode {
    Native {
        module_cache: HashMap<ModuleRoot, CompiledModule>,
    },
    Continuous {
        // Not wrapped in Arc<> since the caller of ServerState is already wrapped.
        jit_manager: JitProcessManager,
    },
}

pub struct ServerState {
    /// Machine locator is responsible for locating replay.wasm binary and building
    /// a map of module roots to their respective location + binary
    pub locator: MachineLocator,
    pub available_workers: usize,
    pub execution: ExecutionMode,
    /// HS256 secret for JWT authentication; `None` disables auth.
    pub jwt_secret: Option<JwtSecret>,
}

impl ServerState {
    pub fn new(config: &ServerConfig, available_workers: usize) -> Result<Self> {
        let locator = MachineLocator::new(&config.root_path)?;

        let jwt_secret = config
            .jwt_secret
            .as_deref()
            .map(jwt::load_secret)
            .transpose()
            .context("failed to load JWT secret")?;

        if jwt_secret.is_some() {
            info!("JWT authentication enabled");
        }

        let execution = match config.mode {
            InputMode::Continuous => ExecutionMode::Continuous {
                jit_manager: JitProcessManager::new(&locator)?,
            },
            InputMode::Native => {
                let mut module_cache = HashMap::new();
                for meta in locator.module_roots() {
                    let binary = replay_binary(&meta.path);
                    let validator_opts = jit::ValidatorOpts {
                        binary: binary.clone(),
                        cranelift: DEFAULT_JIT_CRANELIFT,
                        debug: false,
                        require_success: false,
                        // Derived from `binary`'s directory, where a machine's library
                        // modules sit beside its replay.wasm.
                        machine_dir: None,
                    };
                    match jit::machine::compile_module(&validator_opts) {
                        Ok(compiled) => {
                            info!(
                                "Pre-compiled module for root 0x{} from {binary:?}",
                                meta.module_root
                            );
                            module_cache.insert(meta.module_root, compiled);
                        }
                        Err(err) => {
                            warn!(
                                "Failed to pre-compile module for root 0x{}: {err}",
                                meta.module_root
                            );
                        }
                    }
                }
                ExecutionMode::Native { module_cache }
            }
        };

        Ok(ServerState {
            locator,
            available_workers,
            execution,
            jwt_secret,
        })
    }

    /// Gracefully shuts down mode-specific resources.
    pub async fn shutdown(&self) -> Result<()> {
        match &self.execution {
            ExecutionMode::Continuous { jit_manager } => jit_manager.complete_machines().await,
            ExecutionMode::Native { .. } => Ok(()),
        }
    }
}

#[derive(Copy, Clone, Debug, ValueEnum)]
pub enum InputMode {
    Native,
    Continuous,
}

#[derive(Copy, Clone, Debug, ValueEnum, Default)]
pub enum LoggingFormat {
    #[default]
    Text,
    Json,
}
use jit::CompiledModule;
use tracing::warn;

const DEFAULT_NUM_WORKERS: usize = 4;

#[derive(Clone, Debug, Parser)]
pub struct ServerConfig {
    /// Socket address where the server should be run.
    #[clap(long, default_value = "0.0.0.0:4141")]
    pub address: SocketAddr,

    /// Logging format configuration.
    #[clap(long, value_enum, default_value_t = LoggingFormat::Text)]
    pub logging_format: LoggingFormat,

    /// Defines how Validator consumes input
    #[clap(long, value_enum, default_value_t = InputMode::Native)]
    pub mode: InputMode,

    #[clap(long)]
    workers: Option<usize>,

    /// Root path to where 0x1234.../replay.wasm machines are located
    #[clap(long)]
    pub root_path: Option<PathBuf>,

    /// Path to a file containing a 64-char hex JWT secret, or the hex string itself.
    /// When set, all requests must carry a valid `Authorization: Bearer <HS256-token>` header.
    #[clap(long)]
    pub jwt_secret: Option<String>,
}

impl ServerConfig {
    pub fn get_workers(&self) -> Result<usize> {
        if let Some(workers) = self.workers {
            Ok(workers)
        } else {
            let workers = match std::thread::available_parallelism() {
                Ok(count) => count.get(),
                Err(e) if e.kind() == std::io::ErrorKind::NotFound => {
                    warn!(
                        "Could not determine machine's available parallelism. Defaulting to {DEFAULT_NUM_WORKERS}."
                    );
                    DEFAULT_NUM_WORKERS
                }
                Err(e) => return Err(e.into()),
            };
            Ok(workers)
        }
    }
}

pub fn get_jit_path() -> Result<PathBuf> {
    let current_exe = env::current_exe().context("failed to get path of current executable")?;

    let is_test_env = current_exe.to_string_lossy().contains("deps");

    let candidate = if is_test_env {
        // CARGO_MANIFEST_DIR points to crates/validator, therefore we need to look for the
        // grandparent
        let manifest_dir = Path::new(env!("CARGO_MANIFEST_DIR"));
        if let Some(grandparent) = manifest_dir.parent().and_then(|p| p.parent()) {
            grandparent.join("target").join("bin").join("jit")
        } else {
            return Err(anyhow!(
                "Custom JIT path not found for test env: {manifest_dir:?}",
            ));
        }
    } else {
        current_exe
            .parent()
            .ok_or_else(|| anyhow!("failed to resolve parent directory of executable"))?
            .join("jit")
    };

    if candidate.exists() {
        return Ok(candidate);
    }

    // 3. Fallback: Search system PATH
    // We treat a missing PATH var as "just continue" rather than a hard error
    if let Ok(path_var) = env::var("PATH") {
        for split_path in env::split_paths(&path_var) {
            let joined = split_path.join("jit");
            if joined.exists() {
                return Ok(joined);
            }
        }
    }

    Err(anyhow!(
        "jit binary not found in local paths or system PATH"
    ))
}

#[cfg(test)]
mod tests {
    use clap::Parser;

    use crate::config::{ServerConfig, get_jit_path};

    #[test]
    fn verify_cli() {
        use clap::CommandFactory;
        ServerConfig::command().debug_assert()
    }

    #[test]
    fn capacity_parsing() {
        let server_config = ServerConfig::try_parse_from(["server"]).unwrap();

        assert!(server_config.workers.is_none());
        let workers = server_config.get_workers().unwrap();
        assert!(workers > 0);
    }

    #[test]
    fn test_get_jit_path() {
        let jit_path = get_jit_path().unwrap();

        assert!(jit_path.exists(), "JIT binary does not exist");
        assert!(
            jit_path.is_file(),
            "JIT path points to a directory, expected a file"
        );

        let path_str = jit_path.to_str().expect("path contains invalid utf-8");

        assert!(
            path_str.contains("target/bin/jit"),
            "Path {:?} did not contain expected substring 'target/bin/jit'",
            jit_path
        );
    }
}
