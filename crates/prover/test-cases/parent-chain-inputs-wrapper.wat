;; By default, arbitrator doesn't allow host IO use directly from the main module.
;; This wraps the parent-chain input host IO (and what parent-chain-inputs.wat needs around it), reexporting it with the same name.
;; Host IO reads and writes the memory of the module it executes in, i.e. this one, so the memory lives here
;; and parent-chain-inputs.wat passes offsets into it.

(import "env" "wavm_get_end_parent_chain_block_hash" (func $block_hash (param i32)))
(import "env" "wavm_get_mel_config_address" (func $config (param i32)))
(import "env" "wavm_set_globalstate_bytes32" (func $set (param i32) (param i32)))
(import "env" "wavm_halt_and_set_finished" (func $halt))

(memory 1)

(export "wrapper__get_end_parent_chain_block_hash" (func $block_hash))
(export "wrapper__get_mel_config_address" (func $config))
(export "wrapper__set_globalstate_bytes32" (func $set))
(export "wrapper__halt_and_set_finished" (func $halt))
