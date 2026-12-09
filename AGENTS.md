# AGENTS.md

Guidance for coding agents working in this repository. Names, comments, and module layout follow the style rules:

@STYLE.md

## Common pitfalls

- Building the Go code requires the contract Go bindings. If the build fails with missing packages under `solgen`, run `make contracts` first.
- Linking native nitro-reth binaries (tests included) requires the prebuilt brotli static libs. If the build fails with `could not find native static library brotlienc-static`, run `./scripts/build-brotli.sh -l` (needs cmake) from the repo root first.
- Running system tests (`system_tests/`) requires building test dependencies first. Run `make test-go-deps` before running them. See `system_tests/README.md` for choosing the external L1 fork and geth binary.
- New system tests go in `system_tests/v2/`, except the cases `system_tests/README.md` names. Read `system_tests/v2/AGENTS.md` before working there.
- The `go-ethereum/` submodule is a separate repository with its own conventions. Read `go-ethereum/AGENTS.md` before working there.

## Metrics

- A metric name ends with its kind as the last path segment: `counter`, `gauge`, `histogram`, or `timer`. Example: `arb/sequencer/pending/replaced/counter`.
- Ignore the metrics already there. They predate this guidance.

## Changelog fragments

Every PR adds one new file to `changelog/`, named `<author>-<issue-or-slug>.md`. Never edit an existing fragment.

Exception: a PR that only touches Nitro Reth (its crates, binaries, genesis files, docs, and workflows, plus any root Cargo.toml and Cargo.lock changes) needs no fragment. It is not released yet, and CI skips the check.

```
### <Section>
- <What the change means to someone reading release notes>
```

- Ignore the fragments already there. They predate this guidance.
- One bullet per PR, in any section, under 100 characters. No mechanism, no detail.
- Extra bullets only for configuration items and metrics: one per added, changed, or removed item. Backtick their names.
- A change that breaks an interface leads with `**Breaking:**`.
- Sections: `Security`, `Configuration`, `Added`, `Changed`, `Deprecated`, `Removed`, `Fixed`, `Internal`, `Ignored`.
- `Configuration`: configuration items.
- `Changed`: the behavior worked as intended and now works differently.
- `Deprecated`: names the replacement and the release that removes it.
- `Fixed`: the old behavior was a bug.
- `Internal`: major features not yet released.
- `Ignored`: CI or docs changes.
