// Copyright 2022-2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

#![cfg(test)]

use eyre::{Result, bail};
use wasmer::{Instance, Module, Store, Value, imports};

#[test]
fn test_crate() -> Result<()> {
    // Adapted from https://docs.rs/wasmer/3.1.0/wasmer/index.html

    let source = std::fs::read("programs/pure/main.wat")?;

    let mut store = Store::default();
    let module = Module::new(&store, source)?;
    let imports = imports! {};
    let instance = Instance::new(&mut store, &module, &imports)?;

    let add_one = instance.exports.get_function("add_one")?;
    let result = add_one.call(&mut store, &[Value::I32(42)])?;
    assert_eq!(result[0], Value::I32(43));
    Ok(())
}

/// Loads soft-float.wasm into a plain Wasmer store (no NaN canonicalization),
/// mirroring how WAVM calls into the soft-float library via cross-module calls.
fn load_soft_float() -> Result<(Store, Instance)> {
    let wasm = std::fs::read("../../target/machines/latest/soft-float.wasm")?;
    let mut store = Store::default();
    let module = Module::new(&store, &wasm)?;
    let instance = Instance::new(&mut store, &module, &imports! {})?;
    Ok((store, instance))
}

/// Creates a Wasmer store on the very engine the binary runs on, so nothing
/// here is compiled under a configuration the real thing does not use.
fn make_jit_store() -> Store {
    Store::new(crate::machine::make_cranelift_engine())
}

/// Compiles a tiny WASM module in the JIT store that wraps the given float binary
/// operation. Arguments and return value are passed as reinterpreted integers so
/// the caller can inspect raw NaN bit patterns.
fn jit_float_binop(op: &str) -> Result<(Store, Instance)> {
    let wat = format!(
        r#"(module
               (func (export "op") (param i32 i32) (result i32)
                   (f32.reinterpret_i32 (local.get 0))
                   (f32.reinterpret_i32 (local.get 1))
                   ({op})
                   (i32.reinterpret_f32)))"#
    );
    let wasm = wasmer::wat2wasm(wat.as_bytes())?.to_vec();
    let mut store = make_jit_store();
    let module = Module::new(&store, &wasm)?;
    let instance = Instance::new(&mut store, &module, &imports! {})?;
    Ok((store, instance))
}

fn jit_float64_binop(op: &str) -> Result<(Store, Instance)> {
    let wat = format!(
        r#"(module
               (func (export "op") (param i64 i64) (result i64)
                   (f64.reinterpret_i64 (local.get 0))
                   (f64.reinterpret_i64 (local.get 1))
                   ({op})
                   (i64.reinterpret_f64)))"#
    );
    let wasm = wasmer::wat2wasm(wat.as_bytes())?.to_vec();
    let mut store = make_jit_store();
    let module = Module::new(&store, &wasm)?;
    let instance = Instance::new(&mut store, &module, &imports! {})?;
    Ok((store, instance))
}

fn call_i32_binop(
    store: &mut Store,
    instance: &Instance,
    fname: &str,
    a: u32,
    b: u32,
) -> Result<u32> {
    let f = instance.exports.get_function(fname)?;
    let res = f.call(store, &[Value::I32(a as i32), Value::I32(b as i32)])?;
    match res[0] {
        Value::I32(x) => Ok(x as u32),
        _ => bail!("expected i32 result"),
    }
}

fn jit_float_unop(op: &str) -> Result<(Store, Instance)> {
    let wat = format!(
        r#"(module
               (func (export "op") (param i32) (result i32)
                   (f32.reinterpret_i32 (local.get 0))
                   ({op})
                   (i32.reinterpret_f32)))"#
    );
    let wasm = wasmer::wat2wasm(wat.as_bytes())?.to_vec();
    let mut store = make_jit_store();
    let module = Module::new(&store, &wasm)?;
    let instance = Instance::new(&mut store, &module, &imports! {})?;
    Ok((store, instance))
}

fn jit_float64_unop(op: &str) -> Result<(Store, Instance)> {
    let wat = format!(
        r#"(module
               (func (export "op") (param i64) (result i64)
                   (f64.reinterpret_i64 (local.get 0))
                   ({op})
                   (i64.reinterpret_f64)))"#
    );
    let wasm = wasmer::wat2wasm(wat.as_bytes())?.to_vec();
    let mut store = make_jit_store();
    let module = Module::new(&store, &wasm)?;
    let instance = Instance::new(&mut store, &module, &imports! {})?;
    Ok((store, instance))
}

fn call_i32_unop(store: &mut Store, instance: &Instance, fname: &str, a: u32) -> Result<u32> {
    let f = instance.exports.get_function(fname)?;
    let res = f.call(store, &[Value::I32(a as i32)])?;
    match res[0] {
        Value::I32(x) => Ok(x as u32),
        _ => bail!("expected i32 result"),
    }
}

fn call_i64_unop(store: &mut Store, instance: &Instance, fname: &str, a: u64) -> Result<u64> {
    let f = instance.exports.get_function(fname)?;
    let res = f.call(store, &[Value::I64(a as i64)])?;
    match res[0] {
        Value::I64(x) => Ok(x as u64),
        _ => bail!("expected i64 result"),
    }
}

fn jit_f32_from_f64_unop(op: &str) -> Result<(Store, Instance)> {
    let wat = format!(
        r#"(module
               (func (export "op") (param i64) (result i32)
                   (f64.reinterpret_i64 (local.get 0))
                   ({op})
                   (i32.reinterpret_f32)))"#
    );
    let wasm = wasmer::wat2wasm(wat.as_bytes())?.to_vec();
    let mut store = make_jit_store();
    let module = Module::new(&store, &wasm)?;
    let instance = Instance::new(&mut store, &module, &imports! {})?;
    Ok((store, instance))
}

fn jit_f64_from_f32_unop(op: &str) -> Result<(Store, Instance)> {
    let wat = format!(
        r#"(module
               (func (export "op") (param i32) (result i64)
                   (f32.reinterpret_i32 (local.get 0))
                   ({op})
                   (i64.reinterpret_f64)))"#
    );
    let wasm = wasmer::wat2wasm(wat.as_bytes())?.to_vec();
    let mut store = make_jit_store();
    let module = Module::new(&store, &wasm)?;
    let instance = Instance::new(&mut store, &module, &imports! {})?;
    Ok((store, instance))
}

fn call_i32_from_i64(store: &mut Store, instance: &Instance, fname: &str, a: u64) -> Result<u32> {
    let f = instance.exports.get_function(fname)?;
    let res = f.call(store, &[Value::I64(a as i64)])?;
    match res[0] {
        Value::I32(x) => Ok(x as u32),
        _ => bail!("expected i32 result"),
    }
}

fn call_i64_from_i32(store: &mut Store, instance: &Instance, fname: &str, a: u32) -> Result<u64> {
    let f = instance.exports.get_function(fname)?;
    let res = f.call(store, &[Value::I32(a as i32)])?;
    match res[0] {
        Value::I64(x) => Ok(x as u64),
        _ => bail!("expected i64 result"),
    }
}

fn call_i64_binop(
    store: &mut Store,
    instance: &Instance,
    fname: &str,
    a: u64,
    b: u64,
) -> Result<u64> {
    let f = instance.exports.get_function(fname)?;
    let res = f.call(store, &[Value::I64(a as i64), Value::I64(b as i64)])?;
    match res[0] {
        Value::I64(x) => Ok(x as u64),
        _ => bail!("expected i64 result"),
    }
}

