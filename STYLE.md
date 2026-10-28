# Style

Rules for Go and Rust code in this repository. Formatters and linters (`make fmt`, `make lint`, `cargo fmt`, `cargo clippy`) own layout, imports, and the mechanical checks. This file covers what they cannot: names, comments, and shape.

Baseline: [Effective Go](https://go.dev/doc/effective_go), [Go Code Review Comments](https://go.dev/wiki/CodeReviewComments), and the [Rust API Guidelines](https://rust-lang.github.io/api-guidelines/). This file lists only where we add to them or differ.

Applies to first-party code and to the lines you touch. Submodules keep their own conventions. Do not rewrite existing code to match.

## Shared

### Names

- Full words. `request` not `req`, `config` not `cfg`, `index` not `idx`, `statistic` not `stat`. No new abbreviations; the ones already everywhere (`ctx`, `err`, `tx`) stay.
- No one-letter names. Exceptions: loop indexes, math written as a formula (`x`, `n`, `k`), generic code (`T`, `f`), and Go receivers.
- A function or method name is verb + object: `reloadConfig`, `checkPendingTransactions`, `parseCombinedPEM`. A bare verb (`Start`, `Stop`, `Close`, `Reload`) is for generic infrastructure or a well-known interface only.
- Use `Fetch` or `Compute`, not a getter name, when the call is remote or expensive.
- An interface or trait is an agent noun made from its verb: `Fetcher`, `Provider`, `SlotReader`. No `Interface` suffix.
- Reuse existing terms. Before naming a new concept, search this repository, go-ethereum, and reth for the word already in use.

### Comments

- Default is no comment. Names and types carry the WHAT.
- Write a comment only for a WHY the reader cannot recover from the code: a hidden constraint, a surprising invariant, a workaround for a specific bug, behaviour the signature does not imply.
- This applies equally to functions, types, fields, constants, and variables. `// NewFoo returns a Foo` and `// Enable turns the poster on` are forbidden.
- `TODO(NIT-1234): ...` with a ticket. No bare `TODO`.
- Commented-out code is deleted.

### Functions

- A function body fits on one screen: 50 lines is the limit. Most functions already fit; the limit stops the rest from growing. Going over needs a reviewer OK in the PR.
- One function does one thing. If the name needs "and", split it.
- Return early.
- One way to do one thing. A new option, helper, or override that covers an existing one replaces it; migrate the callers in the same PR.
- No speculative abstraction: no interface with one implementation, no configuration for a value that never changes.

### Errors

- Handle an error once: log it or return it, never both.

## Go

- Do not repeat the package name in an identifier: `yamlconfig.Parse`, not `yamlconfig.ParseYAMLConfig`.

## Rust

- Propagate with `?`, mapping into the function's error type. No `.unwrap_or_default()` or `.unwrap_or(0)` on a `Result`.
- Nothing from `std::os::unix`; code stays cross-platform.
- Import an item and use its bare name: `HashMap::new()`, not `std::collections::HashMap::new()`. Keep the path only where the bare name would collide or mislead, such as `io::Result` and `fmt::Result`.
- A module reads top to bottom: `mod` declarations, `use` imports, constants, then types and functions with each `impl` directly below its `struct` or `enum`, and `#[cfg(test)] mod tests` last. A blank line separates each group.
