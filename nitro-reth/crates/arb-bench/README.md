# arb-bench

Performance benchmarking framework for arbreth. Measures whether a code change
makes the node faster, slower, or neither — locally during development and
authoritatively in CI.

## Quick start

Run these from the repository root.

### Local microbenches (~30s)

```bash
cargo bench -p arb-bench --bench block_executor
cargo bench -p arb-bench --bench precompile_dispatch
cargo bench -p arb-bench --bench tx_decode
```

### Local ABBA (within-run baseline-vs-feature, ~2 min)

```bash
cargo run -p arb-bench --release --bin arbreth-bench -- abba \
  --preset local --iterations 2
```

`abba` runs your current branch as the "feature" and the last commit on
`main` as the "baseline" by alternating in an A-B-B-A pattern on identical
workloads. Output is a paired bootstrap 95% CI on the perf delta — robust to
laptop noise.

### Single workload run

```bash
cargo run -p arb-bench --release --bin arbreth-bench -- run \
  nitro-reth/bench/corpus/synthetic/precompile-fanout/short.json
```

Writes `nitro-reth/bench/baselines/local/synthetic__precompile-fanout__short.json`
(per-block + summary metrics) and matching CSVs.

### Bench: K fresh nodes, node-reported metrics

```bash
arbreth-bench bench --commit $(git rev-parse HEAD) --setup local \
  --synthetic nitro-reth/bench/corpus/synthetic/thousand-tx-block/short.json \
  -k 3 --arbreth-binary target/release/arb-reth
```

Runs every `--synthetic` manifest (file or directory, repeatable) `-k` times,
each on a fresh `arb-reth`, and writes `record.json`: commit, setup, date, and
per stage its inputs, the node command line and every sample with
median/min/max per metric. `--report report.md` renders it as markdown.
`<datadir>/genesis.json` in the command line is `--genesis` plus the workload's
accounts and contracts. Metrics come from `nitro-reth/bench/metrics/<stage>.json`.
A node crash fails the command and writes nothing.

### Bench: historical replay

```bash
arbreth-bench bench --commit $(git rev-parse HEAD) --setup nitro-reth-bench-replay \
  --historical-replay robinhood-mainnet --from 8000000 --count 100000 \
  --end-hash 0xf552daa0e02ad75fe09723e27f524d2cc1c6aa6e50c5f4757bda25f61549bbf8 \
  --datadir /mnt/nvme2/rh/reth --arbreth-binary target/release/arb-reth
```

Starts `arb-reth` on a datadir at block `--from` with
`nitro-reth/genesis/<chain>.json` as its chain and waits until a consensus node, started separately, has fed
it to `from + count`. That block's hash must equal `--end-hash`, otherwise no
record is written. The consensus node needs `<datadir>/jwt.hex`, any 32-byte
hex secret created before it starts (`arbreth-bench` keeps an existing file),
`--node.execution-rpc-client.url=http://127.0.0.1:38551`,
`--node.transaction-streamer.sync-till-block=<from + count>` and, offline,
`--node.dangerous.no-l1-listener=true`; it may start before `arb-reth` and
keeps feeding across repetitions. Each repetition first unwinds the datadir
to `--from` with `arb-reth stage unwind`, so the datadir stays at
`from + count` after a run. Metrics come from
`nitro-reth/bench/metrics/historical_replay.json`. SIGINT or SIGTERM stops `arb-reth`
cleanly first; after a SIGKILL the MDBX database needs `mdbx_chk -w` before
the next run.

### Compare two bench records

```bash
arbreth-bench bench-compare first.json second.json \
  --out compare.json --report report.md --labels baseline current
```

Writes both records' provenance and one entry per stage: the metric statistics
side by side when both records ran it, or which record it is only in. Metrics
present in one record only are listed the same way. Different `setup` or a
stage run twice in one record fails the command.

`--report` renders it as markdown: per stage, each median with its noise floor
and the delta, the sides named by `--labels` (`a b` by default). Thresholds
come from `nitro-reth/bench/metrics/<stage>.json`.

### Promote a bench record

```bash
nitro-reth/crates/arb-bench/scripts/promote.sh s3://nitro-reth-bench/master/<commit>.json \
  s3://nitro-reth-bench/baselines/<setup>/
```

Makes the record the baseline for `<setup>`. Under the prefix it writes
`<commit>.json`, `latest.json` (the baseline `bench-compare` runs against) and
`<commit>.compare.json`, the comparison of the previous baseline with the new
one. No report when there was no baseline; a refused comparison stops the
promotion. Only `master/` and `baselines/` records are accepted, `latest.json`
itself is not; promoting an older baseline again reverts. Runs on a bench box:
`aws` with the instance role and `arbreth-bench` on `PATH`.

### Compare two saved runs

```bash
arbreth-bench compare \
  --baseline nitro-reth/bench/baselines/main/2026-04-24-abc123.json \
  --feature  nitro-reth/bench/baselines/local/synthetic__precompile-fanout__short.json
```

### Capture from Sepolia

```bash
arbreth-bench capture \
  --rpc https://sepolia-rollup.arbitrum.io/rpc \
  --from 50000000 --to 50001000 \
  --out raw.json
arbreth-bench curate --input raw.json --out staging
```

## Architecture

- **Workload sources** — synthetic generators (in-process, no network).
- **Runner** — `InProcessRunner` drives `ArbBlockExecutor` directly. Engine-RPC
  helpers are provided for nightly validation against a running node.
- **ABBA scheduler** — `runner::abba::run_abba()` interleaves baseline and
  feature on identical workloads.
- **Bootstrap CI** — `report::compare::bootstrap_paired_delta()` produces
  paired-bootstrap 95% confidence intervals; verdict logic in
  `report::compare::compare()` and `runner::abba::decide_verdict`.
- **Rolling windows** — `metrics::rolling::build_windows()` for long-run flush /
  pruner / fragmentation visibility.

### Metric attribution

`cpu_ns` and `rss_bytes` describe the process that executes the workload:
`InProcessRunner` measures itself, `SubprocessRunner` measures the spawned
`arb-reth` node. The node's RSS is read on all platforms; its CPU time comes
from its per-process CPU clock, which is Linux-only. When that clock can't be
read, the runner logs a warning and reports `cpu_ns` as 0 rather than falling
back to the harness's own CPU time.

## Manifest schema

```json
{
  "name": "synthetic/thousand-tx-block/short",
  "category": "thousand-tx-block",
  "scale": "short",
  "arbos_version": 60,
  "chain_id": 421614,
  "corpus_version": "1.0.0",
  "messages": {
    "source": "synthetic_generator",
    "generator": "thousand_tx_block",
    "params": { "block_count": 5, "txs_per_block": 1000 }
  },
  "metrics": { "rolling_window_blocks": 1 },
  "regression": { "gate": true, "tolerance_pct": 5.0 }
}
```

`source` may be `synthetic_generator`, `frozen` (tarball), or `fresh_rpc`.

## CI workflows

- `.github/workflows/_nitro-reth-bench-pr.yml`: PR gate, ABBA x 3 over the
  `pr-gate` preset.
- `.github/workflows/nitro-reth-bench.yml`: `/bench` comment on a PR runs the
  synthetic stage on `nitro-reth-bench-synthetic`, compares against its
  baseline and updates one comment with the report. A PR that edits the
  workflow runs it too.
