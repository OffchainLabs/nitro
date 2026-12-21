// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

//! Thin wrappers over the zkVM syscalls.

use sp1_zkvm::syscalls;

const STDOUT_FD: u32 = 1;

pub fn print_string(bytes: &[u8]) {
    syscalls::syscall_write(STDOUT_FD, bytes.as_ptr(), bytes.len());
}

pub fn exit(code: u32) -> ! {
    syscalls::syscall_halt(u8::try_from(code).unwrap_or(1))
}

pub fn dump_elf() {
    syscalls::syscall_dump_elf();
}
