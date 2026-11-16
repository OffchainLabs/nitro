// Copyright 2022-2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

#![allow(clippy::field_reassign_with_default)]

use std::fmt::Debug;

use arbutil::evm::api::{Gas, Ink};
use derivative::Derivative;
use fnv::FnvHashMap as HashMap;
use wasmer_types::{FunctionIndex, Pages, SignatureIndex, WASM_PAGE_SIZE};
use wasmparser::Operator;
#[cfg(feature = "native")]
use {
    super::{
        MiddlewareWrapper, counter::Counter, depth::DepthChecker, dynamic::DynamicMeter,
        heap::HeapBound, meter::Meter, start::StartMover,
    },
    std::sync::Arc,
    wasmer::{
        Engine, Store,
        sys::{Cranelift, CraneliftOptLevel, Target},
    },
    wasmer_compiler_singlepass::Singlepass,
};

use super::DEFAULT_SINGLEPASS_OUTPUT_SIZE_LIMIT;
use crate::{programs::meter, value::FunctionType};

/// Minimum Stylus version that uses the spec-compliant `memory.fill` implementation.
/// Prior versions built the 64-bit fill pattern without masking the value to 8 bits.
pub const FIXED_MEMORY_FILL_VERSION: u16 = 3;

/// Minimum Stylus version that disables multi-value returns (not supported by the prover).
pub const MULTI_VALUE_DISABLED_VERSION: u16 = 3;

#[derive(Clone, Copy, Debug)]
#[repr(C)]
pub struct StylusConfig {
    /// Version the program was compiled against
    pub version: u16,
    /// The maximum size of the stack, measured in words
    pub max_depth: u32,
    /// Pricing parameters supplied at runtime
    pub pricing: PricingParams,
}

#[derive(Clone, Copy, Debug)]
#[repr(C)]
pub struct PricingParams {
    /// The price of ink, measured in bips of an evm gas
    pub ink_price: u32,
}

impl Default for StylusConfig {
    fn default() -> Self {
        Self {
            version: 0,
            max_depth: u32::MAX,
            pricing: PricingParams::default(),
        }
    }
}

impl Default for PricingParams {
    fn default() -> Self {
        Self { ink_price: 1 }
    }
}

impl StylusConfig {
    pub const fn new(version: u16, max_depth: u32, ink_price: u32) -> Self {
        let pricing = PricingParams::new(ink_price);
        Self {
            version,
            max_depth,
            pricing,
        }
    }
}

#[allow(clippy::inconsistent_digit_grouping)]
impl PricingParams {
    pub const fn new(ink_price: u32) -> Self {
        Self { ink_price }
    }

    pub fn gas_to_ink(&self, gas: Gas) -> Ink {
        Ink(gas.0.saturating_mul(self.ink_price.into()))
    }

    pub fn ink_to_gas(&self, ink: Ink) -> Gas {
        Gas(ink.0 / self.ink_price as u64) // ink_price is never 0
    }
}

pub type SigMap = HashMap<SignatureIndex, FunctionType>;
pub type FunctionMap = HashMap<FunctionIndex, FunctionType>;
pub type OpCosts = fn(&Operator, &SigMap, &FunctionMap) -> u64;

#[derive(Clone, Debug, Derivative)]
#[derivative(Default)]
pub struct CompileConfig {
    /// Version of the compiler to use
    pub version: u16,
    /// Pricing parameters used for metering
    pub pricing: CompilePricingParams,
    /// Memory bounds
    pub bounds: CompileMemoryParams,
    /// Debug parameters for test chains
    pub debug: CompileDebugParams,
    /// Maximum emitted machine code size for a Singlepass module
    #[derivative(Default(value = "Some(DEFAULT_SINGLEPASS_OUTPUT_SIZE_LIMIT)"))]
    max_singlepass_output_size: Option<usize>,
}

#[derive(Clone, Copy, Debug)]
pub struct CompileMemoryParams {
    /// The maximum number of pages a program may start with
    pub heap_bound: Pages,
    /// The maximum size of a stack frame, measured in words
    pub max_frame_size: u32,
    /// The maximum number of overlapping value lifetimes in a frame
    pub max_frame_contention: u16,
}

