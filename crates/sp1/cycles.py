# Copyright 2026, Offchain Labs, Inc.
# For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
"""Per-block SP1 cycle counts: snapshot and compare.

Lightweight cycle-regression check for PRs: `measure` runs the replay runner in
simulate mode over all recorded blocks and writes a JSON snapshot; `compare`
renders the delta between two snapshots as a Markdown table for a PR comment.
"""

import argparse
import json
import os
import re
import subprocess
import sys

_CYCLES_RE = re.compile(r"\bcycles[:=] ?(\d+)")


def runner_supports_simulate(runner: str) -> bool:
    """The PR base checkout may predate the runner's simulate mode."""
    help_text = subprocess.run(
        [runner, "--help"], capture_output=True, text=True, check=False
    ).stdout
    return "simulate" in help_text


def measure(args: argparse.Namespace) -> None:
    out = args.output_dir
    runner = f"{out}/replay-runner"
    snapshot: dict = {}

    if not runner_supports_simulate(runner):
        print("runner does not support simulate mode; writing an empty snapshot")
        json.dump(snapshot, open(args.snapshot, "w"))
        return

    for name in sorted(os.listdir(args.block_inputs_dir)):
        if not name.endswith(".json"):
            continue
        block = name.removesuffix(".json")
        print(f"  measuring {block}...", flush=True)
        result = subprocess.run(
            [
                runner,
                "--program", f"{out}/dumped_replay_wasm.elf",
                "--stylus-compiler-program", f"{out}/stylus-compiler-program.elf",
                "--block-file", f"{args.block_inputs_dir}/{name}",
                "--mode", "simulate",
                *(["--stylus-version", str(args.stylus_version)] if args.stylus_version else []),
            ],
            capture_output=True,
            text=True,
            env={
                **os.environ,
                "RUST_LOG": "info",
                # Normally exported by the sp1 Makefile; the CI comparison job invokes the runner directly.
                "SP1_ZKVM_MAX_MEMORY": os.environ.get(
                    "SP1_ZKVM_MAX_MEMORY", "1099511627776"
                ),
            },
        )
        combined = result.stdout + result.stderr
        if result.returncode != 0:
            # Blocks reaching beyond the ported host API trap on an import stub (today: the
            # stylus `programs` namespace). Skip them — they rejoin the table once ported —
            # and `compare` renders the missing rows as n/a. Any other failure is real.
            if "stub import" in combined:
                print(f"  {block}: skipped, trips an import stub")
                continue
            print(combined, file=sys.stderr)
            sys.exit(f"ERROR: runner failed on {block}")
        cycles = _CYCLES_RE.findall(combined)
        if not cycles:
            print(combined, file=sys.stderr)
            sys.exit(f"ERROR: no cycle count reported for {block}")
        # The last match is the block reexecution (earlier ones, if any, are in-SP1 stylus compilations).
        snapshot[block] = int(cycles[-1])

    json.dump(snapshot, open(args.snapshot, "w"), indent=2)
    print(f"snapshot written to {args.snapshot}")


def compare(args: argparse.Namespace) -> None:
    base: dict = json.load(open(args.base))
    head: dict = json.load(open(args.head))

    lines = ["<!-- sp1-cycles-comment -->", "## SP1 cycles per block", ""]
    if not base:
        lines.append("_No baseline: the base branch runner predates simulate mode._")
        lines.append("")
        lines.append("| block | head |")
        lines.append("|---|---:|")
        for block, cycles in sorted(head.items()):
            lines.append(f"| {block} | {cycles:,} |")
    else:
        lines.append("| block | base | head | Δ |")
        lines.append("|---|---:|---:|---:|")
        for block in sorted(base.keys() | head.keys()):
            b, h = base.get(block), head.get(block)
            if b is None or h is None:
                delta = "n/a"
            else:
                delta = f"{(h - b) / b:+.2%}" if b else "n/a"
            fmt = lambda v: f"{v:,}" if v is not None else "—"
            lines.append(f"| {block} | {fmt(b)} | {fmt(h)} | {delta} |")

    output = "\n".join(lines) + "\n"
    open(args.output, "w").write(output)
    print(output)


def main() -> None:
    ap = argparse.ArgumentParser(description=__doc__)
    sub = ap.add_subparsers(dest="command", required=True)

    m = sub.add_parser("measure", help="Snapshot per-block cycle counts to JSON.")
    m.add_argument("--output-dir", required=True, help="SP1 artifacts dir (target/sp1)")
    m.add_argument("--block-inputs-dir", required=True)
    m.add_argument("--snapshot", required=True, help="Output JSON path")
    m.add_argument("--stylus-version", type=int, help="Stylus version the runner compiles programs at")
    m.set_defaults(func=measure)

    c = sub.add_parser("compare", help="Render the delta of two snapshots as Markdown.")
    c.add_argument("--base", required=True)
    c.add_argument("--head", required=True)
    c.add_argument("--output", required=True, help="Output Markdown path")
    c.set_defaults(func=compare)

    args = ap.parse_args()
    args.func(args)


if __name__ == "__main__":
    main()