/// Both soft-float (WAVM) and JIT must return the canonical quiet NaN (0x7FC00000)
/// from f32.min when either operand is a NaN.
#[test]
fn test_f32_min_nan_canonicalization() -> Result<()> {
    // 0x7F800001: signaling NaN (sNaN) — exponent=0xFF, mantissa=1, sign=0
    let snan: u32 = 0x7F800001;
    let one: u32 = 0x3F800000; // 1.0
    let canonical_nan: u32 = 0x7FC00000;

    let (mut sf_store, sf) = load_soft_float()?;
    let soft_bits = call_i32_binop(&mut sf_store, &sf, "wavm__f32_min", snan, one)?;

    let (mut jit_store, jit) = jit_float_binop("f32.min")?;
    let jit_bits = call_i32_binop(&mut jit_store, &jit, "op", snan, one)?;

    assert_eq!(
        jit_bits, canonical_nan,
        "JIT f32.min should return canonical NaN"
    );
    assert_eq!(
        soft_bits, canonical_nan,
        "soft-float f32.min with sNaN operand: got 0x{soft_bits:08x}, want canonical NaN 0x{canonical_nan:08x}"
    );
    Ok(())
}

/// Both soft-float (WAVM) and JIT must return the canonical quiet NaN (0x7FC00000)
/// from f32.max when either operand is a NaN.
#[test]
fn test_f32_max_nan_canonicalization() -> Result<()> {
    let snan: u32 = 0x7F800001;
    let one: u32 = 0x3F800000;
    let canonical_nan: u32 = 0x7FC00000;

    let (mut sf_store, sf) = load_soft_float()?;
    let soft_bits = call_i32_binop(&mut sf_store, &sf, "wavm__f32_max", snan, one)?;

    let (mut jit_store, jit) = jit_float_binop("f32.max")?;
    let jit_bits = call_i32_binop(&mut jit_store, &jit, "op", snan, one)?;

    assert_eq!(
        jit_bits, canonical_nan,
        "JIT f32.max should return canonical NaN"
    );
    assert_eq!(
        soft_bits, canonical_nan,
        "soft-float f32.max with sNaN operand: got 0x{soft_bits:08x}, want canonical NaN 0x{canonical_nan:08x}"
    );
    Ok(())
}

/// Both soft-float (WAVM) and JIT must return the canonical quiet NaN (0x7FF8000000000000)
/// from f64.min when either operand is a NaN.
#[test]
fn test_f64_min_nan_canonicalization() -> Result<()> {
    // 0x7FF0000000000001: signaling NaN for f64
    let snan: u64 = 0x7FF0000000000001;
    let one: u64 = 0x3FF0000000000000; // 1.0
    let canonical_nan: u64 = 0x7FF8000000000000;

    let (mut sf_store, sf) = load_soft_float()?;
    let soft_bits = call_i64_binop(&mut sf_store, &sf, "wavm__f64_min", snan, one)?;

    let (mut jit_store, jit) = jit_float64_binop("f64.min")?;
    let jit_bits = call_i64_binop(&mut jit_store, &jit, "op", snan, one)?;

    assert_eq!(
        jit_bits, canonical_nan,
        "JIT f64.min should return canonical NaN"
    );
    assert_eq!(
        soft_bits, canonical_nan,
        "soft-float f64.min with sNaN operand: got 0x{soft_bits:016x}, want canonical NaN 0x{canonical_nan:016x}"
    );
    Ok(())
}

/// Both soft-float (WAVM) and JIT must return the canonical quiet NaN (0x7FF8000000000000)
/// from f64.max when either operand is a NaN.
#[test]
fn test_f64_max_nan_canonicalization() -> Result<()> {
    let snan: u64 = 0x7FF0000000000001;
    let one: u64 = 0x3FF0000000000000;
    let canonical_nan: u64 = 0x7FF8000000000000;

    let (mut sf_store, sf) = load_soft_float()?;
    let soft_bits = call_i64_binop(&mut sf_store, &sf, "wavm__f64_max", snan, one)?;

    let (mut jit_store, jit) = jit_float64_binop("f64.max")?;
    let jit_bits = call_i64_binop(&mut jit_store, &jit, "op", snan, one)?;

    assert_eq!(
        jit_bits, canonical_nan,
        "JIT f64.max should return canonical NaN"
    );
    assert_eq!(
        soft_bits, canonical_nan,
        "soft-float f64.max with sNaN operand: got 0x{soft_bits:016x}, want canonical NaN 0x{canonical_nan:016x}"
    );
    Ok(())
}

/// Both soft-float (WAVM) and JIT must return the canonical quiet NaN (0x7FC00000)
/// from f32 operations that generate NaN from scratch (e.g. +∞ + -∞).
#[test]
fn test_f32_add_generated_nan_canonicalization() -> Result<()> {
    let pos_inf: u32 = 0x7F800000; // +∞
    let neg_inf: u32 = 0xFF800000; // -∞
    let canonical_nan: u32 = 0x7FC00000;

    let (mut sf_store, sf) = load_soft_float()?;
    let soft_bits = call_i32_binop(&mut sf_store, &sf, "wavm__f32_add", pos_inf, neg_inf)?;

    let (mut jit_store, jit) = jit_float_binop("f32.add")?;
    let jit_bits = call_i32_binop(&mut jit_store, &jit, "op", pos_inf, neg_inf)?;

    assert_eq!(
        jit_bits, canonical_nan,
        "JIT f32.add(+∞, -∞) should return canonical NaN"
    );
    assert_eq!(
        soft_bits, canonical_nan,
        "soft-float f32.add(+∞, -∞): got 0x{soft_bits:08x}, want canonical NaN 0x{canonical_nan:08x}"
    );
    Ok(())
}

/// Both soft-float (WAVM) and JIT must return the canonical f32 NaN (0x7FC00000)
/// when demoting a NaN f64 to f32.
#[test]
fn test_f32_demote_f64_nan_canonicalization() -> Result<()> {
    let snan_f64: u64 = 0x7FF0000000000001; // sNaN: exponent=0x7FF, mantissa=1
    let canonical_nan_f32: u32 = 0x7FC00000;

    let (mut sf_store, sf) = load_soft_float()?;
    let soft_bits = call_i32_from_i64(&mut sf_store, &sf, "wavm__f32_demote_f64", snan_f64)?;

    let (mut jit_store, jit) = jit_f32_from_f64_unop("f32.demote_f64")?;
    let jit_bits = call_i32_from_i64(&mut jit_store, &jit, "op", snan_f64)?;

    assert_eq!(
        jit_bits, canonical_nan_f32,
        "JIT f32.demote_f64 should return canonical f32 NaN"
    );
    assert_eq!(
        soft_bits, canonical_nan_f32,
        "soft-float f32.demote_f64: got 0x{soft_bits:08x}, want canonical f32 NaN 0x{canonical_nan_f32:08x}"
    );
    Ok(())
}

/// Both soft-float (WAVM) and JIT must return the canonical f64 NaN (0x7FF8000000000000)
/// when promoting a NaN f32 to f64.
#[test]
fn test_f64_promote_f32_nan_canonicalization() -> Result<()> {
    let snan_f32: u32 = 0x7F800001;
    let canonical_nan_f64: u64 = 0x7FF8000000000000;

    let (mut sf_store, sf) = load_soft_float()?;
    let soft_bits = call_i64_from_i32(&mut sf_store, &sf, "wavm__f64_promote_f32", snan_f32)?;

    let (mut jit_store, jit) = jit_f64_from_f32_unop("f64.promote_f32")?;
    let jit_bits = call_i64_from_i32(&mut jit_store, &jit, "op", snan_f32)?;

    assert_eq!(
        jit_bits, canonical_nan_f64,
        "JIT f64.promote_f32 should return canonical f64 NaN"
    );
    assert_eq!(
        soft_bits, canonical_nan_f64,
        "soft-float f64.promote_f32: got 0x{soft_bits:016x}, want canonical f64 NaN 0x{canonical_nan_f64:016x}"
    );
    Ok(())
}

