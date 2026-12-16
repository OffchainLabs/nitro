// Copyright 2024-2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

use alloc::vec::Vec;
use core::mem::{self, MaybeUninit};

use arbutil::{Bytes20, Bytes32};
use wasmer::{FromToNativeWasmType, Memory, MemoryAccessError, MemoryView, StoreMut, WasmPtr};

use crate::{Errno, GuestPtr, MemAccess};

unsafe impl FromToNativeWasmType for GuestPtr {
    type Native = i32;

    fn from_native(native: i32) -> Self {
        Self::new(u32::from_native(native))
    }

    fn to_native(self) -> i32 {
        u32::from(self).to_native()
    }
}

unsafe impl FromToNativeWasmType for Errno {
    type Native = i32;

    fn from_native(native: i32) -> Self {
        Self(u16::from_native(native))
    }

    fn to_native(self) -> i32 {
        self.0.to_native()
    }
}

impl<T> From<GuestPtr> for WasmPtr<T> {
    fn from(value: GuestPtr) -> Self {
        WasmPtr::new(value.into())
    }
}

/// Fallible access to a guest's linear memory, for hosts that answer a guest whose pointers
/// and lengths are its own: every call bounds-checks before it reserves or copies.
pub trait GuestMemory {
    fn read_slice(&self, ptr: GuestPtr, len: u32) -> Result<Vec<u8>, MemoryAccessError>;
    fn read_fixed<const N: usize>(&self, ptr: GuestPtr) -> Result<[u8; N], MemoryAccessError>;
    fn write_slice(&self, ptr: GuestPtr, data: &[u8]) -> Result<(), MemoryAccessError>;
}

impl GuestMemory for MemoryView<'_> {
    fn read_slice(&self, ptr: GuestPtr, len: u32) -> Result<Vec<u8>, MemoryAccessError> {
        // Checked before reserving, not left to the read: `len` is the guest's, and reserving
        // first would let it demand gigabytes of heap for a read that must fail anyway.
        if u64::from(ptr).saturating_add(u64::from(len)) > self.data_size() {
            return Err(MemoryAccessError::HeapOutOfBounds);
        }

        let len = len as usize;
        let mut data: Vec<MaybeUninit<u8>> = Vec::with_capacity(len);
        // SAFETY: a successful `read_uninit` initializes the whole slice it is given.
        unsafe {
            data.set_len(len);
            self.read_uninit(ptr.into(), &mut data)?;
            Ok(mem::transmute::<Vec<MaybeUninit<u8>>, Vec<u8>>(data))
        }
    }

    fn read_fixed<const N: usize>(&self, ptr: GuestPtr) -> Result<[u8; N], MemoryAccessError> {
        let mut data = [MaybeUninit::uninit(); N];
        self.read_uninit(ptr.into(), &mut data)?;
        // SAFETY: as above.
        Ok(data.map(|byte| unsafe { byte.assume_init() }))
    }

    fn write_slice(&self, ptr: GuestPtr, data: &[u8]) -> Result<(), MemoryAccessError> {
        self.write(ptr.into(), data)
    }
}

pub struct WasmerMem<'s> {
    memory: Memory,
    store: StoreMut<'s>,
}

impl<'s> WasmerMem<'s> {
    pub fn new(memory: Memory, store: StoreMut<'s>) -> Self {
        Self { memory, store }
    }

    fn view(&self) -> MemoryView<'_> {
        self.memory.view(&self.store)
    }

    pub fn read_bytes20(&self, ptr: GuestPtr) -> Bytes20 {
        self.read_fixed(ptr).into()
    }

    pub fn read_bytes32(&self, ptr: GuestPtr) -> Bytes32 {
        self.read_fixed(ptr).into()
    }

    pub fn write_bytes32(&mut self, ptr: GuestPtr, val: Bytes32) {
        self.write_slice(ptr, val.as_slice())
    }
}

