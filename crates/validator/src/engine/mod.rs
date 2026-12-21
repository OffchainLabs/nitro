// Copyright 2025-2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

use arbutil::Bytes32;

pub mod execution;
pub mod machine;
pub mod machine_locator;

pub(crate) const DEFAULT_JIT_CRANELIFT: bool = true;
pub(crate) const DEFAULT_WASM_MEMORY_USAGE_LIMIT: u64 = 1 << 32;

pub type ModuleRoot = Bytes32;
