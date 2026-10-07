;; Copies both parent-chain inputs into global state through the `wavmio`
;; imports. The arbitrator runs it with host_io.wasm, the JIT with its own
;; bindings; parent-chain-inputs.wat reaches the prover's built-ins directly.

(import "wavmio" "getEndParentChainBlockHash" (func $block_hash (param i32)))
(import "wavmio" "getMelConfigAddress" (func $config (param i32)))
(import "wavmio" "setGlobalStateBytes32" (func $set (param i32) (param i32)))

(memory (export "memory") 1)

(func (export "_start")
	(call $block_hash (i32.const 0))
	(call $set (i32.const 0) (i32.const 0))
	(call $config (i32.const 32))
	(call $set (i32.const 1) (i32.const 32))
)
