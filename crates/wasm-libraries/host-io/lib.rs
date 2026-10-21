// Copyright 2021-2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

#![allow(clippy::missing_safety_doc)] // TODO: add safety docs

use core::{
    convert::TryInto,
    ops::{Deref, DerefMut, Index, RangeTo},
};

use arbutil::PreimageType;
use caller_env::{GuestPtr, MemAccess, static_caller::StaticMem};

unsafe extern "C" {
    pub fn wavm_get_globalstate_bytes32(idx: u32, ptr: *mut u8);
    pub fn wavm_set_globalstate_bytes32(idx: u32, ptr: *const u8);
    pub fn wavm_get_globalstate_u64(idx: u32) -> u64;
    pub fn wavm_set_globalstate_u64(idx: u32, val: u64);
    pub fn wavm_get_target_parent_chain_block_hash(ptr: *mut u8);
    pub fn wavm_get_mel_config_address(ptr: *mut u8);
    pub fn wavm_read_keccak_256_preimage(ptr: *mut u8, offset: usize) -> usize;
    pub fn wavm_read_sha2_256_preimage(ptr: *mut u8, offset: usize) -> usize;
    pub fn wavm_read_eth_versioned_hash_preimage(ptr: *mut u8, offset: usize) -> usize;
    pub fn wavm_read_dacertificate_preimage(ptr: *mut u8, offset: usize) -> usize;
    pub fn wavm_read_inbox_message(msg_num: u64, ptr: *mut u8, offset: usize) -> usize;
    pub fn wavm_read_delayed_inbox_message(seq_num: u64, ptr: *mut u8, offset: usize) -> usize;
    pub fn wavm_validate_certificate(ptr: *const u8, preimage_type: u8) -> u8;
    pub fn wavm_halt_and_set_finished();
    pub fn wavm_halt_and_set_yielded();
}

#[repr(C, align(256))]
struct MemoryLeaf([u8; 32]);

impl Deref for MemoryLeaf {
    type Target = [u8; 32];

    fn deref(&self) -> &[u8; 32] {
        &self.0
    }
}

impl DerefMut for MemoryLeaf {
    fn deref_mut(&mut self) -> &mut [u8; 32] {
        &mut self.0
    }
}

impl Index<RangeTo<usize>> for MemoryLeaf {
    type Output = [u8];

    fn index(&self, index: RangeTo<usize>) -> &[u8] {
        &self.0[index]
    }
}

#[unsafe(no_mangle)]
pub unsafe extern "C" fn wavmio__getGlobalStateBytes32(idx: u32, out_ptr: GuestPtr) {
    unsafe {
        let mut our_buf = MemoryLeaf([0u8; 32]);
        let our_ptr = our_buf.as_mut_ptr();
        assert_eq!(our_ptr as usize % 32, 0);
        wavm_get_globalstate_bytes32(idx, our_ptr);
        StaticMem.write_slice(out_ptr, &our_buf[..32]);
    }
}

/// Writes 32-bytes of global state
#[unsafe(no_mangle)]
pub unsafe extern "C" fn wavmio__setGlobalStateBytes32(idx: u32, src_ptr: GuestPtr) {
    unsafe {
        let mut our_buf = MemoryLeaf([0u8; 32]);
        let value = StaticMem.read_slice(src_ptr, 32);
        our_buf.copy_from_slice(&value);

        let our_ptr = our_buf.as_ptr();
        assert_eq!(our_ptr as usize % 32, 0);
        wavm_set_globalstate_bytes32(idx, our_ptr);
    }
}

/// Reads 8-bytes of global state
#[unsafe(no_mangle)]
pub unsafe extern "C" fn wavmio__getGlobalStateU64(idx: u32) -> u64 {
    unsafe { wavm_get_globalstate_u64(idx) }
}

/// Writes 8-bytes of global state
#[unsafe(no_mangle)]
pub unsafe extern "C" fn wavmio__setGlobalStateU64(idx: u32, val: u64) {
    unsafe {
        wavm_set_globalstate_u64(idx, val);
    }
}

/// Reads 32-bytes of the target parent-chain block hash for MEL.
#[unsafe(no_mangle)]
pub unsafe extern "C" fn wavmio__getTargetParentChainBlockHash(out_ptr: GuestPtr) {
    let mut our_buf = MemoryLeaf([0u8; 32]);
    let our_ptr = our_buf.as_mut_ptr();
    assert_eq!(our_ptr as usize % 32, 0);
    unsafe {
        wavm_get_target_parent_chain_block_hash(our_ptr);
    }
    StaticMem.write_slice(out_ptr, &our_buf[..32]);
}

