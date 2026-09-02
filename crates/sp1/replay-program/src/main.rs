// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

#![cfg_attr(target_os = "zkvm", no_main)]

#[cfg(target_os = "zkvm")]
sp1_zkvm::entrypoint!(main);

use replay_io::recv::ValidationPayload;
use validation::ValidationInput;

use wasmer::{Engine, Module, Store, sys::NativeEngineExt};

fn main() {
    let inputs = replay_io::recv::bootload_inputs();
    let wasmu = bytes::Bytes::from_static(inputs.wasmu);

    let store = Store::new(Engine::headless());
    let _module = unsafe { Module::deserialize(&store, wasmu) }.expect("deserialize wasmu");

    sp1_zkvm::syscalls::syscall_dump_elf();

    match replay_io::recv::validation_payload() {
        ValidationPayload::Bootload => sp1_zkvm::syscalls::syscall_halt(0),
        ValidationPayload::Input(payload) => {
            let input = ValidationInput::from_bytes(payload).expect("parse validation input");
            println!(
                "Validation MOCKED with hash 0x{}",
                hex::encode(input.large_globals[0])
            );
        }
    }
}
