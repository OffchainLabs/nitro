// Copyright 2022-2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

#![cfg(test)]

use eyre::{Result, bail};
use wasmer::{Engine, Instance, Module, Store, Value, imports};
use wasmer_compiler_cranelift::Cranelift;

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

/// Creates a Wasmer store backed by Cranelift with NaN canonicalization enabled,
/// matching the JIT configuration in `crates/jit/src/machine.rs`.
fn make_jit_store() -> Store {
    let mut compiler = Cranelift::new();
    compiler.canonicalize_nans(true);
    Store::new(Engine::from(compiler))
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

/// Spike for the store-placement question in the plan: can a module compiled by
/// a plain engine be instantiated into a store whose engine carries the Stylus
/// middleware stack?
///
/// This matters because a wasmer `Store` has exactly one engine. The Stylus
/// engine pushes ink metering and depth checking onto every module it compiles
/// (`CompileConfig::push_stylus_middlewares`), which must never be applied to
/// `user_host.wasm`. If instantiation is engine-agnostic then `user_host.wasm`,
/// `forward.wasm` and the Stylus user programs can share one store — each
/// compiled by the engine appropriate to it — and no cross-store call is needed
/// on the hostio path.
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

/// Phase-1 proof: the real `user_host.wasm` and `forward.wasm` link against
/// each other under the prover's mangled-symbol rule, in a single store.
///
/// This is the load-bearing check for replacing jit's native `programs`
/// implementation with the library modules the prover actually runs. It also
/// pins down the module cycle: `user_host` imports `forward.set_trap` while
/// `forward` imports 42 `user_host.arbitrator_forward__*` symbols, so neither
/// can be instantiated strictly before the other.
#[test]
fn link_user_host_and_forward() -> Result<()> {
    use std::sync::{Arc, OnceLock};

    use jit_link::Linker;
    use wasmer::{AsStoreMut, Function, FunctionEnv, FunctionEnvMut, Imports};

    use crate::link as jit_link;

    let dir = std::path::Path::new("../../target/machines/latest");
    if !dir.join("user_host.wasm").exists() {
        // Requires `make build-replay-env`.
        eprintln!("skipping: {} not built", dir.display());
        return Ok(());
    }

    let mut store = make_jit_store();

    // `forward.set_trap` cannot exist yet — forward is instantiated second,
    // because late-binding one symbol beats late-binding forward's 42. The
    // placeholder forwards to the real export once it does.
    #[derive(Clone)]
    struct SetTrap(Arc<OnceLock<Function>>);
    let set_trap = SetTrap(Arc::new(OnceLock::new()));
    let env = FunctionEnv::new(&mut store, set_trap.clone());
    let trap_stub = Function::new_typed_with_env(
        &mut store,
        &env,
        |mut env: FunctionEnvMut<SetTrap>| -> std::result::Result<(), wasmer::RuntimeError> {
            let target = env.data().0.get().cloned();
            let Some(target) = target else {
                return Err(wasmer::RuntimeError::new("set_trap called before linking"));
            };
            target.call(&mut env.as_store_mut(), &[])?;
            Ok(())
        },
    );

    // Stubs stand in for the host namespaces jit still has to implement.
    // Their bodies are irrelevant here; only that every import resolves is.
    let mut host = Imports::new();
    host.define("forward", "set_trap", trap_stub);
    macro_rules! stub {
        ($ns:expr, $name:expr, $f:expr) => {
            host.define($ns, $name, Function::new_typed(&mut store, $f));
        };
    }
    stub!("env", "wavm_caller_load8", |_: u32| -> u32 { 0 });
    stub!("env", "wavm_caller_load32", |_: u32| -> u32 { 0 });
    stub!("env", "wavm_caller_store8", |_: u32, _: u32| {});
    stub!("env", "wavm_caller_store32", |_: u32, _: u32| {});
    stub!("hostio", "wavm_link_module", |_: u32| -> u32 { 0 });
    stub!("hostio", "wavm_unlink_module", || {});
    stub!("hostio", "program_set_ink", |_: u32, _: u64| {});
    stub!("hostio", "program_set_stack", |_: u32, _: u32| {});
    stub!("hostio", "program_ink_left", |_: u32| -> u64 { 0 });
    stub!("hostio", "program_ink_status", |_: u32| -> u32 { 0 });
    stub!("hostio", "program_stack_left", |_: u32| -> u32 { 0 });
    stub!("hostio", "program_memory_size", |_: u32| -> u32 { 0 });
    stub!("hostio", "program_request", |x: u32| -> u32 { x });
    stub!("hostio", "user_ink_left", || -> u64 { 0 });
    stub!("hostio", "user_ink_status", || -> u32 { 0 });
    stub!("hostio", "user_set_ink", |_: u64, _: u32| {});
    for name in ["environ_get", "environ_sizes_get", "random_get"] {
        stub!("wasi_snapshot_preview1", name, |_: u32, _: u32| -> u32 {
            0
        });
    }
    stub!("wasi_snapshot_preview1", "sched_yield", || -> u32 { 0 });
    stub!("wasi_snapshot_preview1", "fd_write", |_: u32,
                                                 _: u32,
                                                 _: u32,
                                                 _: u32|
     -> u32 { 0 });
    stub!("wasi_snapshot_preview1", "clock_time_get", |_: u32,
                                                       _: u64,
                                                       _: u32|
     -> u32 {
        0
    });
    stub!("wasi_snapshot_preview1", "proc_exit", |_: u32| {});

    let mut linker = Linker::new();

    let user_host = Module::new(&store, std::fs::read(dir.join("user_host.wasm"))?)?;
    linker.instantiate(&mut store, &user_host, &host)?;

    // Every one of forward's 42 imports must resolve against user_host purely
    // through the mangling rule, with no host fallback involved.
    let forward = Module::new(&store, std::fs::read(dir.join("forward.wasm"))?)?;
    let forward_instance = linker.instantiate(&mut store, &forward, &Imports::new())?;

    // Close the cycle.
    set_trap
        .0
        .set(
            forward_instance
                .exports
                .get_function("forward__set_trap")?
                .clone(),
        )
        .map_err(|_| eyre::eyre!("set_trap bound twice"))?;

    // forward re-exports the user-facing hostio surface; the Stylus user
    // program imports these as `vm_hooks`.
    assert!(
        forward_instance
            .exports
            .get_function("vm_hooks__read_args")
            .is_ok()
    );
    assert!(
        forward_instance
            .exports
            .get_function("vm_hooks__storage_load_bytes32")
            .is_ok()
    );
    Ok(())
}

/// Runs `programs__activate_v2` inside the loaded `user_host.wasm` and checks
/// it against `Module::activate` called directly.
///
/// Activation is the one consensus-critical `programs` entry point that needs
/// no cothread, which makes it the first place the loaded module can be proven
/// to produce the same answer as jit's native path: same module hash, same
/// footprint, same activation gas. It also exercises the caller-relative memory
/// hostios for real — user_host reads the wasm out of the caller's memory a
/// word at a time and writes every result back the same way.
#[test]
fn activate_through_loaded_user_host() -> Result<()> {
    use prover::machine::Module as ProverModule;
    use wasmer::{AsStoreMut, Function, FunctionEnv, FunctionEnvMut, Imports, Memory, MemoryType};

    use crate::{link::Linker, wavm_env::WavmEnv};

    let dir = std::path::Path::new("../../target/machines/latest");
    let program = std::path::Path::new(
        "../../crates/stylus/tests/target/wasm32-unknown-unknown/release/keccak.wasm",
    );
    if !dir.join("user_host.wasm").exists() || !program.exists() {
        eprintln!("skipping: run `make build-replay-env` and `make test-go-deps` first");
        return Ok(());
    }
    let wasm = std::fs::read(program)?;

    const STYLUS_VERSION: u16 = 2;
    const ARBOS_VERSION: u64 = 31;
    const PAGE_LIMIT: u16 = 128;
    const GAS: u64 = 1_000_000_000;
    let codehash = [0x11u8; 32];

    // The expected answer, straight from the prover crate jit links today.
    let mut native_gas = GAS;
    let (native_module, native_data) = ProverModule::activate(
        &wasm,
        &codehash.into(),
        STYLUS_VERSION,
        ARBOS_VERSION,
        PAGE_LIMIT,
        false,
        &mut native_gas,
        0,
    )?;

    let mut store = make_jit_store();
    let env = FunctionEnv::new(&mut store, WavmEnv::default());

    // Stand-in for replay.wasm's memory: the module being activated is read
    // from here, and every output is written back into it.
    let caller = Memory::new(&mut store, MemoryType::new(64, None, false))?;
    env.as_mut(&mut store)
        .set_caller(Some(crate::wavm_env::Caller::Host(caller.clone())));

    let mut host = Imports::new();
    host.register_namespace(
        "env",
        crate::wavm_env::exports(&mut store.as_store_mut(), &env),
    );

    // set_trap closes the user_host <-> forward cycle; see link.rs.
    #[derive(Clone)]
    struct SetTrap(std::sync::Arc<std::sync::OnceLock<Function>>);
    let set_trap = SetTrap(std::sync::Arc::new(std::sync::OnceLock::new()));
    let trap_env = FunctionEnv::new(&mut store, set_trap.clone());
    host.define(
        "forward",
        "set_trap",
        Function::new_typed_with_env(
            &mut store,
            &trap_env,
            |mut env: FunctionEnvMut<SetTrap>| -> std::result::Result<(), wasmer::RuntimeError> {
                let target = env.data().0.get().cloned();
                let Some(target) = target else {
                    return Err(wasmer::RuntimeError::new("set_trap before linking"));
                };
                target.call(&mut env.as_store_mut(), &[])?;
                Ok(())
            },
        ),
    );

    // Activation touches none of these; they exist only to satisfy linking.
    macro_rules! stub {
        ($ns:expr, $name:expr, $f:expr) => {
            host.define($ns, $name, Function::new_typed(&mut store, $f));
        };
    }
    stub!("hostio", "wavm_link_module", |_: u32| -> u32 { 0 });
    stub!("hostio", "wavm_unlink_module", || {});
    stub!("hostio", "program_set_ink", |_: u32, _: u64| {});
    stub!("hostio", "program_set_stack", |_: u32, _: u32| {});
    stub!("hostio", "program_ink_left", |_: u32| -> u64 { 0 });
    stub!("hostio", "program_ink_status", |_: u32| -> u32 { 0 });
    stub!("hostio", "program_stack_left", |_: u32| -> u32 { 0 });
    stub!("hostio", "program_memory_size", |_: u32| -> u32 { 0 });
    stub!("hostio", "program_request", |x: u32| -> u32 { x });
    stub!("hostio", "user_ink_left", || -> u64 { 0 });
    stub!("hostio", "user_ink_status", || -> u32 { 0 });
    stub!("hostio", "user_set_ink", |_: u64, _: u32| {});
    for name in ["environ_get", "environ_sizes_get", "random_get"] {
        stub!("wasi_snapshot_preview1", name, |_: u32, _: u32| -> u32 {
            0
        });
    }
    stub!("wasi_snapshot_preview1", "sched_yield", || -> u32 { 0 });
    stub!("wasi_snapshot_preview1", "fd_write", |_: u32,
                                                 _: u32,
                                                 _: u32,
                                                 _: u32|
     -> u32 { 0 });
    stub!("wasi_snapshot_preview1", "clock_time_get", |_: u32,
                                                       _: u64,
                                                       _: u32|
     -> u32 {
        0
    });
    stub!("wasi_snapshot_preview1", "proc_exit", |_: u32| {});

    let mut linker = Linker::new();
    let user_host_module = Module::new(&store, std::fs::read(dir.join("user_host.wasm"))?)?;
    let user_host = linker.instantiate(&mut store, &user_host_module, &host)?;
    let forward_module = Module::new(&store, std::fs::read(dir.join("forward.wasm"))?)?;
    let forward = linker.instantiate(&mut store, &forward_module, &Imports::new())?;
    set_trap
        .0
        .set(forward.exports.get_function("forward__set_trap")?.clone())
        .map_err(|_| eyre::eyre!("set_trap bound twice"))?;

    // Lay the inputs out in the caller's memory.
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

    let view = caller.view(&store);
    view.write(CODEHASH.into(), &codehash)?;
    view.write(GAS_PTR.into(), &GAS.to_le_bytes())?;
    view.write(PAGES.into(), &PAGE_LIMIT.to_le_bytes())?;
    view.write(WASM.into(), &wasm)?;

    let activate = user_host.exports.get_function("programs__activate_v2")?;
    let result = activate.call(
        &mut store,
        &[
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

    let view = caller.view(&store);
    let mut err_len = [0u8; 4];
    err_len.copy_from_slice(&match result[0] {
        Value::I32(x) => (x as u32).to_le_bytes(),
        _ => bail!("expected i32 result"),
    });
    let err_len = u32::from_le_bytes(err_len);
    if err_len != 0 {
        let mut message = vec![0u8; err_len as usize];
        view.read(ERR_BUF.into(), &mut message)?;
        bail!(
            "activation failed inside user_host: {}",
            String::from_utf8_lossy(&message)
        );
    }

    let mut module_hash = [0u8; 32];
    view.read(MODULE_HASH.into(), &mut module_hash)?;
    let mut gas_left = [0u8; 8];
    view.read(GAS_PTR.into(), &mut gas_left)?;
    let gas_left = u64::from_le_bytes(gas_left);
    let mut footprint = [0u8; 2];
    view.read(PAGES.into(), &mut footprint)?;
    let footprint = u16::from_le_bytes(footprint);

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
        "module hash from loaded user_host differs from the native prover"
    );
    assert_eq!(gas_left, native_gas, "activation gas differs");
    assert_eq!(footprint, native_data.footprint, "footprint differs");
    Ok(())
}

/// Links a real activated Stylus program into the loaded `user_host.wasm` via
/// `programs__new_program`, and checks the metering hostios landed.
///
/// `new_program` is the first place several loaded-module mechanisms have to
/// work together: `create_stylus_config` and `create_evm_data_v3` hand back
/// opaque pointers into user_host's own heap, `wavm_link_module` deserializes
/// the activated program and instantiates it with `forward.wasm` supplying its
/// `vm_hooks`, and `program_set_ink`/`program_set_stack` write the middleware's
/// globals. Reading those globals back is what shows the program is a real,
/// instrumented instance rather than an empty slot.
#[test]
fn new_program_links_and_meters() -> Result<()> {
    use std::collections::HashMap;

    use arbutil::evm::api::Gas;
    use prover::{
        machine::Module as ProverModule,
        programs::{
            config::{CompileConfig, StylusConfig},
            meter::STYLUS_INK_LEFT,
        },
    };
    use wasmer::{
        AsStoreMut, Function, FunctionEnv, FunctionEnvMut, Imports, Memory, MemoryType, sys::Target,
    };

    use crate::{link::Linker, wavm_env::WavmEnv};

    let dir = std::path::Path::new("../../target/machines/latest");
    let program_path = std::path::Path::new(
        "../../crates/stylus/tests/target/wasm32-unknown-unknown/release/keccak.wasm",
    );
    if !dir.join("user_host.wasm").exists() || !program_path.exists() {
        eprintln!("skipping: run `make build-replay-env` and `make test-go-deps` first");
        return Ok(());
    }
    let wasm = std::fs::read(program_path)?;

    const STYLUS_VERSION: u16 = 2;
    const MAX_DEPTH: u32 = 1_000_000;
    const INK_PRICE: u32 = 10_000;
    const GAS: u64 = 1_000_000;

    // Activation gives the module hash the Go side would store; compilation
    // gives the artifact the validation input would carry. Both come from the
    // same source wasm, exactly as in production.
    let mut activation_gas = u64::MAX;
    let (prover_module, _) = ProverModule::activate(
        &wasm,
        &[0x11u8; 32].into(),
        STYLUS_VERSION,
        31,
        128,
        false,
        &mut activation_gas,
        0,
    )?;
    let module_hash = *prover_module.hash();
    let asm = stylus::native::compile(&wasm, STYLUS_VERSION, false, Target::default(), true, None)?;
    let stylus_engine = CompileConfig::version(STYLUS_VERSION, false).engine(Target::default());

    let mut store = make_jit_store();
    let env = FunctionEnv::new(&mut store, WavmEnv::default());
    let caller = Memory::new(&mut store, MemoryType::new(4, None, false))?;
    {
        let data = env.as_mut(&mut store);
        data.set_caller(Some(crate::wavm_env::Caller::Host(caller.clone())));
        data.set_programs_source(stylus_engine, HashMap::from([(module_hash.into(), asm)]));
    }

    let mut host = Imports::new();
    host.register_namespace(
        "env",
        crate::wavm_env::exports(&mut store.as_store_mut(), &env),
    );
    host.register_namespace(
        "hostio",
        crate::wavm_env::hostio_exports(&mut store.as_store_mut(), &env),
    );

    #[derive(Clone)]
    struct SetTrap(std::sync::Arc<std::sync::OnceLock<Function>>);
    let set_trap = SetTrap(std::sync::Arc::new(std::sync::OnceLock::new()));
    let trap_env = FunctionEnv::new(&mut store, set_trap.clone());
    host.define(
        "forward",
        "set_trap",
        Function::new_typed_with_env(
            &mut store,
            &trap_env,
            |mut env: FunctionEnvMut<SetTrap>| -> std::result::Result<(), wasmer::RuntimeError> {
                let target = env.data().0.get().cloned();
                let Some(target) = target else {
                    return Err(wasmer::RuntimeError::new("set_trap before linking"));
                };
                target.call(&mut env.as_store_mut(), &[])?;
                Ok(())
            },
        ),
    );

    // program_request is the cothread's park point; nothing here reaches it.
    host.define(
        "hostio",
        "program_request",
        Function::new_typed(&mut store, |x: u32| -> u32 { x }),
    );
    macro_rules! stub {
        ($ns:expr, $name:expr, $f:expr) => {
            host.define($ns, $name, Function::new_typed(&mut store, $f));
        };
    }
    for name in ["environ_get", "environ_sizes_get", "random_get"] {
        stub!("wasi_snapshot_preview1", name, |_: u32, _: u32| -> u32 {
            0
        });
    }
    stub!("wasi_snapshot_preview1", "sched_yield", || -> u32 { 0 });
    stub!("wasi_snapshot_preview1", "fd_write", |_: u32,
                                                 _: u32,
                                                 _: u32,
                                                 _: u32|
     -> u32 { 0 });
    stub!("wasi_snapshot_preview1", "clock_time_get", |_: u32,
                                                       _: u64,
                                                       _: u32|
     -> u32 {
        0
    });
    stub!("wasi_snapshot_preview1", "proc_exit", |_: u32| {});

    let mut linker = Linker::new();
    let user_host_module = Module::new(&store, std::fs::read(dir.join("user_host.wasm"))?)?;
    let user_host = linker.instantiate(&mut store, &user_host_module, &host)?;
    let forward_module = Module::new(&store, std::fs::read(dir.join("forward.wasm"))?)?;
    let forward = linker.instantiate(&mut store, &forward_module, &Imports::new())?;
    set_trap
        .0
        .set(forward.exports.get_function("forward__set_trap")?.clone())
        .map_err(|_| eyre::eyre!("set_trap bound twice"))?;
    {
        let data = env.as_mut(&mut store);
        data.set_user_host_memory(user_host.exports.get_memory("memory")?.clone());
        data.set_vm_hooks(&forward);
    }

    // Lay out the caller's memory. The evm-data fields are all zeroed; only
    // the module hash and calldata matter to what is being checked here.
    const ZEROS: u32 = 0x100;
    const HASH: u32 = 0x200;
    const CALLDATA: u32 = 0x300;
    let calldata = b"\x01recorded linking test".to_vec();
    let view = caller.view(&store);
    view.write(ZEROS.into(), &[0u8; 32])?;
    view.write(HASH.into(), &module_hash)?;
    view.write(CALLDATA.into(), &calldata)?;

    let call = |store: &mut Store, name: &str, args: &[Value]| -> Result<Vec<Value>> {
        Ok(user_host
            .exports
            .get_function(name)?
            .call(store, args)?
            .into())
    };

    let config = call(
        &mut store,
        "programs__create_stylus_config",
        &[
            Value::I32(STYLUS_VERSION as i32),
            Value::I32(MAX_DEPTH as i32),
            Value::I32(INK_PRICE as i32),
            Value::I32(0),
        ],
    )?;
    let Value::I64(config) = config[0] else {
        bail!("create_stylus_config did not return a handle")
    };

    let ptr = Value::I32(ZEROS as i32);
    let evm_data = call(
        &mut store,
        "programs__create_evm_data_v3",
        &[
            Value::I64(31), // arbos version
            ptr.clone(),    // block_basefee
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
    let Value::I64(evm_data) = evm_data[0] else {
        bail!("create_evm_data_v3 did not return a handle")
    };

    let module = call(
        &mut store,
        "programs__new_program",
        &[
            Value::I32(HASH as i32),
            Value::I32(CALLDATA as i32),
            Value::I32(calldata.len() as i32),
            Value::I64(config),
            Value::I64(evm_data),
            Value::I64(GAS as i64),
        ],
    )?;
    let Value::I32(module) = module[0] else {
        bail!("new_program did not return a module index")
    };
    assert_eq!(module, 1, "first linked program should be module 1");

    // user_host bought ink at the configured price and wrote it into the
    // program's metering global; reading it back proves the program really was
    // deserialized, instantiated and instrumented.
    let expected_ink = StylusConfig::new(STYLUS_VERSION, MAX_DEPTH, INK_PRICE)
        .pricing
        .gas_to_ink(Gas(GAS));
    let instance = env
        .as_ref(&store)
        .program_instance(module as usize)?
        .clone();
    let ink_left = instance
        .exports
        .get_global(STYLUS_INK_LEFT)?
        .get(&mut store);
    assert_eq!(
        ink_left,
        Value::I64(expected_ink.0 as i64),
        "ink was not set on the linked program"
    );

    // args_len round-trips the calldata user_host recorded for the program.
    let args_len = call(
        &mut store,
        "program_internal__args_len",
        &[Value::I32(module)],
    )?;
    assert_eq!(args_len[0], Value::I32(calldata.len() as i32));
    Ok(())
}
