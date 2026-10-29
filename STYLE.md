# Style

Rules for Go and Rust code in this repository. Formatters and linters (`make fmt`, `make lint`, `cargo fmt`, `cargo clippy`) own layout, imports, and the mechanical checks. This file covers what they cannot: names, comments, and shape.

Baseline: Effective Go, Go Code Review Comments, and the Rust API Guidelines. This file lists only where we add to them or differ.

Applies to first-party code and to the lines you touch. Submodules keep their own conventions. Do not rewrite existing code to match.

## Comments

- Default is no comment. Names, types, and signatures already say what the code does; a comment that repeats them is noise the reader has to check against the code.
- Write a comment only for a constraint the code cannot show: an invariant the caller must uphold, an ordering requirement, a unit, a non-obvious failure mode. State the constraint: `// must be called before Start`, `// length is in bytes`.
- Never write a comment that:
  - narrates the steps the code takes: `// loop over the items`, `// return the result`, `// check if nil`
  - restates a name, type, or signature: `// NewFoo returns a Foo`, `// Enable turns the poster on`
  - explains the rationale, history, or justification of a change: why a value was chosen, bug links, root-cause notes. That belongs in the PR description and git history.
  - labels a section: `// Helpers`, `// Validation`
- The same rules apply to functions, types, fields, constants, and variables.
- A comment already in touched code stays unless the constraint it states is gone.
- Commented-out code is deleted.

## Go

- Do not repeat the package name in an identifier: `yamlconfig.Parse`, not `yamlconfig.ParseYAMLConfig`.
- A doc comment on an exported name is allowed, not required. This differs from Go Code Review Comments.

## Rust

- Full words. `request` not `req`, `config` not `cfg`, `index` not `idx`, `statistic` not `stat`. No new abbreviations; the ones already everywhere (`ctx`, `err`, `tx`) stay.
- Propagate with `?`, mapping into the function's error type. No `.unwrap_or_default()` or `.unwrap_or(0)` on a `Result`.
- Nothing from `std::os::unix`; code stays cross-platform.
- Import an item and use its bare name: `HashMap::new()`, not `std::collections::HashMap::new()`. Keep the path only where the bare name would collide or mislead, such as `io::Result` and `fmt::Result`.
- A module reads top to bottom: `mod` declarations, `use` imports, constants, then types and functions with each `impl` directly below its `struct` or `enum`, and `#[cfg(test)] mod tests` last. A blank line separates each group.
- An error binding is `err`, not `e`: `Err(err)`, `map_err(|err| ...)`.
