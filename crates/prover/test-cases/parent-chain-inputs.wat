;; Copies both parent-chain inputs into global state slots 0 and 1, then halts. The final machine
;; hash therefore depends on exactly the two values the host installed. The pointers are
;; offsets into the wrapper's memory, where the host IO actually executes.

(import "wrapper" "get_end_parent_chain_block_hash" (func $block_hash (param i32)))
(import "wrapper" "get_mel_config_address" (func $config (param i32)))
(import "wrapper" "set_globalstate_bytes32" (func $set (param i32) (param i32)))
(import "wrapper" "halt_and_set_finished" (func $halt))

(func $entry
	(call $block_hash (i32.const 0))
	(call $config (i32.const 32))
	(call $set (i32.const 0) (i32.const 0))
	(call $set (i32.const 1) (i32.const 32))
	(call $halt)
)

(start $entry)