/// Both soft-float (WAVM) and JIT must return the canonical quiet NaN (0x7FF8000000000000)
/// from f64 operations that generate NaN from scratch (e.g. +∞ + -∞).
#[test]
fn test_f64_add_generated_nan_canonicalization() -> Result<()> {
    let pos_inf: u64 = 0x7FF0000000000000; // +∞
    let neg_inf: u64 = 0xFFF0000000000000; // -∞
    let canonical_nan: u64 = 0x7FF8000000000000;

    let (mut sf_store, sf) = load_soft_float()?;
    let soft_bits = call_i64_binop(&mut sf_store, &sf, "wavm__f64_add", pos_inf, neg_inf)?;

    let (mut jit_store, jit) = jit_float64_binop("f64.add")?;
    let jit_bits = call_i64_binop(&mut jit_store, &jit, "op", pos_inf, neg_inf)?;

    assert_eq!(
        jit_bits, canonical_nan,
        "JIT f64.add(+∞, -∞) should return canonical NaN"
    );
    assert_eq!(
        soft_bits, canonical_nan,
        "soft-float f64.add(+∞, -∞): got 0x{soft_bits:016x}, want canonical NaN 0x{canonical_nan:016x}"
    );
    Ok(())
}

/// Both soft-float (WAVM) and JIT must return the canonical quiet NaN (0x7FC00000)
/// from f32 unary operations (ceil, floor, trunc, nearest, sqrt) when the operand is a NaN.
#[test]
fn test_f32_unary_nan_canonicalization() -> Result<()> {
    let snan: u32 = 0x7F800001;
    let canonical_nan: u32 = 0x7FC00000;

    for (jit_op, sf_name) in &[
        ("f32.ceil", "wavm__f32_ceil"),
        ("f32.floor", "wavm__f32_floor"),
        ("f32.trunc", "wavm__f32_trunc"),
        ("f32.nearest", "wavm__f32_nearest"),
        ("f32.sqrt", "wavm__f32_sqrt"),
    ] {
        let (mut sf_store, sf) = load_soft_float()?;
        let soft_bits = call_i32_unop(&mut sf_store, &sf, sf_name, snan)?;
        let (mut jit_store, jit) = jit_float_unop(jit_op)?;
        let jit_bits = call_i32_unop(&mut jit_store, &jit, "op", snan)?;
        assert_eq!(
            jit_bits, canonical_nan,
            "JIT {jit_op}(sNaN) should return canonical NaN"
        );
        assert_eq!(
            soft_bits, canonical_nan,
            "soft-float {sf_name}(sNaN): got 0x{soft_bits:08x}, want 0x{canonical_nan:08x}"
        );
    }
    Ok(())
}

/// Both soft-float (WAVM) and JIT must return the canonical quiet NaN (0x7FC00000)
/// from f32 binary operations (sub, mul, div) when one operand is a NaN.
#[test]
fn test_f32_binary_nan_canonicalization() -> Result<()> {
    let snan: u32 = 0x7F800001;
    let one: u32 = 0x3F800000;
    let canonical_nan: u32 = 0x7FC00000;

    for (jit_op, sf_name) in &[
        ("f32.sub", "wavm__f32_sub"),
        ("f32.mul", "wavm__f32_mul"),
        ("f32.div", "wavm__f32_div"),
    ] {
        let (mut sf_store, sf) = load_soft_float()?;
        let soft_bits = call_i32_binop(&mut sf_store, &sf, sf_name, snan, one)?;
        let (mut jit_store, jit) = jit_float_binop(jit_op)?;
        let jit_bits = call_i32_binop(&mut jit_store, &jit, "op", snan, one)?;
        assert_eq!(
            jit_bits, canonical_nan,
            "JIT {jit_op}(sNaN, 1.0) should return canonical NaN"
        );
        assert_eq!(
            soft_bits, canonical_nan,
            "soft-float {sf_name}(sNaN, 1.0): got 0x{soft_bits:08x}, want 0x{canonical_nan:08x}"
        );
    }
    Ok(())
}

/// Both soft-float (WAVM) and JIT must return the canonical quiet NaN (0x7FF8000000000000)
/// from f64 unary operations (ceil, floor, trunc, nearest, sqrt) when the operand is a NaN.
#[test]
fn test_f64_unary_nan_canonicalization() -> Result<()> {
    let snan: u64 = 0x7FF0000000000001;
    let canonical_nan: u64 = 0x7FF8000000000000;

    for (jit_op, sf_name) in &[
        ("f64.ceil", "wavm__f64_ceil"),
        ("f64.floor", "wavm__f64_floor"),
        ("f64.trunc", "wavm__f64_trunc"),
        ("f64.nearest", "wavm__f64_nearest"),
        ("f64.sqrt", "wavm__f64_sqrt"),
    ] {
        let (mut sf_store, sf) = load_soft_float()?;
        let soft_bits = call_i64_unop(&mut sf_store, &sf, sf_name, snan)?;
        let (mut jit_store, jit) = jit_float64_unop(jit_op)?;
        let jit_bits = call_i64_unop(&mut jit_store, &jit, "op", snan)?;
        assert_eq!(
            jit_bits, canonical_nan,
            "JIT {jit_op}(sNaN) should return canonical NaN"
        );
        assert_eq!(
            soft_bits, canonical_nan,
            "soft-float {sf_name}(sNaN): got 0x{soft_bits:016x}, want 0x{canonical_nan:016x}"
        );
    }
    Ok(())
}

/// Both soft-float (WAVM) and JIT must return the canonical quiet NaN (0x7FF8000000000000)
/// from f64 binary operations (sub, mul, div) when one operand is a NaN.
#[test]
fn test_f64_binary_nan_canonicalization() -> Result<()> {
    let snan: u64 = 0x7FF0000000000001;
    let one: u64 = 0x3FF0000000000000;
    let canonical_nan: u64 = 0x7FF8000000000000;

    for (jit_op, sf_name) in &[
        ("f64.sub", "wavm__f64_sub"),
        ("f64.mul", "wavm__f64_mul"),
        ("f64.div", "wavm__f64_div"),
    ] {
        let (mut sf_store, sf) = load_soft_float()?;
        let soft_bits = call_i64_binop(&mut sf_store, &sf, sf_name, snan, one)?;
        let (mut jit_store, jit) = jit_float64_binop(jit_op)?;
        let jit_bits = call_i64_binop(&mut jit_store, &jit, "op", snan, one)?;
        assert_eq!(
            jit_bits, canonical_nan,
            "JIT {jit_op}(sNaN, 1.0) should return canonical NaN"
        );
        assert_eq!(
            soft_bits, canonical_nan,
            "soft-float {sf_name}(sNaN, 1.0): got 0x{soft_bits:016x}, want 0x{canonical_nan:016x}"
        );
    }
    Ok(())
}

