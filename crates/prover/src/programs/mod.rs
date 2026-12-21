// Copyright 2022-2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

use std::fmt::Debug;

use arbutil::{Bytes32, Color, evm::ARBOS_VERSION_STYLUS_CHARGING_FIXES, math::SaturatingSum};
use eyre::{Report, Result, WrapErr, bail, eyre};
use fnv::FnvHashMap as HashMap;
use wasmer_types::{
    FunctionIndex, GlobalIndex, GlobalInit, ImportIndex, LocalFunctionIndex, Pages, SignatureIndex,
    Type, entity::EntityRef,
};
use wasmparser::{Operator, ValType};
#[cfg(feature = "native")]
use {
    super::value,
    std::marker::PhantomData,
    wasmer::sys::{FunctionMiddleware, MiddlewareError, ModuleMiddleware},
    wasmer_types::{ExportIndex, GlobalType, MemoryIndex, ModuleInfo, Mutability},
};

use crate::{
    binary::{ExportKind, WasmBinary},
    machine::Module,
    memory_type::MemoryType,
    programs::config::CompileConfig,
    value::{FunctionType as ArbFunctionType, Value},
};

pub mod config;
pub mod counter;
pub mod depth;
pub mod dynamic;
pub mod heap;
pub mod memory;
pub mod meter;
pub mod prelude;
pub mod start;

pub const STYLUS_ENTRY_POINT: &str = "user_entrypoint";
pub const STYLUS_VERSION_DISABLE_MULTIVALUE: u16 = 3;
pub const DEFAULT_SINGLEPASS_OUTPUT_SIZE_LIMIT: usize = 10 * 1024 * 1024;
const MAX_WAVM_OPS: usize = 1 << 20;

pub trait ModuleMod {
    fn add_global(&mut self, name: &str, ty: Type, init: GlobalInit) -> Result<GlobalIndex>;
    fn get_global(&mut self, name: &str) -> Result<GlobalIndex>;
    fn get_signature(&self, sig: SignatureIndex) -> Result<ArbFunctionType>;
    fn get_function(&self, func: FunctionIndex) -> Result<ArbFunctionType>;
    fn all_functions(&self) -> Result<HashMap<FunctionIndex, ArbFunctionType>>;
    fn local_functions(&self) -> Result<HashMap<FunctionIndex, ArbFunctionType>>;
    fn all_signatures(&self) -> Result<HashMap<SignatureIndex, ArbFunctionType>>;
    fn get_import(&self, module: &str, name: &str) -> Result<ImportIndex>;
    /// Moves the start function, returning true if present.
    fn move_start_function(&mut self, name: &str) -> Result<bool>;
    /// Drops debug-only info like export names.
    fn drop_exports_and_names(&mut self, keep: &HashMap<&str, ExportKind>);
    fn memory_info(&self) -> Result<MemoryType>;
    fn set_memory_max(&mut self, max: Pages) -> Result<()>;
}

pub trait Middleware<M: ModuleMod> {
    type FM<'a>: FuncMiddleware<'a> + Debug;

    fn update_module(&self, module: &mut M) -> Result<()>; // not mutable due to wasmer
    fn instrument<'a>(&self, func_index: LocalFunctionIndex) -> Result<Self::FM<'a>>;
    fn name(&self) -> &'static str;
}

pub trait FuncMiddleware<'a> {
    /// Provide info on the function's locals. This is called before feed.
    fn locals_info(&mut self, _locals: &[ValType]) {}

    /// Processes the given operator.
    fn feed<O>(&mut self, op: Operator<'a>, out: &mut O) -> Result<()>
    where
        O: Extend<Operator<'a>>;

    /// The name of the middleware
    fn name(&self) -> &'static str;
}

#[derive(Debug)]
pub struct DefaultFuncMiddleware;

impl<'a> FuncMiddleware<'a> for DefaultFuncMiddleware {
    fn feed<O>(&mut self, op: Operator<'a>, out: &mut O) -> Result<()>
    where
        O: Extend<Operator<'a>>,
    {
        out.extend([op]);
        Ok(())
    }

    fn name(&self) -> &'static str {
        "default middleware"
    }
}

