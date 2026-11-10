import unittest

import cargo_reaches_nitro

RETH_MANIFEST = """
[package]
name = "arb-node"
version.workspace = true

[dependencies]
alloy-primitives = { workspace = true }
serde = { workspace = true }
"""

NITRO_MANIFEST = """
[package]
name = "arb-prover"
version = "0.1.0"

[dependencies]
serde = { workspace = true }

[target.'cfg(unix)'.dependencies]
libc = { workspace = true }
"""

ROOT = """
[workspace]
members = [{members}]

[workspace.package]
version = "0.1.5"

[workspace.dependencies]
alloy-primitives = "{alloy}"
libc = "0.2"
serde = "{serde}"

[workspace.lints.rust]
unsafe_code = "{unsafe_code}"

[profile.release]
lto = "{lto}"
"""


def root(
    members=('"crates/node"', '"crates/prover"'),
    alloy="1.0",
    serde="1.0",
    unsafe_code="warn",
    lto="thin",
):
    return ROOT.format(
        members=", ".join(members),
        alloy=alloy,
        serde=serde,
        unsafe_code=unsafe_code,
        lto=lto,
    )


def package(name, version, dependencies=(), source=True):
    lines = ["[[package]]", f'name = "{name}"', f'version = "{version}"']
    if source:
        lines.append('source = "registry+https://github.com/rust-lang/crates.io-index"')
        lines.append(f'checksum = "{name}-{version}"')
    if dependencies:
        lines.append("dependencies = [" + ", ".join(f'"{d}"' for d in dependencies) + "]")
    return "\n".join(lines) + "\n"


def lock(alloy="1.0.0", serde="1.0.0", node_alloy_entry="alloy-primitives"):
    return "\n".join(
        [
            "version = 4\n",
            package("alloy-primitives", alloy),
            package("arb-node", "0.1.5", [node_alloy_entry, "serde"], source=False),
            package("arb-prover", "0.1.0", ["libc", "serde"], source=False),
            package("libc", "0.2.0"),
            package("serde", serde),
        ]
    )


def tree(cargo_toml=None, cargo_lock=None, **extra):
    files = {
        "Cargo.toml": root() if cargo_toml is None else cargo_toml,
        "Cargo.lock": lock() if cargo_lock is None else cargo_lock,
        "crates/node/Cargo.toml": RETH_MANIFEST,
        "crates/prover/Cargo.toml": NITRO_MANIFEST,
    }
    files.update(extra)
    return lambda path: files.get(path)


class ReachesNitroTest(unittest.TestCase):
    def check(self, head, expected):
        self.assertEqual(cargo_reaches_nitro.reaches_nitro(tree(), head), expected)

    def test_bumping_a_dependency_only_reth_uses_stays_reth_only(self):
        self.check(tree(root(alloy="1.1"), lock(alloy="1.1.0")), False)

    def test_bumping_a_dependency_nitro_uses_reaches_nitro(self):
        self.check(tree(root(serde="1.1"), lock(serde="1.1.0")), True)

    def test_a_lockfile_bump_in_a_nitro_dependency_reaches_nitro(self):
        self.check(tree(cargo_lock=lock(serde="1.0.1")), True)

    def test_a_root_setting_change_reaches_nitro(self):
        self.check(tree(root(unsafe_code="deny")), True)

    def test_a_profile_change_stays_reth_only(self):
        self.check(tree(root(lto="fat")), False)

    def test_adding_a_reth_member_stays_reth_only(self):
        members = ('"crates/node"', '"crates/prover"', '"crates/rpc"')
        rpc = '[package]\nname = "arb-rpc"\nversion.workspace = true\n'
        self.check(tree(root(members), **{"crates/rpc/Cargo.toml": rpc}), False)

    def test_adding_a_nitro_member_reaches_nitro(self):
        members = ('"crates/node"', '"crates/prover"', '"crates/jit"')
        jit = '[package]\nname = "arb-jit"\nversion = "0.1.0"\n'
        self.check(tree(root(members), **{"crates/jit/Cargo.toml": jit}), True)

    def test_a_reworded_lock_entry_with_the_same_resolution_stays_reth_only(self):
        self.check(tree(cargo_lock=lock(node_alloy_entry="alloy-primitives 1.0.0")), False)

    def test_a_missing_lockfile_reaches_nitro(self):
        read = tree()
        self.check(lambda path: None if path == "Cargo.lock" else read(path), True)


if __name__ == "__main__":
    unittest.main()
