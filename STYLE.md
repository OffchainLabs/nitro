# Style

This file lists the rules for Go and Rust code in this repository that no tool checks: names, comments, and module layout. `make fmt`, `make lint`, `cargo +nightly fmt`, and `cargo clippy --workspace` handle layout, imports, and the mechanical checks.

It lists only additions and differences relative to Effective Go, Go Code Review Comments, and the Rust API Guidelines.

These rules apply to first-party code and to the lines you touch. Submodules keep their own conventions. Do not rewrite existing code to match.

## Comments

Write for a person reading unfamiliar code, not for an LLM. A comment answers "why": the rationale for the code being this way instead of some other way, an invariant the caller must uphold, a unit, a non-obvious failure mode. It must not give a history lesson on the debate and context behind a decision.

Bad:

```
// In March we met to discuss whether to implement EIP-7869. It was too expensive for L3s,
// so we filed NIT-4354 and through that discussion decided on a discount off the gas
// a strict implementation would charge.
```

Good:

```
// EIP-7869 implementation deliberately diverges from the EVM spec because L3 chains
// cannot operate if nitro charges that much gas for posting calldata batches.
```

- Default to no comment. The code already shows what it does, so do not narrate steps (`// check if nil`), restate a signature (`// NewFoo returns a Foo`), or label sections (`// Helpers`).
- Do not refer to meetings, Linear tickets, or bug links; the repository has a public mirror.
- Keep an existing comment on code you touch unless it is no longer true.
- Doc comments on exported names and `pub` items are optional.

## Rust

- Use full words in new names so a reader does not decode abbreviations: `request` not `req`, `config` not `cfg`, `index` not `idx`. Existing abbreviations and names that match an upstream API (`cfg_env` for revm's `CfgEnv`) stay.
- Do not call `.unwrap()` outside tests, or `.unwrap_or_default()` and `.unwrap_or(0)` on a `Result`; they hide the error. Use `.expect()` with a message that states the invariant that makes it safe.
- Import an item and use its bare name: `HashMap::new()`, not `std::collections::HashMap::new()`. Keep the path only where the bare name would collide or mislead, such as `io::Result` and `fmt::Result`.
- Order a module so a reader knows where to look: `mod` declarations, `use` imports, constants, then types and functions, with `#[cfg(test)] mod tests` last. Put each `impl` directly below its `struct` or `enum`.
- An error binding is `err`, not `e`, even as a closure parameter: `Err(err)`, `map_err(|err| ...)`.