/// This wrapper exists to impl wasmer's `ModuleMiddleware` generically.
/// We can't use `T` directly since we don't define `ModuleMiddleware`,
/// and we need `M` to be part of the type.
#[cfg(feature = "native")]
#[derive(Debug)]
pub struct MiddlewareWrapper<T, M>(pub T, PhantomData<M>)
where
    T: Middleware<M> + Debug + Send + Sync,
    M: ModuleMod;

#[cfg(feature = "native")]
impl<T, M> MiddlewareWrapper<T, M>
where
    T: Middleware<M> + Debug + Send + Sync,
    M: ModuleMod,
{
    pub fn new(middleware: T) -> Self {
        Self(middleware, PhantomData)
    }
}

#[cfg(feature = "native")]
impl<T> ModuleMiddleware for MiddlewareWrapper<T, ModuleInfo>
where
    T: Middleware<ModuleInfo> + Debug + Send + Sync + 'static,
{
    fn transform_module_info(&self, module: &mut ModuleInfo) -> Result<(), MiddlewareError> {
        let error = |err| MiddlewareError::new(self.0.name().red(), format!("{err:?}"));
        self.0.update_module(module).map_err(error)
    }

    fn generate_function_middleware<'a>(
        &self,
        local_function_index: LocalFunctionIndex,
    ) -> Box<dyn FunctionMiddleware<'a> + 'a> {
        let worker = self.0.instrument(local_function_index).unwrap();
        Box::new(FuncMiddlewareWrapper(worker, PhantomData))
    }
}