/// A module compiled by a plain engine can be instantiated into a store whose
/// engine carries the Stylus middleware stack.
///
/// The whole single-store design rests on this. A wasmer `Store` has exactly one
/// engine, and the Stylus engine pushes ink metering and depth checking onto
/// every module it compiles (`CompileConfig::push_stylus_middlewares`), which
/// must never be applied to `user_host.wasm`. Because instantiation is
/// engine-agnostic, `user_host.wasm`, `forward.wasm` and the Stylus programs
/// share one store — each compiled by the engine appropriate to it — and the
/// hostio path needs no cross-store call.
#[test]
fn cross_engine_instantiation() -> Result<()> {
    use prover::programs::config::CompileConfig;
    use wasmer::sys::Target;

    // A memory is required: the Stylus middleware stack includes HeapBound,
    // which refuses to compile a module without one.
    let wat = r#"(module
        (memory (export "memory") 1)
        (func (export "answer") (result i32) (i32.const 42)))"#;
    let wasm = wasmer::wat2wasm(wat.as_bytes())?.to_vec();

    // Compile with a plain engine, exactly as user_host.wasm would be.
    let plain_store = make_jit_store();
    let module = Module::new(&plain_store, &wasm)?;

    // Instantiate into a store owned by the Stylus engine, which has the
    // metering middleware the plain module must not be subjected to.
    let compile = CompileConfig::version(2, false);
    let mut stylus_store = compile.store(Target::default(), true);
    let instance = Instance::new(&mut stylus_store, &module, &imports! {})?;

    let answer = instance.exports.get_function("answer")?;
    let result = answer.call(&mut stylus_store, &[])?;
    assert_eq!(result[0], Value::I32(42));

    // Control: the Stylus engine cannot compile this module at all, because
    // its middleware requires the Stylus program shape (here, a
    // `vm_hooks.pay_for_memory_grow` import). That the plain-compiled module
    // instantiated and ran in this very store is therefore proof that
    // instantiation reuses the existing artifact rather than recompiling with
    // the store's engine — had it recompiled, it would have failed the same way.
    assert!(
        Module::new(&stylus_store, &wasm).is_err(),
        "control failed: the Stylus engine compiled a module its middleware should reject, \
         so this test no longer proves that instantiation preserves the original compilation"
    );
    Ok(())
}

// ---------------------------------------------------------------------------
// The loaded machine: user_host.wasm and forward.wasm
// ---------------------------------------------------------------------------

const STYLUS_VERSION: u16 = 2;
const ARBOS_VERSION: u64 = 31;
const PAGE_LIMIT: u16 = 128;
const MAX_DEPTH: u32 = 1_000_000;
const INK_PRICE: u32 = 10_000;

// A fixed layout in whichever memory stands in for replay's, shared by every
// test and by the helpers below.
const ZEROS: u32 = 0x100;
const HASH: u32 = 0x200;
const CALLDATA: u32 = 0x300;
const LEN_PTR: u32 = 0x400;
const DATA_PTR: u32 = 0x500;
const VALUE_PTR: u32 = 0x600;

/// The two ways a test reaches the loaded `user_host.wasm`: in-process against
/// a stand-in memory ([`Loaded`]), or across the cothread
/// ([`CothreadHarness`]).
///
/// Everything above that crossing — setting a program up, reading back the
/// request it parked on — is the same either way, so it is written once
/// against this trait rather than twice against the two harnesses.
trait DriveUserHost {
    /// Calls an export of the loaded `user_host.wasm`, naming this harness's
    /// memory as the caller for the duration.
    fn user_host(&mut self, name: &str, args: Vec<Value>) -> Result<Vec<Value>>;

    /// Writes into the memory `user_host` will see as its caller's.
    fn write(&mut self, ptr: u32, bytes: &[u8]) -> Result<()>;

    /// Reads it back.
    fn read(&mut self, ptr: u32, len: usize) -> Result<Vec<u8>>;

    fn read_u32(&mut self, ptr: u32) -> Result<u32> {
        Ok(u32::from_le_bytes(self.read(ptr, 4)?.try_into().unwrap()))
    }
}

/// The Stylus host store — `user_host.wasm` and `forward.wasm` — reachable
/// in-process, with a memory of its own standing in for `replay.wasm`'s.
///
/// Enough for the tests that poke user_host directly, and the only way to
/// reach *into* the store: `program_exec.wasm` is deliberately absent, since
/// it belongs to the replay store. Running a program end to end needs it on a
/// second stack; that is [`CothreadHarness`].
struct Loaded {
    host: crate::stylus_host::StylusHostStore,
    /// Stands in for the caller `programs__*` entry points read from.
    caller: wasmer::Memory,
    /// Kept so a harness can instantiate `program_exec.wasm` from the same
    /// compilation rather than a second one.
    libraries: crate::link::CompiledLibraries,
}

impl DriveUserHost for Loaded {
    fn user_host(&mut self, name: &str, args: Vec<Value>) -> Result<Vec<Value>> {
        use crate::stylus_host::CallerModule;

        // The stand-in replay memory is the caller for the duration — the same
        // scoping the worker gives a real call.
        let caller = CallerModule::Host(self.caller.clone());
        self.host.call_user_host(name, &args, caller)
    }

    fn write(&mut self, ptr: u32, bytes: &[u8]) -> Result<()> {
        Ok(self
            .caller
            .view(self.host.store())
            .write(ptr.into(), bytes)?)
    }

    fn read(&mut self, ptr: u32, len: usize) -> Result<Vec<u8>> {
        let mut buf = vec![0u8; len];
        self.caller
            .view(self.host.store())
            .read(ptr.into(), &mut buf)?;
        Ok(buf)
    }
}

/// Reports a build artifact that is not there.
///
/// Locally this is a skip, so `cargo test` stays useful without a full build.
/// In CI it is a failure: `wasm-ci-build` and `build-replay-env` always
/// produce these, so a missing one means a path went stale and every test
/// below would otherwise pass without testing anything. The soft-float tests
/// above avoid the same trap by propagating with `?`.
fn missing(what: &str, build_with: &str) -> Result<()> {
    if std::env::var_os("CI").is_some() {
        bail!("{what} is missing, but CI runs `{build_with}` and should have built it");
    }
    eprintln!("skipping: {what} not built — run `{build_with}`");
    Ok(())
}

/// Compiles the machine's library modules, or `None` when the artifacts have
/// not been built.
fn compile_libraries() -> Result<Option<crate::link::CompiledLibraries>> {
    let dir = std::path::Path::new("../../target/machines/latest");
    for name in ["user_host.wasm", "forward.wasm", "program_exec.wasm"] {
        if !dir.join(name).exists() {
            missing(name, "make build-replay-env")?;
            return Ok(None);
        }
    }
    Ok(Some(crate::link::CompiledLibraries::compile(
        dir,
        make_jit_store().engine().clone(),
    )?))
}

/// Builds the Stylus host store at [`STYLUS_VERSION`], or `None` when the
/// artifacts have not been built.
///
/// `asms` maps module hash to the activated program artifact, standing in for
/// what a validation input carries.
fn load_machine(
    asms: std::collections::HashMap<arbutil::Bytes32, Vec<u8>>,
) -> Result<Option<Loaded>> {
    use wasmer::{Memory, MemoryType};

    use crate::stylus_host::build_store;

    let Some(libraries) = compile_libraries()? else {
        return Ok(None);
    };
    let mut host = build_store(&libraries, asms, Default::default(), STYLUS_VERSION)?;

    // Stands in for replay.wasm's memory. Under a cothread it lives in the
    // other store and is reached through a RawCallerMemory instead.
    let caller = Memory::new(host.store_mut(), MemoryType::new(64, None, false))?;

    Ok(Some(Loaded {
        host,
        caller,
        libraries,
    }))
}

/// Activates `wasm` and compiles it the way the Go side would, returning the
/// module hash and the artifact a validation input would carry.
///
/// Both halves go through the `stylus` crate rather than straight to
/// `prover::machine::Module`, because those are the entry points arbos calls
/// over cgo — so this stays an oracle for what the chain does, not for what
/// one layer underneath it does.
fn activate_and_compile(wasm: &[u8], stylus_version: u16) -> Result<(arbutil::Bytes32, Vec<u8>)> {
    use wasmer::sys::Target;

    let mut gas = u64::MAX;
    let (module, _) = stylus::native::activate(
        wasm,
        &[0x11u8; 32].into(),
        stylus_version,
        ARBOS_VERSION,
        PAGE_LIMIT,
        false,
        &mut gas,
        0,
    )?;
    let asm = stylus::native::compile(wasm, stylus_version, false, Target::default(), true, None)?;
    Ok(((*module.hash()).into(), asm))
}

