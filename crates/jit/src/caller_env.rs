// Copyright 2022-2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

use caller_env::ExecEnv;
use rand::Rng;

use crate::machine::WasmEnv;

impl ExecEnv for WasmEnv {
    fn advance_time(&mut self, ns: u64) {
        self.go_state().time += ns;
    }

    fn get_time(&self) -> u64 {
        self.go_state().time
    }

    fn next_rand_u32(&mut self) -> u32 {
        self.go_state().rng.next_u32()
    }

    fn print_string(&mut self, bytes: &[u8]) {
        match String::from_utf8(bytes.to_vec()) {
            Ok(s) => eprintln!("JIT: WASM says: {s}"), // TODO: this adds too many newlines
            // since go calls this in chunks
            Err(e) => {
                let bytes = e.as_bytes();
                eprintln!("Go string {} is not valid utf8: {e:?}", hex::encode(bytes));
            }
        }
    }
}