/// This wrapper exists to impl wasmer's `FunctionMiddleware` generically.
/// The logic is analogous to that of `ModuleMiddleware`, except this time
/// we need a phantom marker to parameterize by `T`'s reference's lifetime.
#[cfg(feature = "native")]
#[derive(Debug)]
pub struct FuncMiddlewareWrapper<'a, T: 'a>(T, PhantomData<&'a T>)
where
    T: FuncMiddleware<'a> + Debug;

#[cfg(feature = "native")]
impl<'a, T> FunctionMiddleware<'a> for FuncMiddlewareWrapper<'a, T>
where
    T: FuncMiddleware<'a> + Debug,
{
    fn locals_info(&mut self, locals: &[ValType]) {
        self.0.locals_info(locals);
    }

    fn feed(
        &mut self,
        op: Operator<'a>,
        out: &mut wasmer::sys::MiddlewareReaderState<'a>,
    ) -> Result<(), MiddlewareError> {
        let name = self.0.name().red();
        let error = |err| MiddlewareError::new(name, format!("{err:?}"));
        self.0.feed(op, out).map_err(error)
    }
}

#[cfg(feature = "native")]
impl ModuleMod for ModuleInfo {
    fn add_global(&mut self, name: &str, ty: Type, init: GlobalInit) -> Result<GlobalIndex> {
        let global_type = GlobalType::new(ty, Mutability::Var);
        let name = name.to_owned();
        if self.exports.contains_key(&name) {
            bail!("wasm already contains {}", name.red())
        }
        let index = self.globals.push(global_type);
        self.exports.insert(name, ExportIndex::Global(index));
        self.global_initializers.push(init);
        Ok(index)
    }

    fn get_global(&mut self, name: &str) -> Result<GlobalIndex> {
        let Some(ExportIndex::Global(global)) = self.exports.get(name) else {
            bail!("missing global {}", name.red())
        };
        Ok(*global)
    }

    fn get_signature(&self, sig: SignatureIndex) -> Result<ArbFunctionType> {
        let error = Report::msg(format!("missing signature {}", sig.as_u32().red()));
        let ty = self.signatures.get(sig).cloned().ok_or(error)?;
        let ty = value::parser_func_type(ty);
        ty.try_into()
    }

    fn get_function(&self, func: FunctionIndex) -> Result<ArbFunctionType> {
        let index = func.as_u32();
        match self.functions.get(func) {
            Some(sig) => self.get_signature(*sig),
            None => match self.function_names.get(&func) {
                Some(name) => bail!("missing func {} @ index {}", name.red(), index.red()),
                None => bail!("missing func @ index {}", index.red()),
            },
        }
    }

    fn all_functions(&self) -> Result<HashMap<FunctionIndex, ArbFunctionType>> {
        let mut funcs = HashMap::default();
        for (func, sig) in &self.functions {
            let ty = self.get_signature(*sig)?;
            funcs.insert(func, ty);
        }
        Ok(funcs)
    }

    fn local_functions(&self) -> Result<HashMap<FunctionIndex, ArbFunctionType>> {
        let mut functions = HashMap::default();
        for (function, signature) in &self.functions {
            if self.local_func_index(function).is_some() {
                functions.insert(function, self.get_signature(*signature)?);
            }
        }
        Ok(functions)
    }

    fn all_signatures(&self) -> Result<HashMap<SignatureIndex, ArbFunctionType>> {
        let mut signatures = HashMap::default();
        for (index, _) in &self.signatures {
            let ty = self.get_signature(index)?;
            signatures.insert(index, ty);
        }
        Ok(signatures)
    }

    fn get_import(&self, module: &str, name: &str) -> Result<ImportIndex> {
        self.imports
            .iter()
            .find(|(k, _)| k.module == module && k.field == name)
            .map(|(_, v)| v.clone())
            .ok_or_else(|| eyre!("missing import {}", name.red()))
    }

    fn move_start_function(&mut self, name: &str) -> Result<bool> {
        if let Some(prior) = self.exports.get(name) {
            bail!("function {} already exists @ index {:?}", name.red(), prior)
        }

        let start = self.start_function.take();
        if let Some(start) = start {
            let export = ExportIndex::Function(start);
            self.exports.insert(name.to_owned(), export);
            self.function_names.insert(start, name.to_owned());
        }
        Ok(start.is_some())
    }

    fn drop_exports_and_names(&mut self, keep: &HashMap<&str, ExportKind>) {
        self.exports.retain(|name, export| {
            keep.get(name.as_str())
                .is_some_and(|x| *x == (*export).into())
        });
        self.function_names.clear();
    }

    fn memory_info(&self) -> Result<MemoryType> {
        if self.memories.is_empty() {
            bail!("missing memory export with name {}", "memory".red());
        }
        if self.memories.len() > 1 {
            bail!("only one memory is allowed");
        }
        if self.exports.get("memory") != Some(&ExportIndex::Memory(MemoryIndex::from_u32(0))) {
            bail!("missing memory with export name {}", "memory".red());
        }
        Ok(self.memories.last().unwrap().into())
    }

    fn set_memory_max(&mut self, max: Pages) -> Result<()> {
        let idx = MemoryIndex::from_u32(0);
        let mem = self
            .memories
            .get_mut(idx)
            .ok_or_else(|| eyre!("missing memory"))?;
        mem.maximum = Some(match mem.maximum {
            Some(existing) => existing.min(max),
            None => max,
        });
        Ok(())
    }
}

impl ModuleMod for WasmBinary<'_> {
    fn add_global(&mut self, name: &str, _ty: Type, init: GlobalInit) -> Result<GlobalIndex> {
        let global = match init {
            GlobalInit::I32Const(x) => Value::I32(x as u32),
            GlobalInit::I64Const(x) => Value::I64(x as u64),
            GlobalInit::F32Const(x) => Value::F32(x),
            GlobalInit::F64Const(x) => Value::F64(x),
            ty => bail!("cannot add global of type {:?}", ty),
        };
        if self.exports.contains_key(name) {
            bail!("wasm already contains {}", name.red())
        }
        let name = name.to_owned();
        let index = self.globals.len() as u32;
        self.exports.insert(name, (index, ExportKind::Global));
        self.globals.push(global);
        Ok(GlobalIndex::from_u32(index))
    }

    fn get_global(&mut self, name: &str) -> Result<GlobalIndex> {
        let Some((global, ExportKind::Global)) = self.exports.get(name) else {
            bail!("missing global {}", name.red())
        };
        Ok(GlobalIndex::from_u32(*global))
    }

    fn get_signature(&self, sig: SignatureIndex) -> Result<ArbFunctionType> {
        let index = sig.as_u32() as usize;
        let error = Report::msg(format!("missing signature {}", index.red()));
        self.types.get(index).cloned().ok_or(error)
    }

    fn get_function(&self, func: FunctionIndex) -> Result<ArbFunctionType> {
        let mut index = func.as_u32() as usize;

        let sig = if index < self.imports.len() {
            self.imports.get(index).map(|x| &x.offset)
        } else {
            index -= self.imports.len();
            self.functions.get(index)
        };

        let func = func.as_u32();
        match sig {
            Some(sig) => self.get_signature(SignatureIndex::from_u32(*sig)),
            None => match self.names.functions.get(&func) {
                Some(name) => bail!("missing func {} @ index {}", name.red(), func.red()),
                None => bail!("missing func @ index {}", func.red()),
            },
        }
    }

    fn all_functions(&self) -> Result<HashMap<FunctionIndex, ArbFunctionType>> {
        let mut funcs = HashMap::default();
        let mut index = 0;
        for import in &self.imports {
            let ty = self.get_signature(SignatureIndex::from_u32(import.offset))?;
            funcs.insert(FunctionIndex::new(index), ty);
            index += 1;
        }
        for sig in &self.functions {
            let ty = self.get_signature(SignatureIndex::from_u32(*sig))?;
            funcs.insert(FunctionIndex::new(index), ty);
            index += 1;
        }
        Ok(funcs)
    }

    fn local_functions(&self) -> Result<HashMap<FunctionIndex, ArbFunctionType>> {
        let mut functions = HashMap::default();
        for (offset, signature) in self.functions.iter().enumerate() {
            let function_type = self.get_signature(SignatureIndex::from_u32(*signature))?;
            functions.insert(
                FunctionIndex::new(self.imports.len() + offset),
                function_type,
            );
        }
        Ok(functions)
    }

    fn all_signatures(&self) -> Result<HashMap<SignatureIndex, ArbFunctionType>> {
        let mut signatures = HashMap::default();
        for (index, ty) in self.types.iter().enumerate() {
            let sig = SignatureIndex::new(index);
            signatures.insert(sig, ty.clone());
        }
        Ok(signatures)
    }

    fn get_import(&self, module: &str, name: &str) -> Result<ImportIndex> {
        self.imports
            .iter()
            .position(|x| x.module == module && x.name == name)
            .map(|x| ImportIndex::Function(FunctionIndex::from_u32(x as u32)))
            .ok_or_else(|| eyre!("missing import {}", name.red()))
    }

    fn move_start_function(&mut self, name: &str) -> Result<bool> {
        if let Some(prior) = self.exports.get(name) {
            bail!("function {} already exists @ index {:?}", name.red(), prior)
        }

        let start = self.start.take();
        if let Some(start) = start {
            let name = name.to_owned();
            self.exports.insert(name.clone(), (start, ExportKind::Func));
            self.names.functions.insert(start, name);
        }
        Ok(start.is_some())
    }

    fn drop_exports_and_names(&mut self, keep: &HashMap<&str, ExportKind>) {
        self.exports
            .retain(|name, ty| keep.get(name.as_str()).is_some_and(|x| *x == ty.1));
        self.names.functions.clear();
    }

    fn memory_info(&self) -> Result<MemoryType> {
        if self.memories.is_empty() {
            bail!("missing memory export with name {}", "memory".red());
        }
        if self.memories.len() > 1 {
            bail!("only one memory is allowed");
        }
        if self.exports.get("memory") != Some(&(0, ExportKind::Memory)) {
            bail!("missing memory with export name {}", "memory".red());
        }
        self.memories.last().unwrap().try_into()
    }

    fn set_memory_max(&mut self, max: Pages) -> Result<()> {
        let max = max.0 as u64;
        let mem = self
            .memories
            .first_mut()
            .ok_or_else(|| eyre!("missing memory"))?;
        mem.maximum = Some(match mem.maximum {
            Some(existing) => existing.min(max),
            None => max,
        });
        Ok(())
    }
}

