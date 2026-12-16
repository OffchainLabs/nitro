"""Read the JUnit report gotestsum.sh uses to rerun a leg's failed tests.

Prints the failed tests in a report, one `package<TAB>test` per line. Subtests
collapse to their root test, because `go test -run` selects the root and replays
the subtests under it.

Exit 3 means the report holds a failure no test rerun can clear, which takes three
shapes. A package that failed on its own has no test name to select, which is what
gotestsum emits when a TestMain fails or a binary dies outside a test. A test that
panicked, or one still running when the run ended, means the binary really died.
Tests that never started are then missing from the report, so rerunning the rest
proves nothing.
"""

import re
import sys
import xml.etree.ElementTree as ET

UNRERUNNABLE = 3

# A go panic opens at column zero, where a test's own output is indented.
PANIC_LINE = re.compile(r"^panic: ", re.MULTILINE)


def _root_test(testcase):
    return (testcase.get("name") or "").split("/", 1)[0]


def _failed(testcase):
    return testcase.find("failure") is not None or testcase.find("error") is not None


def _never_finished(testcase):
    """Report whether gotestsum recorded the test as still running when the run ended.

    Such a test gets an elapsed time of -1ns, which the report renders as
    "-0.000000". Read the sign off the string, because float("-0.000000") < 0 is False.
    """
    return (testcase.get("time") or "").strip().startswith("-")


def _panicked(testcase):
    """Report whether the test's recorded output holds a go panic.

    Only a failed test's output reaches the report, so a passing test that merely
    printed the prefix leaves nothing here to match.
    """
    return any(
        PANIC_LINE.search(child.text or "")
        for child in testcase
        if child.tag in ("failure", "error")
    )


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
        if _never_finished(testcase):
            raise ValueError(f"{package} {name} was still running when the run ended")
        if _panicked(testcase):
            raise ValueError(f"{package} {name} panicked, so the rest of its package never ran")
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
