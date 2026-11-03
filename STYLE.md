# Style

Rules for Go and Rust code in this repository. Formatters and linters (`make fmt`, `make lint`, `cargo +nightly fmt`, `cargo clippy --workspace`) own layout, imports, and the mechanical checks. This file covers what they cannot: names, comments, and module layout.

Baseline: Effective Go, Go Code Review Comments, and the Rust API Guidelines. This file lists only where we add to them or differ.

Applies to first-party code and to the lines you touch. Submodules keep their own conventions. Do not rewrite existing code to match.

## Comments

- Default is no comment. Names, types, and signatures already say what the code does; a comment that repeats them is noise the reader has to check against the code.
- Write a comment only for a constraint the code cannot show: an invariant the caller must uphold, an ordering requirement, a unit, a non-obvious failure mode. State the constraint: `// must be called before Start`, `// length is in bytes`.
- Never write a comment that:
  - narrates the steps the code takes: `// loop over the items`, `// return the result`, `// check if nil`
  - restates a name, type, or signature: `// NewFoo returns a Foo`, `// Enable turns the poster on`
  - explains the history of a change: bug links, root-cause notes, what the code did before. That belongs in the PR description and git history.
  - labels a section: `// Helpers`, `// Validation`
- The same rules apply to functions, types, fields, constants, and variables.
- A doc comment on an exported name or `pub` item is allowed, not required. This differs from Go Code Review Comments.
- A comment already in touched code stays unless it is no longer true.
- Commented-out code is deleted.

## Go

- Do not repeat the package name in an identifier: `yamlconfig.Parse`, not `yamlconfig.ParseYAMLConfig`.

## Rust

- Full words for new names: `request` not `req`, `config` not `cfg`, `index` not `idx`, `statistic` not `stat`. Existing abbreviations and names mirroring an upstream API (`cfg_env` for revm's `CfgEnv`) stay. A short-lived binding may be one letter when its scope makes it obvious: a closure parameter, a loop variable, an iterator chain.
- Propagate with `?`, mapping into the function's error type. No `.unwrap_or_default()` or `.unwrap_or(0)` on a `Result`.
- No `.unwrap()` outside tests. `.expect()` names the invariant that makes it safe.
- Nothing from `std::os::unix`; code stays cross-platform.
- Import an item and use its bare name: `HashMap::new()`, not `std::collections::HashMap::new()`. Keep the path only where the bare name would collide or mislead, such as `io::Result` and `fmt::Result`.
- A module reads top to bottom: `mod` declarations, `use` imports, constants, then types and functions with each `impl` directly below its `struct` or `enum`, and `#[cfg(test)] mod tests` last. A blank line separates each group.
- An error binding is `err`, not `e`, even as a closure parameter: `Err(err)`, `map_err(|err| ...)`.