/// Information about an activated program.
#[derive(Clone, Copy, Debug)]
#[repr(C)]
pub struct StylusData {
    /// Global index for the amount of ink left.
    pub ink_left: u32,
    /// Global index for whether the program is out of ink.
    pub ink_status: u32,
    /// Global index for the amount of stack space remaining.
    pub depth_left: u32,
    /// Cost paid to invoke the program. See `programs.go` for the translation to gas.
    pub init_cost: u16,
    /// Cost paid to invoke the program when stored in the init cache.
    pub cached_init_cost: u16,
    /// Canonical estimate of the asm length in bytes.
    pub asm_estimate: u32,
    /// Initial memory size in pages.
    pub footprint: u16,
    /// Entrypoint offset.
    pub user_main: u32,
}

impl StylusData {
    pub fn global_offsets(&self) -> (u64, u64, u64) {
        (
            self.ink_left as u64,
            self.ink_status as u64,
            self.depth_left as u64,
        )
    }
}

impl Module {
    pub fn activate(
        wasm: &[u8],
        codehash: &Bytes32,
        stylus_version: u16,
        // The current ArbOS version when activating a new contract, or zero when recompiling an
        // already-active contract (in which case the original activation version is unknown).
        // May be used to determine activation gas cost or to decide whether activation succeeds,
        // but must NOT affect the compilation result (otherwise recompilation would differ).
        arbos_version_for_activation: u64,
        page_limit: u16,
        debug: bool,
        gas: &mut u64,
    ) -> Result<(Self, StylusData)> {
        Self::activate_with_op_limit(
            wasm,
            codehash,
            stylus_version,
            arbos_version_for_activation,
            page_limit,
            debug,
            gas,
            MAX_WAVM_OPS,
        )
    }

