### Internal
- The SP1 guest now deserializes, instantiates, and runs replay.wasm up to its first wavmio read: wasi and arbcrypto hostios are real (shared with jit via `caller-env`), the ELF dump moved into the `beforeFirstIO` hook, and block validation itself remains mocked.
