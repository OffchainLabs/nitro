# Contributing to Arbitrum Reth

Thanks for your interest in contributing to Arbitrum Reth.

## Getting Started

```bash
git clone --recurse-submodules https://github.com/OffchainLabs/nitro.git
cd nitro
cargo check --workspace
cargo test --workspace --exclude arb-jit --exclude arb-prover --exclude arb-stylus-native \
  --exclude arb-util --exclude arb-validation --exclude arb-validator
```

**Requirements:** Rust 1.99+, clang, cmake

## Development Workflow

1. Fork the repository and create a feature branch
2. Make your changes
3. Run all checks from the repository root. The excluded crates' tests need the
   Nitro wasm build, which `make test-rust` sets up:
   ```bash
   cargo +nightly fmt                                       # format
   cargo clippy --workspace --all-targets -- -D warnings    # lint
   cargo test --workspace --exclude arb-jit --exclude arb-prover --exclude arb-stylus-native \
     --exclude arb-util --exclude arb-validation --exclude arb-validator   # test
   RUSTDOCFLAGS="-D warnings" cargo doc --workspace --no-deps   # docs
   ```
4. Open a pull request against `master`

## Code Standards

- Use `alloy-primitives` types (`Address`, `B256`, `U256`) - not raw `[u8; 32]`
- Use `thiserror` for error types
- Use `#[derive(Debug, Clone)]` on structs
- No `unwrap()` in library code - use `?` and proper error types
- Document public APIs with doc comments
- Follow existing reth patterns for crate and module structure

## Pull Requests

- Open an issue before starting work on larger changes
- Keep PRs focused - one logical change per PR
- Include a clear description of what changed and why
- Ensure CI passes before requesting review

## Reporting Issues

- **Bugs:** Open a GitHub issue with reproduction steps
- **Security vulnerabilities:** See [SECURITY.md](SECURITY.md) - do not file a public issue

## License

By contributing, you agree that your contributions will be licensed under the [Business Source License 1.1](../../LICENSE.md).