impl MemAccess for WasmerMem<'_> {
    fn read_u8(&self, ptr: GuestPtr) -> u8 {
        self.read_fixed::<1>(ptr)[0]
    }
    fn read_u16(&self, ptr: GuestPtr) -> u16 {
        u16::from_le_bytes(self.read_fixed(ptr))
    }
    fn read_u32(&self, ptr: GuestPtr) -> u32 {
        u32::from_le_bytes(self.read_fixed(ptr))
    }
    fn read_u64(&self, ptr: GuestPtr) -> u64 {
        u64::from_le_bytes(self.read_fixed(ptr))
    }

    fn write_u8(&mut self, ptr: GuestPtr, x: u8) {
        self.write_slice(ptr, &[x])
    }
    fn write_u16(&mut self, ptr: GuestPtr, x: u16) {
        self.write_slice(ptr, &x.to_le_bytes())
    }
    fn write_u32(&mut self, ptr: GuestPtr, x: u32) {
        self.write_slice(ptr, &x.to_le_bytes())
    }
    fn write_u64(&mut self, ptr: GuestPtr, x: u64) {
        self.write_slice(ptr, &x.to_le_bytes())
    }

    fn read_slice(&self, ptr: GuestPtr, len: usize) -> Vec<u8> {
        let len = u32::try_from(len).expect("a guest reads at most a wasm memory's worth");
        GuestMemory::read_slice(&self.view(), ptr, len).expect("read slice")
    }

    fn read_fixed<const N: usize>(&self, ptr: GuestPtr) -> [u8; N] {
        GuestMemory::read_fixed(&self.view(), ptr).expect("read fixed bytes")
    }

    fn write_slice(&mut self, ptr: GuestPtr, data: &[u8]) {
        GuestMemory::write_slice(&self.view(), ptr, data).expect("write slice");
    }
}

pub trait HasMemory {
    fn memory(&self) -> Memory;
}

#[cfg(test)]
mod tests {
    use wasmer::{MemoryType, Store};

    use super::*;

    const PAGE_SIZE: u32 = 65536;

    fn one_page() -> (Store, Memory) {
        let mut store = Store::default();
        let memory = Memory::new(&mut store, MemoryType::new(1, Some(1), false))
            .expect("a one-page memory fits in any engine");
        (store, memory)
    }

    #[test]
    fn a_read_ending_at_the_last_byte_stays_in_bounds() {
        let (store, memory) = one_page();
        let view = memory.view(&store);
        let last_word = GuestPtr::new(PAGE_SIZE - 4);

        view.write_slice(last_word, &[1, 2, 3, 4])
            .expect("the memory's last word is writable");

        assert_eq!(
            view.read_slice(last_word, 4)
                .expect("the memory's last word is readable"),
            [1, 2, 3, 4],
        );
        assert_eq!(
            view.read_fixed::<4>(last_word)
                .expect("the memory's last word is readable"),
            [1, 2, 3, 4],
        );
    }

    #[test]
    fn a_read_past_the_last_byte_is_out_of_bounds() {
        let (store, memory) = one_page();
        let view = memory.view(&store);
        let last_word = GuestPtr::new(PAGE_SIZE - 4);

        let err = view
            .read_slice(last_word, 5)
            .expect_err("the fifth byte is past the memory's end");
        assert!(matches!(err, MemoryAccessError::HeapOutOfBounds));

        let err = view
            .read_fixed::<5>(last_word)
            .expect_err("the fifth byte is past the memory's end");
        assert!(matches!(err, MemoryAccessError::HeapOutOfBounds));
    }

    #[test]
    fn a_length_that_overflows_the_pointer_is_out_of_bounds() {
        let (store, memory) = one_page();
        let view = memory.view(&store);

        let err = view
            .read_slice(GuestPtr::new(u32::MAX), u32::MAX)
            .expect_err("the read runs past the end of the address space");
        assert!(matches!(err, MemoryAccessError::HeapOutOfBounds));
    }
}
