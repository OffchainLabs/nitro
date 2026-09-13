"""Read the JUnit report gotestsum.sh uses to rerun a leg's failed tests.

Prints the failed tests in a report, one `package<TAB>test` per line. Subtests
collapse to their root test, because `go test -run` selects the root and replays
the subtests under it.

Exit 3 means the report holds a failure that no test rerun can clear — a package
that failed on its own, with no test name to select. gotestsum emits one of those
for a package whose TestMain failed or whose binary died outside a test, and
rerunning the other failures would leave it unaccounted for.
"""

import sys
import xml.etree.ElementTree as ET

UNRERUNNABLE = 3


def _root_test(testcase):
    return (testcase.get("name") or "").split("/", 1)[0]


def _failed(testcase):
    return testcase.find("failure") is not None or testcase.find("error") is not None


def failed_tests(path):
    """Yield (package, root test) for each failure, or raise ValueError if one is unrerunnable."""
    root = ET.parse(path).getroot()
    seen = []
    for testcase in root.iter("testcase"):
        if not _failed(testcase):
            continue
        package = testcase.get("classname") or ""
        name = _root_test(testcase)
        if not package or not name:
            raise ValueError(f"failure with no test to rerun: classname={package!r} name={name!r}")
        if (package, name) not in seen:
            seen.append((package, name))
    return seen


def main(argv):
    if len(argv) != 2:
        print(f"usage: {argv[0]} REPORT", file=sys.stderr)
        return 2
    for package, name in failed_tests(argv[1]):
        print(f"{package}\t{name}")
    return 0


if __name__ == "__main__":
    try:
        sys.exit(main(sys.argv))
    except ValueError as err:
        print(err, file=sys.stderr)
        sys.exit(UNRERUNNABLE)
    except (OSError, ET.ParseError) as err:
        # No usable report means no retry; gotestsum.sh keeps the original failure.
        print(f"could not read report: {err}", file=sys.stderr)
        sys.exit(1)