#[derive(Clone, Derivative)]
#[derivative(Debug)]
pub struct CompilePricingParams {
    /// Associates opcodes to their ink costs
    #[derivative(Debug = "ignore")]
    pub costs: OpCosts,
    /// Cost of checking the amount of ink left.
    pub ink_header_cost: u64,
    /// Per-byte `MemoryFill` cost
    pub memory_fill_ink: u64,
    /// Per-byte `MemoryCopy` cost
    pub memory_copy_ink: u64,
}

#[derive(Clone, Debug, Default)]
pub struct CompileDebugParams {
    /// Allow debug functions
    pub debug_funcs: bool,
    /// Retain debug info
    pub debug_info: bool,
    /// Add instrumentation to count the number of times each kind of opcode is executed
    pub count_ops: bool,
}

impl Default for CompilePricingParams {
    fn default() -> Self {
        Self {
            costs: |_, _, _| 0,
            ink_header_cost: 0,
            memory_fill_ink: 0,
            memory_copy_ink: 0,
        }
    }
}

impl Default for CompileMemoryParams {
    fn default() -> Self {
        Self {
            heap_bound: Pages(u32::MAX / WASM_PAGE_SIZE as u32),
            max_frame_size: u32::MAX,
            max_frame_contention: u16::MAX,
        }
    }
}

impl CompileConfig {
    pub fn with_max_singlepass_output_size(mut self, limit: Option<usize>) -> Self {
        self.max_singlepass_output_size = limit;
        self
    }

    pub fn max_singlepass_output_size(&self) -> Option<usize> {
        self.max_singlepass_output_size
    }

    pub fn version(version: u16, debug_chain: bool) -> Self {
        let mut config = Self::default();
        config.version = version;
        config.debug.debug_funcs = debug_chain;
        config.debug.debug_info = debug_chain;

        match version {
            0 => {}
            1..=4 => {
                config.bounds.heap_bound = Pages(128); // 8 mb
                config.bounds.max_frame_size = 10 * 1024;
                config.bounds.max_frame_contention = 4096;
                config.pricing = CompilePricingParams {
                    costs: match version {
                        1..=3 => meter::pricing_v1,
                        _ => meter::pricing_v2,
                    },
                    ink_header_cost: 2450,
                    memory_fill_ink: 800 / 8,
                    memory_copy_ink: 800 / 8,
                };
            }
            _ => panic!("no config exists for Stylus version {version}"),
        }

        config
    }

    /// Pushes the standard Stylus middleware stack onto a wasmer compiler config.
    /// Order must be consistent with the prover.
    #[cfg(feature = "native")]
    pub fn push_stylus_middlewares(&self, config: &mut dyn wasmer::sys::CompilerConfig) {
        let start = MiddlewareWrapper::new(StartMover::new(self.debug.debug_info));
        let meter = MiddlewareWrapper::new(Meter::new(&self.pricing));
        let dygas = MiddlewareWrapper::new(DynamicMeter::new(&self.pricing));
        let depth = MiddlewareWrapper::new(DepthChecker::new(self.bounds));
        let bound = MiddlewareWrapper::new(HeapBound::new(self.bounds));

        config.push_middleware(Arc::new(start));
        config.push_middleware(Arc::new(meter));
        config.push_middleware(Arc::new(dygas));
        config.push_middleware(Arc::new(depth));
        config.push_middleware(Arc::new(bound));
    }

    #[cfg(feature = "native")]
    fn engine_type(&self, target: Target, cranelift: bool) -> Engine {
        use wasmer::sys::EngineBuilder;

        let mut wasmer_config: Box<dyn wasmer::sys::CompilerConfig> = match cranelift {
            true => {
                let mut wasmer_config = Cranelift::new();
                wasmer_config.opt_level(CraneliftOptLevel::Speed);
                Box::new(wasmer_config)
            }
            false => Box::new(Singlepass::new()),
        };
        wasmer_config.canonicalize_nans(true);
        wasmer_config.enable_verifier();

        self.push_stylus_middlewares(wasmer_config.as_mut());

        if self.debug.count_ops {
            let counter = Counter::new();
            wasmer_config.push_middleware(Arc::new(MiddlewareWrapper::new(counter)));
        }

        EngineBuilder::new(wasmer_config)
            .set_target(Some(target))
            .into()
    }

    #[cfg(feature = "native")]
    // cranelift only matters for compilation and not usually needed
    pub fn engine(&self, target: Target) -> Engine {
        self.engine_type(target, true)
    }

    #[cfg(feature = "native")]
    pub fn store(&self, target: Target, cranelift: bool) -> Store {
        Store::new(self.engine_type(target, cranelift))
    }
}
