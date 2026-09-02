// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

//! Hosting of the AOT-compiled replay.wasm inside the zkVM.

use wasmer::{
    Engine, ExternType, Function, Imports, Instance, Module, RuntimeError, Store,
    sys::NativeEngineExt,
};

/// Deserializes the AOT-compiled replay.wasm and instantiates it against the host API.
pub fn instantiate(wasmu: &'static [u8]) -> (Store, Instance) {
    let mut store = Store::new(Engine::headless());
    let wasmu = bytes::Bytes::from_static(wasmu);
    let module = unsafe { Module::deserialize(&store, wasmu) }.expect("deserialize wasmu");
    let imports = build_imports(&mut store, &module);
    let instance = Instance::new(&mut store, &module, &imports).expect("instantiate wasmu");
    (store, instance)
}

pub fn run(store: &mut Store, instance: &Instance) {
    let start = instance.exports.get_function("_start").expect("_start export");
    start.call(store, &[]).expect("run replay.wasm");
}

/// Builds the host API for replay.wasm: currently stub imports that trap when called.
fn build_imports(store: &mut Store, module: &Module) -> Imports {
    let mut imports = Imports::new();
    for import in module.imports() {
        let ExternType::Function(func_ty) = import.ty() else {
            panic!("unsupported non-function import: {import:?}");
        };
        let name = format!("{}::{}", import.module(), import.name());
        let stub = Function::new(store, func_ty, move |_args| {
            Err(RuntimeError::new(format!(
                "unexpected call to stub import {name}"
            )))
        });
        imports.define(import.module(), import.name(), stub);
    }
    imports
}
