;; Copyright 2026, Offchain Labs, Inc.
;; For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

;; Traps immediately, so the machine halts in the Errored status
(module
    (func (export "_start")
        unreachable))