fn stylus_test_program(name: &str) -> std::path::PathBuf {
    std::path::PathBuf::from(format!(
        "../../crates/stylus/tests/target/wasm32-unknown-unknown/release/{name}.wasm"
    ))
}

/// Sets a program up through `programs__new_program` and returns its module
/// index, having written the calldata into the caller's memory. Mirrors what
/// `CallProgramLoop` does before `start_program`.
fn new_program(
    m: &mut impl DriveUserHost,
    module_hash: arbutil::Bytes32,
    calldata: &[u8],
    gas: u64,
) -> Result<u32> {
    m.write(ZEROS, &[0u8; 32])?;
    m.write(HASH, module_hash.as_slice())?;
    m.write(CALLDATA, calldata)?;

    let config = m.user_host(
        "programs__create_stylus_config",
        vec![
            Value::I32(STYLUS_VERSION as i32),
            Value::I32(MAX_DEPTH as i32),
            Value::I32(INK_PRICE as i32),
            Value::I32(0),
        ],
    )?;

    // Every evm-data field points at the same zeroed region; none of them
    // matter to what these tests check.
    let ptr = Value::I32(ZEROS as i32);
    let evm_data = m.user_host(
        "programs__create_evm_data_v3",
        vec![
            Value::I64(ARBOS_VERSION as i64),
            ptr.clone(), // block_basefee
            Value::I64(412),
            ptr.clone(), // block_coinbase
            Value::I64(1_000_000),
            Value::I64(1),
            Value::I64(0),
            ptr.clone(), // contract_address
            ptr.clone(), // module_hash
            ptr.clone(), // msg_sender
            ptr.clone(), // msg_value
            ptr.clone(), // tx_gas_price
            ptr.clone(), // tx_origin
            Value::I32(0),
            Value::I32(0),
            Value::I32(0),
        ],
    )?;

    let module = m.user_host(
        "programs__new_program",
        vec![
            Value::I32(HASH as i32),
            Value::I32(CALLDATA as i32),
            Value::I32(calldata.len() as i32),
            config[0].clone(),
            evm_data[0].clone(),
            Value::I64(gas as i64),
        ],
    )?;
    match module[0] {
        Value::I32(module) => Ok(module as u32),
        _ => bail!("new_program did not return a module index"),
    }
}

/// Reads the request a parked or finished program produced.
fn request(m: &mut impl DriveUserHost, id: i32) -> Result<(i32, Vec<u8>)> {
    let req_type = m.user_host(
        "programs__get_request",
        vec![Value::I32(id), Value::I32(LEN_PTR as i32)],
    )?;
    let Value::I32(req_type) = req_type[0] else {
        bail!("get_request returned the wrong type")
    };
    let len = m.read_u32(LEN_PTR)? as usize;
    m.user_host(
        "programs__get_request_data",
        vec![Value::I32(id), Value::I32(DATA_PTR as i32)],
    )?;
    Ok((req_type, m.read(DATA_PTR, len)?))
}

/// Runs `programs__activate_v2` inside the loaded `user_host.wasm` and checks
/// it against `stylus::native::activate` called directly.
///
/// Activation is the one consensus-critical `programs` entry point that needs
/// no cothread, which makes it the cheapest place to prove the loaded module
/// agrees with `stylus::native::activate`, the entry point arbos calls over
/// cgo: same module hash, same activation gas, same footprint. It also
/// exercises the caller-relative memory hostios for real — user_host reads the
/// wasm out of the caller's memory a word at a time and writes every result
/// back the same way.
#[test]
fn activate_through_loaded_user_host() -> Result<()> {
    let program = stylus_test_program("keccak");
    if !program.exists() {
        missing(&program.display().to_string(), "make test-go-deps")?;
        return Ok(());
    }
    let wasm = std::fs::read(&program)?;
    let Some(mut m) = load_machine(Default::default())? else {
        return Ok(());
    };

    const GAS: u64 = 1_000_000_000;
    let codehash = [0x11u8; 32];

    // The expected answer, from the entry point arbos calls over cgo.
    let mut native_gas = GAS;
    let (native_module, native_data) = stylus::native::activate(
        &wasm,
        &codehash.into(),
        STYLUS_VERSION,
        ARBOS_VERSION,
        PAGE_LIMIT,
        false,
        &mut native_gas,
        0,
    )?;

    const CODEHASH: u32 = 0x100;
    const MODULE_HASH: u32 = 0x140;
    const GAS_PTR: u32 = 0x180;
    const PAGES: u32 = 0x190;
    const ASM_ESTIMATE: u32 = 0x194;
    const INIT_COST: u32 = 0x198;
    const CACHED_INIT_COST: u32 = 0x19a;
    const ERR_BUF: u32 = 0x200;
    const ERR_BUF_LEN: u32 = 1024;
    const WASM: u32 = 0x10000;

    m.write(CODEHASH, &codehash)?;
    m.write(GAS_PTR, &GAS.to_le_bytes())?;
    m.write(PAGES, &PAGE_LIMIT.to_le_bytes())?;
    m.write(WASM, &wasm)?;

    let result = m.user_host(
        "programs__activate_v2",
        vec![
            Value::I32(WASM as i32),
            Value::I32(wasm.len() as i32),
            Value::I32(PAGES as i32),
            Value::I32(ASM_ESTIMATE as i32),
            Value::I32(INIT_COST as i32),
            Value::I32(CACHED_INIT_COST as i32),
            Value::I32(STYLUS_VERSION as i32),
            Value::I64(ARBOS_VERSION as i64),
            Value::I32(0), // debug
            Value::I32(CODEHASH as i32),
            Value::I32(MODULE_HASH as i32),
            Value::I32(GAS_PTR as i32),
            Value::I32(ERR_BUF as i32),
            Value::I32(ERR_BUF_LEN as i32),
        ],
    )?;

    let Value::I32(err_len) = result[0] else {
        bail!("expected i32 result")
    };
    if err_len != 0 {
        let message = m.read(ERR_BUF, err_len as usize)?;
        bail!(
            "activation failed inside user_host: {}",
            String::from_utf8_lossy(&message)
        );
    }

    let module_hash: [u8; 32] = m.read(MODULE_HASH, 32)?.try_into().unwrap();
    let gas_left = u64::from_le_bytes(m.read(GAS_PTR, 8)?.try_into().unwrap());
    let footprint = u16::from_le_bytes(m.read(PAGES, 2)?.try_into().unwrap());

    // Guard against agreeing vacuously: activation must actually have charged
    // for the work, and produced a non-zero hash.
    assert!(
        gas_left < GAS,
        "activation consumed no gas, so the comparison below proves nothing"
    );
    assert_ne!(module_hash, [0u8; 32], "module hash was never written");

    // The module hash is the consensus-critical output: it is what the Go side
    // stores and what LinkModule later looks the program up by.
    assert_eq!(
        module_hash,
        *native_module.hash(),
        "module hash from loaded user_host differs from stylus::native::activate"
    );
    assert_eq!(gas_left, native_gas, "activation gas differs");
    assert_eq!(footprint, native_data.footprint, "footprint differs");
    Ok(())
}

