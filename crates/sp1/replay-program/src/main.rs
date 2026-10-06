// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

#![cfg_attr(target_os = "zkvm", no_main)]

#[cfg(target_os = "zkvm")]
sp1_zkvm::entrypoint!(main);

use replay_program::wasm_module::WasmModule;

fn main() {
    let inputs = replay_io::recv::bootload_inputs();
    WasmModule::instantiate(inputs.wasmu).run();
    unreachable!("replay.wasm halts inside proc_exit, or inside the bootload sentinel read");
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

/// C allocator shims, bridging brotli's C code to Rust's global allocator.
///
/// The arbcompress hostios link brotli's C static libs, whose default allocator calls libc's
/// `malloc`/`calloc`/`free` (plus `exit` on allocation failure) — and the bare-metal guest has no
/// libc, so this binary must provide the symbols itself. The scope is exactly what the linker
/// demands: brotli never references `realloc`. Since C's `free` does not pass a size while Rust's
/// `dealloc` requires the layout, each allocation is prefixed with an 8-byte size header.
#[cfg(target_os = "zkvm")]
mod c_allocator_shims {
    use std::alloc::{Layout, alloc, alloc_zeroed, dealloc};

    const HEADER_SIZE: usize = 8;

    unsafe fn alloc_with_header(size: usize, zeroed: bool) -> *mut u8 {
        if size == 0 {
            return std::ptr::null_mut();
        }
        let Ok(layout) = Layout::from_size_align(size + HEADER_SIZE, HEADER_SIZE) else {
            return std::ptr::null_mut();
        };
        let ptr = unsafe {
            if zeroed {
                alloc_zeroed(layout)
            } else {
                alloc(layout)
            }
        };
        if ptr.is_null() {
            return std::ptr::null_mut();
        }
        unsafe {
            *(ptr as *mut usize) = size;
            ptr.add(HEADER_SIZE)
        }
    }

    /// void* malloc(size_t size)
    #[unsafe(no_mangle)]
    pub extern "C" fn malloc(size: usize) -> *mut u8 {
        unsafe { alloc_with_header(size, false) }
    }

    /// void* calloc(size_t nmemb, size_t size)
    #[unsafe(no_mangle)]
    pub extern "C" fn calloc(nmemb: usize, size: usize) -> *mut u8 {
        match nmemb.checked_mul(size) {
            Some(total) => unsafe { alloc_with_header(total, true) },
            None => std::ptr::null_mut(),
        }
    }

    /// void free(void* ptr)
    ///
    /// # Safety
    /// `ptr` must be null or a pointer returned by [`malloc`]/[`calloc`] that has not been freed
    /// yet.
    #[unsafe(no_mangle)]
    pub unsafe extern "C" fn free(ptr: *mut u8) {
        if ptr.is_null() {
            return;
        }
        unsafe {
            let header_ptr = ptr.sub(HEADER_SIZE);
            let size = *(header_ptr as *const usize);
            let layout = Layout::from_size_align_unchecked(size + HEADER_SIZE, HEADER_SIZE);
            dealloc(header_ptr, layout);
        }
    }

    /// void exit(int status)
    #[unsafe(no_mangle)]
    pub extern "C" fn exit(status: i32) -> ! {
        panic!("C code called exit({status})");
    }
}