    #[allow(clippy::too_many_arguments)]
    fn activate_with_op_limit(
        wasm: &[u8],
        codehash: &Bytes32,
        stylus_version: u16,
        arbos_version_for_activation: u64,
        page_limit: u16,
        debug: bool,
        gas: &mut u64,
        op_limit: usize,
    ) -> Result<(Self, StylusData)> {
        let compile = CompileConfig::version(stylus_version, debug);
        let (bin, stylus_data) = WasmBinary::parse_user(
            wasm,
            stylus_version,
            arbos_version_for_activation,
            page_limit,
            &compile,
            codehash,
        )
        .wrap_err("failed to parse wasm")?;

        if arbos_version_for_activation > 0 {
            // converts a number of microseconds to gas
            // TODO: collapse to a single value after finalizing factors
            let us_to_gas = |us: u64| {
                let fudge = 2;
                let sync_rate = 1_000_000 / 2;
                let speed = 7_000_000;
                us.saturating_mul(fudge * speed) / sync_rate
            };

            macro_rules! pay {
                ($us:expr_2021) => {
                    let amount = us_to_gas($us);
                    if *gas < amount {
                        *gas = 0;
                        bail!("out of gas");
                    }
                    *gas -= amount;
                };
            }

            // pay for wasm
            if arbos_version_for_activation >= ARBOS_VERSION_STYLUS_CHARGING_FIXES {
                let wasm_len = wasm.len() as u64;
                pay!(wasm_len.saturating_mul(31_733) / 100_000);
            }

            // pay for funcs
            let funcs = bin.functions.len() as u64;
            pay!(funcs.saturating_mul(17_263) / 100_000);

            // pay for data
            let data = bin.datas.iter().map(|x| x.data.len()).saturating_sum() as u64;
            pay!(data.saturating_mul(17_376) / 100_000);

            // pay for elements
            let elems = bin.elements.iter().map(|x| x.range.len()).saturating_sum() as u64;
            pay!(elems.saturating_mul(17_376) / 100_000);

            // pay for memory
            let mem = bin.memories.first().map(|x| x.initial).unwrap_or_default();
            pay!(mem.saturating_mul(2217));

            // pay for code
            let code = bin.codes.iter().map(|x| x.expr.len()).saturating_sum() as u64;
            pay!(code.saturating_mul(535) / 1_000);
        }

        let module = Self::from_user_binary(
            &bin,
            compile.debug.debug_funcs,
            Some(stylus_data),
            compile.version,
            op_limit,
        )
        .wrap_err("failed to build user module")?;

        Ok((module, stylus_data))
    }
}

#[cfg(test)]
mod test {
    use std::path::Path;

    use super::*;
    use crate::binary;