/// Links a real activated Stylus program through `programs__new_program` and
/// checks the metering hostios landed.
///
/// `new_program` is the first place several loaded-module mechanisms have to
/// work together: the opaque config and evm-data handles point into user_host's
/// own heap, `wavm_link_module` deserializes the activated program and
/// instantiates it with `forward.wasm` supplying its `vm_hooks`, and
/// `program_set_ink`/`program_set_stack` write the middleware's globals.
/// Reading those globals back is what shows the program is a real, instrumented
/// instance rather than an empty registry slot.
#[test]
fn new_program_links_and_meters() -> Result<()> {
    use arbutil::evm::api::Gas;
    use prover::programs::{config::StylusConfig, meter::STYLUS_INK_LEFT};

    let program = stylus_test_program("keccak");
    if !program.exists() {
        missing(&program.display().to_string(), "make test-go-deps")?;
        return Ok(());
    }
    let (module_hash, asm) = activate_and_compile(&std::fs::read(&program)?, STYLUS_VERSION)?;
    let Some(mut m) = load_machine(std::collections::HashMap::from([(module_hash, asm)]))? else {
        return Ok(());
    };

    const GAS: u64 = 1_000_000;
    let calldata = b"\x01recorded linking test".to_vec();
    let module = new_program(&mut m, module_hash, &calldata, GAS)?;
    assert_eq!(module, 1, "first linked program should be module 1");

    // user_host bought ink at the configured price and wrote it into the
    // program's metering global; reading it back proves the program really was
    // deserialized, instantiated and instrumented.
    let expected_ink = StylusConfig::new(STYLUS_VERSION, MAX_DEPTH, INK_PRICE)
        .pricing
        .gas_to_ink(Gas(GAS));
    let instance = m
        .host
        .env()
        .as_ref(m.host.store())
        .program_instance(1)?
        .clone();
    let ink_left = instance
        .exports
        .get_global(STYLUS_INK_LEFT)?
        .get(m.host.store_mut());
    assert_eq!(
        ink_left,
        Value::I64(expected_ink.0 as i64),
        "ink was not set on the linked program"
    );

    // args_len round-trips the calldata user_host recorded for the program.
    let args_len = m.user_host(
        "program_internal__args_len",
        vec![Value::I32(module as i32)],
    )?;
    assert_eq!(args_len[0], Value::I32(calldata.len() as i32));
    Ok(())
}

// ---------------------------------------------------------------------------
// The production shape: the replay store on this thread, the Stylus host store
// on a cothread
// ---------------------------------------------------------------------------

/// jit's real two-store layout, minus `replay.wasm`.
///
/// The replay store stays on this thread and holds `program_exec.wasm` plus a
/// memory standing in for replay's. The Stylus host store — `user_host.wasm`,
/// `forward.wasm` and the programs they run — lives on a cothread, started by
/// `programs::start_bridge` as in the binary. Everything this thread asks of
/// user_host is an RPC carrying a window onto its own memory, exactly as
/// `programs` does it in the binary.
struct CothreadHarness {
    store: Store,
    memory: wasmer::Memory,
    env: wasmer::FunctionEnv<crate::machine::WasmEnv>,
    program_exec: Instance,
}

impl CothreadHarness {
    /// The harness with its cothread started at [`STYLUS_VERSION`], as the
    /// first version-carrying `programs` call starts it in the binary.
    fn new(asms: std::collections::HashMap<arbutil::Bytes32, Vec<u8>>) -> Result<Option<Self>> {
        let Some(mut m) = Self::unstarted(asms)? else {
            return Ok(None);
        };
        m.start_bridge(STYLUS_VERSION)?;
        Ok(Some(m))
    }

    /// The replay side alone: the cothread is not started, which is the
    /// binary's state until a `programs` call carries the Stylus version.
    fn unstarted(
        asms: std::collections::HashMap<arbutil::Bytes32, Vec<u8>>,
    ) -> Result<Option<Self>> {
        use std::sync::Arc;

        use wasmer::{FunctionEnv, Memory, MemoryType};

        use crate::machine::WasmEnv;

        let Some(libraries) = compile_libraries()? else {
            return Ok(None);
        };
        let libraries = Arc::new(libraries);

        // The replay store holds the same `WasmEnv` the binary uses, with the
        // fields the loader fills pre-set: the memory to lend the cothread, the
        // compiled libraries and the activated programs. Everything below is
        // then the binary's own wiring rather than a copy of it.
        let mut store = make_jit_store();
        let memory = Memory::new(&mut store, MemoryType::new(4, None, false))?;
        let env = FunctionEnv::new(&mut store, WasmEnv::default());
        {
            let data = env.as_mut(&mut store);
            data.memory = Some(memory.clone());
            data.libraries = Some(libraries.clone());
            data.module_asms = asms
                .into_iter()
                .map(|(hash, asm)| (hash, Arc::from(asm)))
                .collect();
        }

        let program_exec = crate::programs::instantiate_program_exec(&mut store, &env, &libraries)?;

        Ok(Some(Self {
            store,
            memory,
            env,
            program_exec,
        }))
    }

    /// Starts the cothread the way the binary does.
    fn start_bridge(&mut self, version: u16) -> Result<()> {
        let mut env = self.env.clone().into_mut(&mut self.store);
        crate::programs::start_bridge(&mut env, version)?;
        Ok(())
    }

    fn bridge(&self) -> Result<std::sync::Arc<crate::bridge::StylusHostBridge>> {
        match &self.env.as_ref(&self.store).bridge {
            Some(bridge) => Ok(bridge.clone()),
            None => bail!("the cothread is not started"),
        }
    }

    /// Calls a `program_exec` export, which runs on this thread.
    fn program_exec(&mut self, name: &str, args: &[Value]) -> Result<i32> {
        let func = self.program_exec.exports.get_function(name)?.clone();
        match func.call(&mut self.store, args)?[0] {
            Value::I32(value) => Ok(value),
            _ => bail!("{name} returned the wrong type"),
        }
    }
}

impl DriveUserHost for CothreadHarness {
    fn user_host(&mut self, name: &str, args: Vec<Value>) -> Result<Vec<Value>> {
        // SAFETY: the memory is this thread's, and the call blocks this thread
        // until the cothread is done with the window. This is the same crossing
        // `programs::rpc` makes in the binary, through the same helper.
        let bridge = self.bridge()?;
        unsafe { bridge.call_lending_memory(&self.memory, &self.store, name, args) }
    }

    fn write(&mut self, ptr: u32, bytes: &[u8]) -> Result<()> {
        Ok(self.memory.view(&self.store).write(ptr.into(), bytes)?)
    }

    fn read(&mut self, ptr: u32, len: usize) -> Result<Vec<u8>> {
        let mut buf = vec![0u8; len];
        self.memory.view(&self.store).read(ptr.into(), &mut buf)?;
        Ok(buf)
    }
}

/// Executes a Stylus program end to end and reads back its output.
///
/// Every hostio the program makes is serviced by the loaded `user_host.wasm`
/// rather than by the stylus crate: `programs__start_program` enters
/// `program_exec.wasm`, which calls `program_call_main`, which runs
/// `user_entrypoint`; the program's `read_args`, `native_keccak256` and
/// `write_result` go out through `forward.wasm` into user_host; and completion
/// comes back as `program_internal__set_done` turning the outcome into a
/// terminal request, exactly as under the prover.
///
/// keccak is the right program for this: it exercises the hostio path without
/// ever calling back into Go mid-execution, so it never parks — the one case
/// that still has to work when the cothread is present but unused.
#[test]
fn keccak_runs_end_to_end_through_loaded_modules() -> Result<()> {
    use arbutil::evm::user::UserOutcomeKind;

    let program = stylus_test_program("keccak");
    if !program.exists() {
        missing(&program.display().to_string(), "make test-go-deps")?;
        return Ok(());
    }
    let (module_hash, asm) = activate_and_compile(&std::fs::read(&program)?, STYLUS_VERSION)?;
    let Some(mut m) = CothreadHarness::new(std::collections::HashMap::from([(module_hash, asm)]))?
    else {
        return Ok(());
    };

    const GAS: u64 = 1_000_000_000;
    let preimage = b"the loaded user_host computes this hash";
    let mut calldata = vec![0x01]; // the program's "hash this" selector
    calldata.extend_from_slice(preimage);

    let module = new_program(&mut m, module_hash, &calldata, GAS)?;
    let req_id = m.program_exec("programs__start_program", &[Value::I32(module as i32)])?;

    // Below the EVM-API offset means the program finished and the "request" is
    // its outcome (arbutil::evm::api::EVM_API_METHOD_REQ_OFFSET).
    let (outcome, payload) = request(&mut m, req_id)?;
    assert_eq!(
        outcome,
        UserOutcomeKind::Success as i32,
        "program did not report success"
    );

    // The terminal request is gas_left (8 bytes, big-endian) followed by the
    // program's return data — the layout arbos/programs/wasm.go decodes.
    assert!(payload.len() >= 8, "terminal request is too short");
    let gas_left = u64::from_be_bytes(payload[..8].try_into().unwrap());
    assert_eq!(
        &payload[8..],
        arbutil::crypto::keccak(preimage),
        "the loaded user_host produced the wrong program output"
    );
    assert!(
        gas_left < GAS,
        "program reported no gas consumed, so nothing was metered"
    );

    m.user_host("programs__pop", vec![])?;
    Ok(())
}

