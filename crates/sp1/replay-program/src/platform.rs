// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

//! Thin wrappers over the zkVM syscalls.

use sp1_zkvm::syscalls;

pub fn print_string(fd: u32, bytes: &[u8]) {
    syscalls::syscall_write(fd, bytes.as_ptr(), bytes.len());
}

pub fn exit(code: u32) -> ! {
    syscalls::syscall_halt(code as u8)
}

pub fn dump_elf() {
    syscalls::syscall_dump_elf();
}
