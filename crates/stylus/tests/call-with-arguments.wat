;; Copyright 2026, Offchain Labs, Inc.
;; For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

(module
    (func $ten_arguments (param i32 i32 i32 i32 i32 i64 i64 i64 i64 i64))
    (func (export "call_with_arguments")
        (call $ten_arguments
            (i32.const 0) (i32.const 1) (i32.const 2) (i32.const 3) (i32.const 4)
            (i64.const 5) (i64.const 6) (i64.const 7) (i64.const 8) (i64.const 9)))
    (func (export "user_entrypoint") (param $args_len i32) (result i32)
        (i32.const 0))
    (memory (export "memory") 0 0))