/// A Stylus storage read, serviced across the cothread boundary.
///
/// The program reads a slot, which user_host turns into a `GetBytes32` request
/// and parks on. Control returns to this thread through `program_call_main`,
/// the request is read and answered while the program's frames stay live on the
/// other stack, and `send_response` resumes it. That is the `SwitchThread`
/// dance the proof machine does with cothreads, and none of the protocol around
/// it — deciding the program finished, turning a status into a request, pricing
/// the ink — is jit's: it all comes from the loaded modules.
#[test]
fn storage_read_parks_and_resumes_through_the_cothread() -> Result<()> {
    use arbutil::evm::{
        api::{EVM_API_METHOD_REQ_OFFSET, EvmApiMethod},
        user::UserOutcomeKind,
    };

    let program = stylus_test_program("storage");
    if !program.exists() {
        missing(&program.display().to_string(), "make test-go-deps")?;
        return Ok(());
    }
    let (module_hash, asm) = activate_and_compile(&std::fs::read(&program)?, STYLUS_VERSION)?;
    let Some(mut m) = CothreadHarness::new(std::collections::HashMap::from([(module_hash, asm)]))?
    else {
        return Ok(());
    };

    const GAS: u64 = 1_000_000_000;
    // storage.wasm reads the slot named by `0x00 || key`.
    let key = [0x42u8; 32];
    let mut calldata = vec![0x00];
    calldata.extend_from_slice(&key);

    let module = new_program(&mut m, module_hash, &calldata, GAS)?;

    // start_program runs on this thread, inside the loaded program_exec, and
    // returns once the program parks on the other stack.
    let req_id = m.program_exec("programs__start_program", &[Value::I32(module as i32)])?;

    let (req_type, asked) = request(&mut m, req_id)?;
    #[allow(clippy::cast_possible_wrap)]
    let get_bytes32 = EVM_API_METHOD_REQ_OFFSET as i32 + EvmApiMethod::GetBytes32 as i32;
    assert_eq!(
        req_type, get_bytes32,
        "expected the parked program to be asking for a storage slot"
    );
    assert_eq!(asked, key, "the program asked for the wrong storage key");

    // Answer it, then resume. GetBytes32 expects exactly the 32-byte value.
    let value = [0x99u8; 32];
    m.write(VALUE_PTR, &value)?;
    m.user_host(
        "programs__set_response",
        vec![
            Value::I32(req_id),
            Value::I64(0), // gas the host charges for the lookup
            Value::I32(VALUE_PTR as i32),
            Value::I32(value.len() as i32),
            Value::I32(VALUE_PTR as i32),
            Value::I32(0),
        ],
    )?;
    let final_id = m.program_exec("programs__send_response", &[Value::I32(req_id)])?;

    // The program ran to completion after being resumed, so this is the
    // terminal request set_done built.
    let (outcome, payload) = request(&mut m, final_id)?;
    assert_eq!(
        outcome,
        UserOutcomeKind::Success as i32,
        "program did not succeed after being resumed"
    );
    assert!(payload.len() >= 8, "terminal request is too short");
    let gas_left = u64::from_be_bytes(payload[..8].try_into().unwrap());
    assert!(gas_left < GAS, "no gas was consumed");
    assert_eq!(
        &payload[8..],
        &value,
        "the program returned a different value than the one it was handed"
    );

    m.user_host("programs__pop", vec![])?;
    Ok(())
}

/// The Stylus host store must not satisfy `program_exec.wasm`'s imports.
///
/// `hostio` has two importers in different stores, and each store now defines
/// only what the module in it asks for. The payoff is this: a `program_exec`
/// instantiated on the cothread side fails as an unresolved import, before
/// anything runs, rather than reaching a stub that reports the mistake at call
/// time — by which point a program is already mid-flight.
#[test]
fn program_exec_does_not_link_against_the_stylus_host_store() -> Result<()> {
    use wasmer::{AsStoreMut, Imports};

    use crate::link::Linker;

    let Some(mut m) = load_machine(Default::default())? else {
        return Ok(());
    };

    let mut imports = Imports::new();
    {
        let (store, env) = m.host.parts();
        imports.register_namespace(
            "hostio",
            crate::stylus_host::hostios::user_host_hostios(&mut store.as_store_mut(), env),
        );
    }
    for (name, external) in m.host.user_host().exports.iter() {
        if let Some(short) = name.strip_prefix("program_internal__") {
            imports.define("program_internal", short, external.clone());
        }
    }

    let error = Linker::new()
        .instantiate(m.host.store_mut(), m.libraries.program_exec(), &imports)
        .expect_err("the Stylus host store should not be able to satisfy program_exec");
    let error = error.to_string();
    assert!(
        error.contains("hostio.program_call_main") && error.contains("hostio.program_continue"),
        "expected both thread-switching imports to be reported as unresolved, got: {error}"
    );
    Ok(())
}

/// The debug guard on [`crate::bridge::RawCallerMemory`] actually fires.
///
/// Without this, removing the `check_owner` call from `read`/`write` would go
/// unnoticed: every other test uses the window the correct way, across the
/// thread boundary, so none of them would fail. Debug-only, because the check
/// and its field compile out of release builds entirely.
#[test]
#[cfg(debug_assertions)]
#[should_panic(expected = "used on the thread that captured it")]
fn caller_memory_rejects_use_on_the_capturing_thread() {
    use wasmer::{Memory, MemoryType};

    let mut store = make_jit_store();
    let memory = Memory::new(&mut store, MemoryType::new(1, None, false)).unwrap();
    // SAFETY: deliberately violated — this thread is not parked, which is the
    // misuse under test.
    let window = unsafe { crate::bridge::RawCallerMemory::capture(&memory, &store) };

    let mut buf = [0u8; 4];
    let _ = window.read(0, &mut buf);
}

// ---------------------------------------------------------------------------
// The Stylus version: captured by the trampolines, consulted by the store
// ---------------------------------------------------------------------------

