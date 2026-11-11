"""Print whether a change to the root Cargo.toml or Cargo.lock reaches a Nitro crate.

Nitro and Nitro Reth share one Cargo workspace, so a Nitro Reth PR that adds or bumps a
dependency edits the same root files a Nitro change would. Nitro Reth crates inherit the
workspace version and every other member is a Nitro crate. A change reaches Nitro when it
touches a root setting other than the member list, the workspace version, the workspace
dependencies or the build profiles. It also reaches Nitro when it adds or removes a Nitro member, changes a
workspace dependency a Nitro member uses, or changes a locked package a Nitro member
depends on.

Prints true or false. Anything it cannot read counts as reaching Nitro.
"""

import argparse
import copy
import subprocess
import sys
import tomllib

DEPENDENCY_TABLES = ("dependencies", "dev-dependencies", "build-dependencies")


def git_reader(rev):
    def read(path):
        result = subprocess.run(
            ["git", "show", f"{rev}:{path}"], capture_output=True, text=True
        )
        return result.stdout if result.returncode == 0 else None

    return read


def load(read, path):
    text = read(path)
    return None if text is None else tomllib.loads(text)


def nitro_members(read, root):
    members = {}
    for path in root.get("workspace", {}).get("members", []):
        manifest = load(read, f"{path}/Cargo.toml")
        if manifest is None:
            raise LookupError(f"missing manifest for member {path}")
        package = manifest["package"]
        if package.get("version") == {"workspace": True}:
            continue
        members[package["name"]] = manifest
    return members


def dependency_tables(manifest):
    for name in DEPENDENCY_TABLES:
        yield manifest.get(name, {})
    for target in manifest.get("target", {}).values():
        for name in DEPENDENCY_TABLES:
            yield target.get(name, {})


def workspace_dependencies_used(manifests):
    used = set()
    for manifest in manifests:
        for table in dependency_tables(manifest):
            for key, spec in table.items():
                if isinstance(spec, dict) and spec.get("workspace"):
                    used.add(key)
    return used


def root_settings(root):
    settings = copy.deepcopy(root)
    workspace = settings.get("workspace", {})
    workspace.pop("members", None)
    workspace.pop("dependencies", None)
    workspace.get("package", {}).pop("version", None)
    settings.pop("profile", None)
    return settings


def changed_keys(base, head):
    return {key for key in base.keys() | head.keys() if base.get(key) != head.get(key)}


def locked_closure(lock, roots):
    """Map each package a root depends on to its checksum and resolved dependencies."""
    by_name = {}
    for package in lock.get("package", []):
        by_name.setdefault(package["name"], []).append(package)

    def key(package):
        return (package["name"], package["version"], package.get("source"))

    def resolve(entry):
        name, *rest = entry.split(" ")
        candidates = by_name.get(name, [])
        if rest:
            candidates = [c for c in candidates if c["version"] == rest[0]]
        if len(rest) > 1:
            source = rest[1].strip("()")
            candidates = [c for c in candidates if c.get("source") == source]
        if len(candidates) != 1:
            raise LookupError(f"cannot resolve locked dependency {entry}")
        return candidates[0]

    stack = [
        package
        for name in roots
        for package in by_name.get(name, [])
        if "source" not in package
    ]
    closure = {}
    while stack:
        package = stack.pop()
        if key(package) in closure:
            continue
        dependencies = [resolve(entry) for entry in package.get("dependencies", [])]
        closure[key(package)] = (
            package.get("checksum"),
            tuple(sorted(key(dependency) for dependency in dependencies)),
        )
        stack.extend(dependencies)
    return closure


def reaches_nitro(read_base, read_head):
    base_root = load(read_base, "Cargo.toml")
    head_root = load(read_head, "Cargo.toml")
    if base_root is None or head_root is None:
        return True
    if root_settings(base_root) != root_settings(head_root):
        return True

    base_members = nitro_members(read_base, base_root)
    head_members = nitro_members(read_head, head_root)
    if base_members.keys() != head_members.keys():
        return True

    changed = changed_keys(
        base_root.get("workspace", {}).get("dependencies", {}),
        head_root.get("workspace", {}).get("dependencies", {}),
    )
    used = workspace_dependencies_used([*base_members.values(), *head_members.values()])
    if changed & used:
        return True

    base_lock = load(read_base, "Cargo.lock")
    head_lock = load(read_head, "Cargo.lock")
    if base_lock is None or head_lock is None:
        return True
    return locked_closure(base_lock, base_members) != locked_closure(
        head_lock, head_members
    )


def main():
    parser = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    parser.add_argument("base", help="commit the change is compared against")
    parser.add_argument("head", help="commit with the change")
    args = parser.parse_args()
    try:
        result = reaches_nitro(git_reader(args.base), git_reader(args.head))
    except (LookupError, KeyError, tomllib.TOMLDecodeError) as err:
        print(f"treating the Cargo change as reaching Nitro: {err}", file=sys.stderr)
        result = True
    print("true" if result else "false")


if __name__ == "__main__":
    main()
