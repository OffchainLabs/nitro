import os
import subprocess
import tempfile
import unittest
from pathlib import Path

import reth_filter_coverage

WORKFLOW = """\
          files_yaml: |
            nitro_reth:
              - 'nitro-reth/**'
              # Root crates.
              - 'crates/a/**'
            nitro_reth_bench:
              - 'nitro-reth/crates/**'
              - 'crates/a/**'
              - 'crates/b/**'
            changelog:
              - 'changelog/**.md'

      - name: Detect submodule pointer changes
        run: |
            case "$path" in sub|other) reth=true ;; esac
"""


class RethFilterCoverageTest(unittest.TestCase):
    def setUp(self):
        self.dir = tempfile.TemporaryDirectory()
        self.addCleanup(self.dir.cleanup)
        self.root = Path(self.dir.name)
        self.write(".gitmodules", '[submodule "sub"]\n\tpath = sub\n')
        self.write("Cargo.toml", '[workspace.dependencies]\nb = { path = "crates/b" }\n')
        self.write(
            "nitro-reth/Cargo.toml",
            '[workspace]\nmembers = ["bin/*"]\n'
            '[workspace.dependencies]\na = { path = "../crates/a" }\nunused = { path = "../crates/unused" }\n',
        )
        self.write(
            "nitro-reth/bin/node/Cargo.toml",
            '[dependencies]\na = { workspace = true }\n'
            '[target.\'cfg(unix)\'.dev-dependencies]\nlib = { path = "../../../sub/lib" }\n',
        )
        self.write("crates/a/Cargo.toml", "[build-dependencies]\nb = { workspace = true }\n")
        self.write("crates/b/Cargo.toml", "[dependencies]\n")
        self.write("nitro-reth/fixture/Cargo.toml", '[dependencies]\nx = { path = "../../crates/x" }\n')
        os.symlink("../contracts", self.root / "nitro-reth/contracts")
        subprocess.run(["git", "init", "-q", str(self.root)], check=True)
        subprocess.run(["git", "-C", str(self.root), "add", "-A"], check=True)

    def write(self, name, text):
        path = self.root / name
        path.parent.mkdir(parents=True, exist_ok=True)
        path.write_text(text)

    def test_inputs_follow_workspace_build_and_target_deps_and_symlinks(self):
        self.assertEqual(
            reth_filter_coverage.inputs(str(self.root)),
            {"crates/a", "crates/b", "sub/lib", "contracts"},
        )

    def test_filters_skip_comments_and_read_the_reth_case(self):
        patterns, gitlinks = reth_filter_coverage.filters(WORKFLOW)
        self.assertEqual(patterns["nitro_reth"], ["nitro-reth/**", "crates/a/**"])
        self.assertEqual(gitlinks, ["sub", "other"])

    def test_gaps_name_each_missing_filter_and_submodule(self):
        patterns, gitlinks = reth_filter_coverage.filters(WORKFLOW)
        gaps = list(reth_filter_coverage.gaps(
            str(self.root), {"crates/a", "crates/b", "sub/lib", "contracts"}, patterns, gitlinks
        ))
        self.assertEqual(gaps, [
            "contracts: missing from the nitro_reth filter",
            "contracts: missing from the nitro_reth_bench filter",
            "crates/b: missing from the nitro_reth filter",
        ])

    def test_a_later_negation_uncovers_a_path(self):
        patterns, gitlinks = reth_filter_coverage.filters(WORKFLOW)
        patterns["nitro_reth"].append("!crates/a/src/**")
        gaps = list(reth_filter_coverage.gaps(str(self.root), {"crates/a"}, patterns, gitlinks))
        self.assertEqual(gaps, ["crates/a: missing from the nitro_reth filter"])

    def test_a_single_star_stays_in_one_segment(self):
        patterns, gitlinks = reth_filter_coverage.filters(WORKFLOW)
        patterns["nitro_reth"] = ["crates/a/*"]
        gaps = list(reth_filter_coverage.gaps(str(self.root), {"crates/a"}, patterns, gitlinks))
        self.assertEqual(gaps, ["crates/a: missing from the nitro_reth filter"])

    def test_a_missing_filter_fails_loudly(self):
        with self.assertRaises(ValueError):
            reth_filter_coverage.filters(WORKFLOW.replace("nitro_reth_bench:", "renamed:"))


if __name__ == "__main__":
    unittest.main()