/// The four explicit `programs` trampolines, and the bridge starting on the
/// first one that carries the Stylus version.
///
/// A stand-in for `replay.wasm` imports them with the Go-side signatures, so
/// instantiating it is also the check that the typed trampolines match what a
/// real replay imports. The prepare pair is answered on this thread with no
/// cothread running; any other crossing before a version arrives is refused;
/// the first `create_stylus_config` starts the cothread and pins the version;
/// an `activate_v2` at another version is logged and not applied.
#[test]
fn stylus_version_starts_the_bridge_through_the_trampolines() -> Result<()> {
    use wasmer::Imports;

    let program = stylus_test_program("keccak");
    if !program.exists() {
        missing(&program.display().to_string(), "make test-go-deps")?;
        return Ok(());
    }
    let (module_hash, asm) = activate_and_compile(&std::fs::read(&program)?, STYLUS_VERSION)?;
    let Some(mut m) =
        CothreadHarness::unstarted(std::collections::HashMap::from([(module_hash, asm)]))?
    else {
        return Ok(());
    };

    let wat = r#"(module
        (import "programs" "create_stylus_config"
            (func $create (param i32 i32 i32 i32) (result i64)))
        (import "programs" "activate_v2"
            (func $activate (param i32 i32 i32 i32 i32 i32 i32 i64 i32 i32 i32 i32 i32 i32) (result i32)))
        (import "programs" "program_requires_prepare" (func $requires (param i32) (result i32)))
        (import "programs" "program_prepare"
            (func $prepare (param i32 i64 i32 i32 i32 i32 i32 i32)))
        (import "programs" "pop" (func $pop))
        (func (export "create_stylus_config") (param i32 i32 i32 i32) (result i64)
            local.get 0 local.get 1 local.get 2 local.get 3
            call $create)
        (func (export "activate_v2")
            (param i32 i32 i32 i32 i32 i32 i32 i64 i32 i32 i32 i32 i32 i32) (result i32)
            local.get 0 local.get 1 local.get 2 local.get 3 local.get 4 local.get 5 local.get 6
            local.get 7 local.get 8 local.get 9 local.get 10 local.get 11 local.get 12 local.get 13
            call $activate)
        (func (export "program_requires_prepare") (param i32) (result i32)
            local.get 0
            call $requires)
        (func (export "program_prepare") (param i32 i64 i32 i32 i32 i32 i32 i32)
            local.get 0 local.get 1 local.get 2 local.get 3
            local.get 4 local.get 5 local.get 6 local.get 7
            call $prepare)
        (func (export "pop") call $pop)
    )"#;
    let module = Module::new(&m.store, wasmer::wat2wasm(wat.as_bytes())?)?;
    let programs =
        crate::programs::programs_namespace(&mut m.store, &m.env, &module, m.program_exec.clone())?;
    let mut imports = Imports::new();
    imports.register_namespace("programs", programs);
    let replay = Instance::new(&mut m.store, &module, &imports)?;
    let recorded = |m: &CothreadHarness| m.env.as_ref(&m.store).stylus_version;
    let started = |m: &CothreadHarness| m.env.as_ref(&m.store).bridge.is_some();

    // The prepare pair never needs the cothread.
    let requires = replay
        .exports
        .get_typed_function::<u32, u32>(&m.store, "program_requires_prepare")?;
    assert_eq!(requires.call(&mut m.store, 0x200)?, 0);
    replay.exports.get_function("program_prepare")?.call(
        &mut m.store,
        &[
            Value::I32(0x10000),
            Value::I64(0),
            Value::I32(0x200),
            Value::I32(0x100),
            Value::I32(0),
            Value::I32(PAGE_LIMIT as i32),
            Value::I32(0),
            Value::I32(STYLUS_VERSION as i32),
        ],
    )?;
    assert!(!started(&m), "the prepare pair crossed the bridge");
    assert_eq!(recorded(&m), None);

    // Anything else does, and there is none yet.
    let error = replay
        .exports
        .get_typed_function::<(), ()>(&m.store, "pop")?
        .call(&mut m.store)
        .expect_err("crossed to a cothread that was never started")
        .to_string();
    assert!(
        error.contains("before a call carrying the Stylus version"),
        "unexpected error: {error}"
    );

    // The first version-carrying call starts it and pins the version, after
    // which linking a program works.
    const GAS: u64 = 1_000_000;
    let create = replay
        .exports
        .get_typed_function::<(u32, u32, u32, u32), u64>(&m.store, "create_stylus_config")?;
    let config = create.call(&mut m.store, STYLUS_VERSION as u32, MAX_DEPTH, INK_PRICE, 0)?;
    assert_ne!(config, 0, "create_stylus_config returned no handle");
    assert!(started(&m));
    assert_eq!(recorded(&m), Some(STYLUS_VERSION));
    assert_eq!(new_program(&mut m, module_hash, b"\x01", GAS)?, 1);

    // A later call at another version still goes through — this one fails
    // activation on an empty wasm and reports the error's length — but is
    // logged rather than applied.
    const PAGES: u32 = 0x190;
    const GAS_PTR: u32 = 0x180;
    m.write(PAGES, &PAGE_LIMIT.to_le_bytes())?;
    m.write(GAS_PTR, &GAS.to_le_bytes())?;
    let err_len = replay.exports.get_function("activate_v2")?.call(
        &mut m.store,
        &[
            Value::I32(0x10000), // wasm_ptr
            Value::I32(0),       // wasm_size
            Value::I32(PAGES as i32),
            Value::I32(0x194), // asm_estimate_ptr
            Value::I32(0x198), // init_cost_ptr
            Value::I32(0x19a), // cached_init_cost_ptr
            Value::I32(STYLUS_VERSION as i32 + 1),
            Value::I64(ARBOS_VERSION as i64),
            Value::I32(0),     // debug
            Value::I32(0x100), // codehash
            Value::I32(0x140), // module_hash_ptr
            Value::I32(GAS_PTR as i32),
            Value::I32(0x200), // err_buf
            Value::I32(1024),  // err_buf_len
        ],
    )?;
    assert_ne!(
        err_len[0],
        Value::I32(0),
        "activating an empty wasm succeeded"
    );
    assert_eq!(
        recorded(&m),
        Some(STYLUS_VERSION),
        "a later version replaced the first"
    );
    Ok(())
}

/// The store's Stylus version is what wasmer consults when a program runs: at
/// [`STYLUS_VERSION`], below 3, a `memory.fill` value above 0xFF traps; from 3
/// on it fills with the low byte, which is what the prover's `bulk_memory_v2.wat` does
/// (`stylus::test::misc::test_memory_fill_value_overflow_nonzero`).
///
/// The program is `crates/prover/test-cases/memory-fill-overflow.wat`'s
/// `run_nonzero`, moved into the entry point because compiling for Stylus
/// keeps no other export.
#[test]
fn store_version_selects_memory_fill_semantics() -> Result<()> {
    use prover::programs::STYLUS_ENTRY_POINT;

    let wat = r#"(module
        (func (export "user_entrypoint") (param $args_len i32) (result i32)
            (memory.fill (i32.const 0xbbb) (i32.const 0x1ab) (i32.const 10))
            (i32.const 0))
        (memory (export "memory") 1 1))"#;
    let wasm = wasmer::wat2wasm(wat.as_bytes())?.to_vec();
    let (module_hash, asm) = activate_and_compile(&wasm, 3)?;
    let Some(mut m) = load_machine(std::collections::HashMap::from([(module_hash, asm)]))? else {
        return Ok(());
    };

    const GAS: u64 = 1_000_000_000;
    let module = new_program(&mut m, module_hash, b"", GAS)?;
    let instance = m
        .host
        .env()
        .as_ref(m.host.store())
        .program_instance(module as usize)?
        .clone();
    let run = instance
        .exports
        .get_typed_function::<u32, u32>(m.host.store(), STYLUS_ENTRY_POINT)?;
    let memory = instance.exports.get_memory("memory")?.clone();

    let error = run
        .call(m.host.store_mut(), 0)
        .expect_err("memory.fill with a value above 0xFF should trap below version 3")
        .to_string();
    assert!(
        error.contains("memory.fill value exceeds 8 bits"),
        "unexpected error: {error}"
    );

    m.host.set_stylus_version(3);
    assert_eq!(run.call(m.host.store_mut(), 0)?, 0);
    let mut filled = [0u8; 10];
    memory.view(m.host.store()).read(0xbbb, &mut filled)?;
    assert_eq!(filled, [0xab; 10], "memory.fill did not use the low byte");
    Ok(())
}