/// Reads the MEL config address input: the address left-padded to 32 bytes.
#[unsafe(no_mangle)]
pub unsafe extern "C" fn wavmio__getMelConfigAddress(out_ptr: GuestPtr) {
    let mut our_buf = MemoryLeaf([0u8; 32]);
    let our_ptr = our_buf.as_mut_ptr();
    assert_eq!(our_ptr as usize % 32, 0);
    unsafe {
        wavm_get_mel_config_address(our_ptr);
    }
    StaticMem.write_slice(out_ptr, &our_buf[..32]);
}

/// 0 is FINISHED, 1 is YIELDED; any other value traps so it can never read as a success.
#[unsafe(no_mangle)]
pub unsafe extern "C" fn wavmio__haltAndSetStatus(status: u32) -> ! {
    unsafe {
        match status {
            0 => wavm_halt_and_set_finished(),
            1 => wavm_halt_and_set_yielded(),
            _ => {}
        }
    }
    unreachable!("invalid halt status {status}")
}

/// Reads an inbox message
#[unsafe(no_mangle)]
pub unsafe extern "C" fn wavmio__readInboxMessage(
    msg_num: u64,
    offset: usize,
    out_ptr: GuestPtr,
) -> usize {
    unsafe {
        let mut our_buf = MemoryLeaf([0u8; 32]);
        let our_ptr = our_buf.as_mut_ptr();
        assert_eq!(our_ptr as usize % 32, 0);

        let read = wavm_read_inbox_message(msg_num, our_ptr, offset);
        assert!(read <= 32);
        StaticMem.write_slice(out_ptr, &our_buf[..read]);
        read
    }
}

/// Reads a delayed inbox message
#[unsafe(no_mangle)]
pub unsafe extern "C" fn wavmio__readDelayedInboxMessage(
    msg_num: u64,
    offset: usize,
    out_ptr: GuestPtr,
) -> usize {
    unsafe {
        let mut our_buf = MemoryLeaf([0u8; 32]);
        let our_ptr = our_buf.as_mut_ptr();
        assert_eq!(our_ptr as usize % 32, 0);

        let read = wavm_read_delayed_inbox_message(msg_num, our_ptr, offset);
        assert!(read <= 32);
        StaticMem.write_slice(out_ptr, &our_buf[..read]);
        read
    }
}

/// Retrieves the preimage of the given hash.
#[unsafe(no_mangle)]
pub unsafe extern "C" fn wavmio__resolveTypedPreimage(
    preimage_type: u8,
    hash_ptr: GuestPtr,
    offset: usize,
    out_ptr: GuestPtr,
) -> usize {
    unsafe {
        let mut our_buf = MemoryLeaf([0u8; 32]);
        let hash = StaticMem.read_slice(hash_ptr, 32);
        our_buf.copy_from_slice(&hash);

        let our_ptr = our_buf.as_mut_ptr();
        assert_eq!(our_ptr as usize % 32, 0);
        let mut our_buf = MemoryLeaf([0u8; 32]);
        let hash = StaticMem.read_slice(hash_ptr, 32);
        our_buf.copy_from_slice(&hash);

        let our_ptr = our_buf.as_mut_ptr();
        assert_eq!(our_ptr as usize % 32, 0);
        let preimage_type: PreimageType =
            preimage_type.try_into().expect("unsupported preimage type");
        let preimage_reader = match preimage_type {
            PreimageType::Keccak256 => wavm_read_keccak_256_preimage,
            PreimageType::Sha2_256 => wavm_read_sha2_256_preimage,
            PreimageType::EthVersionedHash => wavm_read_eth_versioned_hash_preimage,
            PreimageType::DACertificate => wavm_read_dacertificate_preimage,
        };
        let read = preimage_reader(our_ptr, offset);
        assert!(read <= 32);
        StaticMem.write_slice(out_ptr, &our_buf[..read]);
        read
    }
}

/// Validates a DACertificate certificate, other preimage types are always valid.
#[unsafe(no_mangle)]
pub unsafe extern "C" fn wavmio__validateCertificate(preimage_type: u8, hash_ptr: GuestPtr) -> u8 {
    unsafe {
        let mut our_buf = MemoryLeaf([0u8; 32]);
        let hash = StaticMem.read_slice(hash_ptr, 32);
        our_buf.copy_from_slice(&hash);

        let our_ptr = our_buf.as_mut_ptr();
        assert_eq!(our_ptr as usize % 32, 0);

        wavm_validate_certificate(our_ptr, preimage_type)
    }
}

/// A hook called just before the first IO operation.
#[unsafe(no_mangle)]
pub unsafe extern "C" fn hooks__beforeFirstIO() {}
