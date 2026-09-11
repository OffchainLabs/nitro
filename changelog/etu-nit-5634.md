### Added
- Add the `get_mel_meta_hash` host-io (opcode 0x8034) to the arbitrator, which supplies the
  MEL metadata hash to the replay machine as execution context, with the FFI setter and the
  `MelMetaHash` field on the Go validation input.

### Fixed
- Add the missing `Opcode::from_repr` inverse for `0x8033`
