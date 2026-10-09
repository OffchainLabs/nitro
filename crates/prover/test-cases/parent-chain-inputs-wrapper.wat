;; By default, arbitrator doesn't allow host IO use directly from the main module.
;; This fixes that by wrapping the host IO in this library, which then reexports it with the same name.
;; Host IO writes into the memory of this module, so parent-chain-inputs.wat passes offsets into it.

(import "env" "wavm_get_target_parent_chain_block_hash" (func $block_hash (param i32)))
(import "env" "wavm_get_mel_config_address" (func $config (param i32)))
(import "env" "wavm_set_globalstate_bytes32" (func $set (param i32) (param i32)))
(import "env" "wavm_halt_and_set_finished" (func $halt))

(memory 1)

(export "wrapper__get_target_parent_chain_block_hash" (func $block_hash))
(export "wrapper__get_mel_config_address" (func $config))
(export "wrapper__set_globalstate_bytes32" (func $set))
(export "wrapper__halt_and_set_finished" (func $halt))
