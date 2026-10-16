"""Fail when a quarantined test is broken in a Quarantine CI run.

A test is broken in a run when one step recorded at least two failed attempts of it and
no pass, which is gotestsum.sh failing it on its first try and again on the rerun. A
test that fails once and never reruns, such as one still running at the step's timeout,
doesn't count: a single attempt can't tell a broken test from a flaky one.

Exits 1 when a test is broken or a report is missing or unreadable, which fails the run
and lets the workflow notify Slack.
"""

import argparse
import sys
import xml.etree.ElementTree as ET
from collections import defaultdict
from pathlib import Path

from junit_failures import _failed


def step_reports(report_dir):
    """Group each step's JUnit file with the -retry.xml gotestsum.sh writes beside it."""
    steps = []
    for main in sorted(Path(report_dir).rglob("junit*.xml")):
        if main.name.endswith("-retry.xml"):
            continue
        retry = main.with_name(main.stem + "-retry.xml")
        steps.append([main, retry] if retry.exists() else [main])
    return steps


def broken_in_step(paths):
    """Return {(package, test): failure output} for the tests broken in one step."""
    fails = defaultdict(int)
    passed = set()
    output = {}
    for path in paths:
        for testcase in ET.parse(path).getroot().iter("testcase"):
            key = (testcase.get("classname") or "", testcase.get("name") or "")
            if _failed(testcase):
                fails[key] += 1
                output[key] = next(c for c in testcase if c.tag in ("failure", "error")).text or ""
            elif testcase.find("skipped") is None:
                passed.add(key)
    broken = {key for key, count in fails.items() if count >= 2 and key not in passed}
    # A parent fails whenever one of its subtests does. Only a broken name with no failed
    # subtest says what broke.
    leaves = {
        (package, name)
        for package, name in broken
        if not any(p == package and n.startswith(name + "/") for p, n in fails)
    }
    return {key: output[key] for key in leaves}


def broken_tests(report_dir):
    """Return the broken tests and a line for each report that couldn't be read."""
    broken = {}
    problems = []
    for paths in step_reports(report_dir):
        try:
            broken.update(broken_in_step(paths))
        except (OSError, ET.ParseError) as err:
            problems.append(f"Could not read {paths[0].name}: {err}")
    return broken, problems


def main(argv):
    parser = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    parser.add_argument("reports", help="directory holding the run's junit*.xml files")
    args = parser.parse_args(argv[1:])

    broken, problems = broken_tests(args.reports)
    if not step_reports(args.reports):
        problems.append("The flaky leg uploaded no JUnit reports, so no quarantined test ran.")
    for package, name in sorted(broken):
        print(f"broken: {name} ({package})")
    for problem in problems:
        print(problem)
    return 1 if broken or problems else 0


if __name__ == "__main__":
    sys.exit(main(sys.argv))
