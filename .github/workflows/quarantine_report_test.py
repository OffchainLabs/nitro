import tempfile
import unittest
from pathlib import Path

import quarantine_report

PKG = "github.com/offchainlabs/nitro/system_tests"


def testcase(name, outcome, package=PKG):
    body = {
        "pass": "",
        "fail": '<failure message="Failed">boom</failure>',
        "skip": '<skipped message="skip" />',
    }[outcome]
    return f'<testcase classname="{package}" name="{name}" time="1.0">{body}</testcase>'


def report(*cases):
    return f'<testsuites><testsuite name="{PKG}">{"".join(cases)}</testsuite></testsuites>'


class BrokenTestsTest(unittest.TestCase):
    def setUp(self):
        self.dir = tempfile.TemporaryDirectory()
        self.addCleanup(self.dir.cleanup)
        self.path = Path(self.dir.name)

    def write(self, name, *cases):
        (self.path / name).write_text(report(*cases))

    def broken(self):
        broken, problems = quarantine_report.broken_tests(self.path)
        self.assertEqual(problems, [])
        return set(broken)

    def test_fail_then_pass_is_not_broken(self):
        self.write("junit-flaky-hash.xml", testcase("TestAFlaky", "fail"), testcase("TestAFlaky", "pass"))
        self.assertEqual(self.broken(), set())

    def test_fail_and_rerun_fail_is_broken(self):
        self.write("junit-flaky-hash.xml", testcase("TestAFlaky", "fail"), testcase("TestAFlaky", "fail"))
        self.assertEqual(self.broken(), {(PKG, "TestAFlaky")})

    def test_single_failure_without_rerun_is_not_broken(self):
        self.write("junit-flaky-hash.xml", testcase("TestAFlaky", "fail"))
        self.assertEqual(self.broken(), set())

    def test_retry_file_counts_with_its_step(self):
        self.write("junit-flaky-hash.xml", testcase("TestAFlaky", "fail"))
        self.write("junit-flaky-hash-retry.xml", testcase("TestAFlaky", "fail"))
        self.assertEqual(self.broken(), {(PKG, "TestAFlaky")})

    def test_attempts_do_not_combine_across_steps(self):
        self.write("junit-flaky-hash.xml", testcase("TestAFlaky", "fail"))
        self.write("junit-flaky-path.xml", testcase("TestAFlaky", "fail"))
        self.assertEqual(self.broken(), set())

    def test_skipped_attempt_is_not_a_pass(self):
        self.write(
            "junit-flaky-hash.xml",
            testcase("TestAFlaky", "fail"), testcase("TestAFlaky", "fail"), testcase("TestAFlaky", "skip"),
        )
        self.assertEqual(self.broken(), {(PKG, "TestAFlaky")})

    def test_broken_subtest_is_reported_instead_of_its_parent(self):
        cases = [testcase("TestRunner", "fail"), testcase("TestRunner/Scenario/hash", "fail")]
        self.write("junit-flaky-systest.xml", *cases, *cases)
        self.assertEqual(self.broken(), {(PKG, "TestRunner/Scenario/hash")})

    def test_parent_failing_in_different_subtests_is_not_broken(self):
        self.write(
            "junit-flaky-systest.xml",
            testcase("TestRunner", "fail"), testcase("TestRunner/A/hash", "fail"),
            testcase("TestRunner", "fail"), testcase("TestRunner/B/hash", "fail"),
        )
        self.assertEqual(self.broken(), set())

    def test_unreadable_report_skips_only_its_step(self):
        (self.path / "junit-flaky-hash.xml").write_text("<testsuites><testsuite")
        self.write("junit-flaky-path.xml", testcase("TestAFlaky", "fail"), testcase("TestAFlaky", "fail"))
        broken, problems = quarantine_report.broken_tests(self.path)
        self.assertEqual(set(broken), {(PKG, "TestAFlaky")})
        self.assertIn("junit-flaky-hash.xml", problems[0])


class MainTest(unittest.TestCase):
    def setUp(self):
        self.dir = tempfile.TemporaryDirectory()
        self.addCleanup(self.dir.cleanup)
        self.path = Path(self.dir.name)

    def main(self):
        return quarantine_report.main(["quarantine_report.py", str(self.path)])

    def test_broken_test_fails(self):
        (self.path / "junit-flaky-hash.xml").write_text(
            report(testcase("TestAFlaky", "fail"), testcase("TestAFlaky", "fail")))
        self.assertEqual(self.main(), 1)

    def test_flaky_test_passes(self):
        (self.path / "junit-flaky-hash.xml").write_text(
            report(testcase("TestAFlaky", "fail"), testcase("TestAFlaky", "pass")))
        self.assertEqual(self.main(), 0)

    def test_no_reports_fails(self):
        self.assertEqual(self.main(), 1)


if __name__ == "__main__":
    unittest.main()
