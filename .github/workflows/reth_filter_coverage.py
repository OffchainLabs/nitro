"""Fail when _detect-changes.yml misses a Cargo path dependency or symlink target of nitro-reth.

The inputs checked are the path dependencies nitro-reth's workspace members reach, followed
through the root workspace, and the targets of symlinks under nitro-reth/. Inputs that reach
nitro-reth any other way, such as an include_str! path or a build script, stay hand-listed. An
input inside a submodule must be in the gitlinks step's reth case, because changed-files never
reports submodule bumps. Any other input must be covered by both the nitro_reth and
nitro_reth_bench filters.

Usage: reth_filter_coverage.py [repo-root]
"""

import glob
import os
import re
import subprocess
import sys
import tomllib
from fnmatch import fnmatch

WORKFLOW = ".github/workflows/_detect-changes.yml"
FILTERS = ("nitro_reth", "nitro_reth_bench")
# Dev-dependencies count because the reth suite builds them for its tests.
DEP_SECTIONS = ("dependencies", "build-dependencies", "dev-dependencies")


def _load(root, crate_dir):
    with open(os.path.join(root, crate_dir, "Cargo.toml"), "rb") as f:
        return tomllib.load(f)


def _symlinks(root):
    # Listing through git skips an untracked target/, which a directory walk would scan.
    out = subprocess.run(
        ["git", "-C", root, "ls-files", "-s", "-z", "--", "nitro-reth"],
        check=True, capture_output=True, text=True,
    ).stdout
    for entry in filter(None, out.split("\0")):
        meta, path = entry.split("\t", 1)
        if meta.startswith("120000"):
            yield path


def submodules(root):
    with open(os.path.join(root, ".gitmodules")) as f:
        return [line.split("=", 1)[1].strip() for line in f if line.strip().startswith("path")]


def _dep_sections(manifest):
    yield from (manifest.get(s, {}) for s in DEP_SECTIONS)
    for target in manifest.get("target", {}).values():
        yield from (target.get(s, {}) for s in DEP_SECTIONS)


def _path_deps(crate_dir, manifest, ws_deps, ws_dir):
    for deps in _dep_sections(manifest):
        for name, spec in deps.items():
            if not isinstance(spec, dict):
                continue
            base = crate_dir
            if spec.get("workspace"):
                spec, base = ws_deps.get(name, {}), ws_dir
            if isinstance(spec, dict) and "path" in spec:
                yield os.path.normpath(os.path.join(base, spec["path"]))


def _owning_submodule(path, subs):
    return next((s for s in subs if path == s or path.startswith(s + "/")), None)


def _members(root, ws):
    for pattern in ws.get("members", []):
        for match in sorted(glob.glob(pattern, root_dir=os.path.join(root, "nitro-reth"))):
            yield os.path.normpath(os.path.join("nitro-reth", match))


def inputs(root):
    """Returns the paths outside nitro-reth/ that nitro-reth builds from through Cargo or symlinks."""
    subs = submodules(root)
    reth_ws = _load(root, "nitro-reth").get("workspace", {})
    root_ws = _load(root, ".").get("workspace", {}).get("dependencies", {})

    found = set()
    for link in _symlinks(root):
        target = os.path.normpath(os.path.join(os.path.dirname(link), os.readlink(os.path.join(root, link))))
        if not target.startswith("nitro-reth/"):
            found.add(target)

    todo = []
    for member in _members(root, reth_ws):
        todo += _path_deps(member, _load(root, member), reth_ws.get("dependencies", {}), "nitro-reth")
    visited = set()
    while todo:
        crate_dir = todo.pop()
        if crate_dir in visited or crate_dir.startswith("nitro-reth/"):
            continue
        visited.add(crate_dir)
        if _owning_submodule(crate_dir, subs) is None:
            todo += _path_deps(crate_dir, _load(root, crate_dir), root_ws, ".")
    return found | visited


def filters(workflow_text):
    """Returns each change filter's patterns and the gitlinks step's reth case patterns."""
    patterns = {}
    current = None
    for line in workflow_text.splitlines():
        key = re.fullmatch(r" {12}([a-z_]+):", line)
        if key:
            current = key.group(1)
            patterns[current] = []
            continue
        item = re.fullmatch(r" {14}- '([^']+)'", line)
        if item and current is not None:
            patterns[current].append(item.group(1))
        elif not line.strip().startswith("#") and not re.match(r" {14}", line):
            current = None
    case = re.search(r'case "\$path" in ([^)]*)\) reth=true', workflow_text)
    gitlinks = case.group(1).split("|") if case else []
    for name in FILTERS:
        if not patterns.get(name):
            raise ValueError(f"found no patterns for the {name} filter in {WORKFLOW}")
    if not gitlinks:
        raise ValueError(f"found no reth case in the gitlinks step of {WORKFLOW}")
    return patterns, gitlinks


def _glob(pattern, path):
    # changed-files globs keep * and ? inside one path segment, unlike fnmatch.
    regex = ""
    for token in re.split(r"(\*\*/?|\*|\?)", pattern):
        if token in ("**", "**/"):
            regex += ".*"
        elif token == "*":
            regex += "[^/]*"
        elif token == "?":
            regex += "[^/]"
        else:
            regex += re.escape(token)
    return re.fullmatch(regex, path) is not None


def _matches(path, patterns):
    # changed-files applies patterns in order. A later !pattern excludes paths an earlier one matched.
    matched = False
    for pattern in patterns:
        if pattern.startswith("!"):
            if _glob(pattern[1:], path):
                matched = False
        elif _glob(pattern, path):
            matched = True
    return matched


def gaps(root, paths, patterns, gitlinks):
    subs = submodules(root)
    for path in sorted(paths):
        sub = _owning_submodule(path, subs)
        if sub is not None:
            if not any(fnmatch(sub, arm) for arm in gitlinks):
                yield f"{path}: submodule {sub} is missing from the gitlinks step's reth case"
            continue
        if os.path.isfile(os.path.join(root, path)):
            probes = [path]
        else:
            probes = [path + "/Cargo.toml", path + "/src/lib.rs"]
        for name in FILTERS:
            if not all(_matches(p, patterns[name]) for p in probes):
                yield f"{path}: missing from the {name} filter"


def main():
    root = sys.argv[1] if len(sys.argv) > 1 else "."
    with open(os.path.join(root, WORKFLOW)) as f:
        patterns, gitlinks = filters(f.read())
    problems = list(gaps(root, inputs(root), patterns, gitlinks))
    for problem in problems:
        print(problem)
    if problems:
        print(f"Add each path above to {WORKFLOW}.")
        sys.exit(1)


if __name__ == "__main__":
    main()
