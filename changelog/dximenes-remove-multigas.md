### Removed
- **Breaking:** Removed multi-dimensional gas metering and the `multiGasUsed` receipt field.
- Removed metric `arb/multigas_used/total`.
- Removed metric `arb/multigas_used/unknown`.
- Removed metric `arb/multigas_used/computation`.
- Removed metric `arb/multigas_used/historygrowth`.
- Removed metric `arb/multigas_used/storageaccessread`.
- Removed metric `arb/multigas_used/storageaccesswrite`.
- Removed metric `arb/multigas_used/storagegrowth`.
- Removed metric `arb/multigas_used/singledim`.
- Removed metric `arb/multigas_used/l2calldata`.
- Removed metric `arb/multigas_used/wasmcomputation`.
### Configuration
- **Breaking:** Removed `execution.expose-multi-gas`.
- **Breaking:** Removed `blocks-reexecutor.validate-multigas`.
