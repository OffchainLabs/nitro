// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

//! The oracle backed by the real `wavmio` host-import module.
//!
//! Nothing is linked here: this module only declares imports, and whichever
//! runner instantiates replay.wasm resolves them — the JIT with native
//! bindings (`crates/jit/src/machine.rs`), the Arbitrator with the `host-io`
//! wasm library. The ABI mirrors `wavmio/raw.go`.

use std::sync::Once;

use alloy_primitives::{Address, B256};
use nitro_arbutil::PreimageType;

use crate::{
    HaltStatus, WavmioOracle, address_from_word, target_parent_chain_block_hash_from_word,
};

// Global-state register indices, from `wavmio/higher.go`.
const IDX_LAST_BLOCKHASH: u32 = 0; // bytes32
const IDX_SEND_ROOT: u32 = 1; // bytes32
const IDX_INBOX_POSITION: u32 = 0; // u64
const IDX_POSITION_WITHIN_MESSAGE: u32 = 1; // u64

/// The most bytes a single host read returns; a shorter chunk ends the read.
const QUERY_SIZE: usize = 32;
const INITIAL_CAPACITY: usize = 128;

/// Guards wavmio access: an oracle only exists after the pre-IO checkpoint fired.
#[derive(Copy, Clone, Debug)]
pub struct HostOracle(());

impl HostOracle {
    /// Fires the `hooks.beforeFirstIO` checkpoint exactly once per-process.
    pub fn ready() -> Self {
        static FIRED: Once = Once::new();
        FIRED.call_once(|| unsafe { beforeFirstIO() });
        HostOracle(())
    }

    pub fn halt(self, status: HaltStatus) -> ! {
        unsafe { haltAndSetStatus(status as u32) }
        unreachable!("the host never returns from a halt")
    }
}

impl WavmioOracle for HostOracle {
    fn last_block_hash(&self) -> B256 {
        let mut hash = B256::ZERO;
        unsafe { getGlobalStateBytes32(IDX_LAST_BLOCKHASH, hash.as_mut_ptr()) }
        hash
    }

    fn set_last_block_hash(&mut self, hash: B256) {
        unsafe { setGlobalStateBytes32(IDX_LAST_BLOCKHASH, hash.as_ptr()) }
    }

    fn set_send_root(&mut self, root: B256) {
        unsafe { setGlobalStateBytes32(IDX_SEND_ROOT, root.as_ptr()) }
    }

    /// A missing hash panics, which traps the machine.
    fn target_parent_chain_block_hash(&self) -> B256 {
        let mut word = B256::ZERO;
        unsafe { getTargetParentChainBlockHash(word.as_mut_ptr()) }
        target_parent_chain_block_hash_from_word(word)
            .expect("the target parent-chain block hash was not set")
    }

    /// A missing or malformed address panics, which traps the machine.
    fn mel_config_address(&self) -> Address {
        let mut word = B256::ZERO;
        unsafe { getMelConfigAddress(word.as_mut_ptr()) }
        address_from_word(word).unwrap_or_else(|err| panic!("{err}"))
    }

    fn inbox_position(&self) -> u64 {
        unsafe { getGlobalStateU64(IDX_INBOX_POSITION) }
    }

    fn set_inbox_position(&mut self, pos: u64) {
        unsafe { setGlobalStateU64(IDX_INBOX_POSITION, pos) }
    }

    fn position_within_message(&self) -> u64 {
        unsafe { getGlobalStateU64(IDX_POSITION_WITHIN_MESSAGE) }
    }

    fn set_position_within_message(&mut self, pos: u64) {
        unsafe { setGlobalStateU64(IDX_POSITION_WITHIN_MESSAGE, pos) }
    }

    fn read_inbox_message(&self, msg_num: u64) -> Vec<u8> {
        read_buffer(|offset, out| unsafe { readInboxMessage(msg_num, offset, out) })
    }

    fn read_delayed_inbox_message(&self, seq_num: u64) -> Vec<u8> {
        read_buffer(|offset, out| unsafe { readDelayedInboxMessage(seq_num, offset, out) })
    }

    fn resolve_typed_preimage(&self, ty: PreimageType, hash: B256) -> Vec<u8> {
        read_buffer(|offset, out| unsafe {
            resolveTypedPreimage(u32::from(u8::from(ty)), hash.as_ptr(), offset, out)
        })
    }

    fn validate_certificate(&self, ty: PreimageType, hash: B256) -> bool {
        unsafe { validateCertificate(u32::from(u8::from(ty)), hash.as_ptr()) != 0 }
    }
}

// The import names are the wire ABI, so they keep Go's camelCase.
#[allow(non_snake_case)]
#[link(wasm_import_module = "wavmio")]
unsafe extern "C" {
    fn getGlobalStateBytes32(idx: u32, out_ptr: *mut u8);
    fn setGlobalStateBytes32(idx: u32, src_ptr: *const u8);
    fn getGlobalStateU64(idx: u32) -> u64;
    fn setGlobalStateU64(idx: u32, val: u64);
    fn getTargetParentChainBlockHash(out_ptr: *mut u8);
    fn getMelConfigAddress(out_ptr: *mut u8);
    fn readInboxMessage(msg_num: u64, offset: u32, out_ptr: *mut u8) -> u32;
    fn readDelayedInboxMessage(seq_num: u64, offset: u32, out_ptr: *mut u8) -> u32;
    fn resolveTypedPreimage(ty: u32, hash_ptr: *const u8, offset: u32, out_ptr: *mut u8) -> u32;
    fn validateCertificate(ty: u32, hash_ptr: *const u8) -> u32;
    fn haltAndSetStatus(status: u32);
}

#[allow(non_snake_case)]
#[link(wasm_import_module = "hooks")]
unsafe extern "C" {
    fn beforeFirstIO();
}

/// Drains a chunked host read into a vec, requesting `QUERY_SIZE` bytes at a
/// growing offset until the host returns a short chunk (Go's `readBuffer`).
fn read_buffer(mut read: impl FnMut(u32, *mut u8) -> u32) -> Vec<u8> {
    let mut buf = Vec::with_capacity(INITIAL_CAPACITY);
    let mut offset = 0;
    loop {
        buf.resize(offset + QUERY_SIZE, 0);
        let count = read(offset as u32, buf[offset..].as_mut_ptr()) as usize;
        debug_assert!(count <= QUERY_SIZE, "host wrote past the requested chunk");
        offset += count;
        if count < QUERY_SIZE {
            buf.truncate(offset);
            return buf;
        }
    }
}
