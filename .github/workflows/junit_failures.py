"""Read and reconcile the JUnit reports gotestsum.sh uses to rerun failed tests.

Default mode prints the failed tests in a report, one `package<TAB>test` per line.
Subtests collapse to their root test, because `go test -run` selects the root and
replays the subtests under it.

Exit 3 means the report holds a failure that no test rerun can clear — a package
that failed on its own, with no test name to select. gotestsum emits one of those
for a package whose TestMain failed or whose binary died outside a test, and
rerunning the other failures would leave it unaccounted for.

`--reconcile ORIGINAL RETRY` clears the failures in ORIGINAL that RETRY records as
passing, so a leg the retry recovered does not ship a report claiming otherwise.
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


def passed_tests(path):
    """Return the (package, root test) pairs the report shows passing.

    A skipped test is not a passing one, so it does not clear the failure it had
    on the first run.
    """
    root = ET.parse(path).getroot()
    return {
        (testcase.get("classname") or "", _root_test(testcase))
        for testcase in root.iter("testcase")
        if not _failed(testcase) and testcase.find("skipped") is None
    }


def reconcile(original, retry):
    """Drop the failures in `original` that `retry` shows passing."""
    passed = passed_tests(retry)
    tree = ET.parse(original)
    total = 0
    for testsuite in tree.getroot().iter("testsuite"):
        cleared = 0
        for testcase in testsuite.iter("testcase"):
            if not _failed(testcase):
                continue
            if (testcase.get("classname") or "", _root_test(testcase)) not in passed:
                continue
            for child in list(testcase):
                if child.tag in ("failure", "error"):
                    testcase.remove(child)
            cleared += 1
        if cleared:
            failures = int(testsuite.get("failures") or 0)
            testsuite.set("failures", str(max(0, failures - cleared)))
            total += cleared
    tree.write(original, encoding="UTF-8", xml_declaration=True)
    print(f"cleared {total} recovered failure(s) from {original}")


def main(argv):
    if len(argv) == 4 and argv[1] == "--reconcile":
        reconcile(argv[2], argv[3])
        return 0
    if len(argv) != 2:
        print(f"usage: {argv[0]} REPORT | {argv[0]} --reconcile ORIGINAL RETRY", file=sys.stderr)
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
