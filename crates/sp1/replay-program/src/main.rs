// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

#![cfg_attr(target_os = "zkvm", no_main)]

#[cfg(target_os = "zkvm")]
sp1_zkvm::entrypoint!(main);

use replay_program::wasm_module;

fn main() {
    let inputs = replay_io::recv::bootload_inputs();
    let (mut store, instance) = wasm_module::instantiate(inputs.wasmu);

    wasm_module::run(&mut store, &instance);

    unreachable!("replay.wasm halts inside its first wavmio call");
}

// Soft-float negation intrinsics, required to link but never invoked.
//
// SP1's rv64im target has no float hardware, so the wasmu's float ops compile to soft-float
// libcalls, which `Module::deserialize` resolves against `extern "C"` symbols in this binary
// (wasmer-vm's libcall table). Unlike the rest of the intrinsic family, the negation pair is
// missing from Rust's compiler-builtins: LLVM compiles float negation inline as a sign-bit
// flip and never calls it — which is also why `unreachable!` bodies suffice. Only the symbol
// addresses are taken, for relocation patching.
#[unsafe(no_mangle)]
pub extern "C" fn __negdf2(_x: f64) -> f64 {
    unreachable!()
}

#[unsafe(no_mangle)]
pub extern "C" fn __negsf2(_x: f32) -> f32 {
    unreachable!()
}