    // Parse at the threshold version so multi-value is rejected by the validator.
    fn parse_at_threshold(wat: &str) -> Result<WasmBinary<'static>> {
        let wasm: &'static [u8] = Box::leak(wat::parse_str(wat).unwrap().into_boxed_slice());
        binary::parse_with_stylus_version(
            wasm,
            Path::new("test"),
            STYLUS_VERSION_DISABLE_MULTIVALUE,
        )
    }

    #[test]
    fn test_no_multi_value() {
        // Single-value wasm is accepted at and above the threshold.
        assert!(
            parse_at_threshold(
                r#"(module
                (func (param i32) (result i32)
                    local.get 0
                )
            )"#,
            )
            .is_ok()
        );
    }

    #[test]
    fn test_reject_multi_value_function() {
        // Function type with two return values.
        assert!(
            parse_at_threshold(
                r#"(module
                (func (result i32 i32)
                    i32.const 1
                    i32.const 2
                )
            )"#,
            )
            .is_err()
        );
    }

    #[test]
    fn test_reject_multi_value_block() {
        // (block (param i32) (result i32)) — BlockType::FuncType, rejected even with 1 result.
        // Single-value equivalent: (block (result i32) local.get 0)
        assert!(
            parse_at_threshold(
                r#"(module
                (func (param i32) (result i32)
                    local.get 0
                    (block (param i32) (result i32))
                )
            )"#,
            )
            .is_err()
        );
    }

    #[test]
    fn test_reject_multi_value_loop() {
        // (loop (param i32) (result i32)) — BlockType::FuncType, rejected even with 1 result.
        // Single-value equivalent: (loop  local.get 0  ...)  with value produced inside.
        assert!(
            parse_at_threshold(
                r#"(module
                (func (param i32) (result i32)
                    local.get 0
                    (loop (param i32) (result i32))
                )
            )"#,
            )
            .is_err()
        );
    }

    #[test]
    fn test_reject_multi_value_if() {
        // (if (param i32) (result i32)) — BlockType::FuncType, rejected even with 1 result.
        // Single-value equivalent: (if (result i32) (then local.get 0) (else i32.const 0))
        assert!(
            parse_at_threshold(
                r#"(module
                (func (param i32 i32) (result i32)
                    local.get 0
                    local.get 1
                    (if (param i32) (result i32)
                        (then)
                        (else)
                    )
                )
            )"#,
            )
            .is_err()
        );
    }

    #[test]
    fn test_multi_value_gate() {
        // Multi-value wasm is allowed for Stylus V1/V2 and rejected from V3 onward.
        // During recompilation Go passes the stored per-contract version, so a V2 contract
        // recompiled after the V3 upgrade still arrives here as stylus_version=2.
        let wasm = wasmer::wat2wasm(
            r#"(module
            (memory (export "memory") 1 1)
            (func (result i32 i32) i32.const 1 i32.const 2)
            (func (export "user_entrypoint") (param i32) (result i32) i32.const 0)
        )"#
            .as_bytes(),
        )
        .unwrap();
        for (version, allowed) in [(1, true), (2, true), (3, false), (4, false)] {
            let result = binary::parse_with_stylus_version(&wasm, Path::new("test"), version);
            assert_eq!(result.is_ok(), allowed, "stylus_version={version}");
        }
    }

    #[test]
    fn test_wavm_op_limit_rejects_larger_modules() {
        let wasm = wat::parse_str(
            r#"(module
            (memory (export "memory") 1 1)
            (func (export "user_entrypoint") (param i32) (result i32) i32.const 0)
        )"#,
        )
        .unwrap();
        let activate = |op_limit| {
            let mut gas = u64::MAX;
            Module::activate_with_op_limit(
                &wasm,
                &Bytes32::default(),
                STYLUS_VERSION_DISABLE_MULTIVALUE,
                0,
                128,
                false,
                &mut gas,
                op_limit,
            )
        };
        let err = activate(1).expect_err("one opcode is below any real module");
        assert!(
            format!("{err:?}").contains("too many wavm opcodes"),
            "{err:?}"
        );
        activate(MAX_WAVM_OPS).expect("small module fits the real limit");
    }

    #[test]
    fn test_activate_enforces_max_wavm_ops() {
        let activate = |functions: usize| {
            let function = format!("(func {})", "loop end ".repeat(2400));
            let wasm = wat::parse_str(format!(
                r#"(module
                (memory (export "memory") 1 1)
                {}
                (func (export "user_entrypoint") (param i32) (result i32) i32.const 0)
            )"#,
                function.repeat(functions)
            ))
            .unwrap();
            let mut gas = u64::MAX;
            Module::activate(
                &wasm,
                &Bytes32::default(),
                STYLUS_VERSION_DISABLE_MULTIVALUE,
                0,
                128,
                false,
                &mut gas,
            )
        };
        activate(16).expect("about 920k wavm opcodes fit the limit");
        let err = activate(20).expect_err("about 1.15M wavm opcodes exceed the limit");
        assert!(
            format!("{err:?}").contains("too many wavm opcodes"),
            "{err:?}"
        );
    }
}
