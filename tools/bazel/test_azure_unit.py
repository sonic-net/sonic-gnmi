import json
from pathlib import Path
import tempfile
import unittest
from unittest import mock

import azure_unit


class AzureUnitReportsTest(unittest.TestCase):
    def test_publishes_actual_cases_logs_and_source_relative_coverage(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            junit = root / "test.xml"
            junit.write_text(
                '<testsuites><testsuite name="example" tests="3" failures="1">'
                '<testcase name="TestPass" time="0.1"/>'
                '<testcase name="TestFail"><failure>wrong answer</failure></testcase>'
                '<testcase name="TestSkip"><skipped/></testcase>'
                '</testsuite></testsuites>'
            )
            log = root / "test.log"
            log.write_text("actual Go test output\n")
            lcov = root / "coverage.dat"
            lcov.write_text(
                "SF:internal/hash/hash.go\nDA:10,2\nDA:11,0\nend_of_record\n"
                "SF:internal/hash/hash.go\nDA:10,1\nend_of_record\n"
                "SF:internal/hash/other.go\nDA:12,1\nend_of_record\n"
            )
            events = root / "events.json"
            events.write_text(json.dumps({
                "id": {"testResult": {"label": "//internal/hash:hash_test"}},
                "testResult": {"status": "FAILED", "testActionOutput": [
                    {"name": "test.xml", "uri": junit.as_uri()},
                    {"name": "test.log", "uri": log.as_uri()},
                ]},
            }) + "\n")
            reports = root / "reports"
            reports.mkdir()
            azure_unit.publish_tests(events, reports, ["//internal/hash:hash_test"])
            result = azure_unit.read_xml(reports / "junit-pure.xml")
            self.assertEqual(
                [case.attrib["name"] for case in result.iter("testcase")],
                ["TestPass", "TestFail", "TestSkip"],
            )
            self.assertEqual(result.find(".//failure").text, "wrong answer")
            self.assertEqual(
                (reports / "bazel-unit/internal/hash/hash_test/test.log").read_text(),
                log.read_text(),
            )
            azure_unit.publish_coverage(lcov, reports / "coverage-pure.xml", root)
            coverage = azure_unit.read_xml(reports / "coverage-pure.xml")
            self.assertAlmostEqual(float(coverage.attrib["line-rate"]), 2 / 3)
            self.assertEqual(len(coverage.findall(".//package")), 1)
            self.assertEqual(
                coverage.find(".//class").attrib["filename"], "internal/hash/hash.go",
            )
            self.assertEqual(
                [line.attrib for line in coverage.findall(".//line")],
                [
                    {"number": "10", "hits": "3"},
                    {"number": "11", "hits": "0"},
                    {"number": "12", "hits": "1"},
                ],
            )

    def test_rejects_empty_xml_and_missing_current_run_results(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            junit = root / "test.xml"
            junit.write_text("<testsuites/>")
            events = root / "events.json"
            events.write_text(json.dumps({
                "id": {"testResult": {"label": "//internal/hash:hash_test"}},
                "testResult": {"testActionOutput": [
                    {"name": "test.xml", "uri": junit.as_uri()},
                ]},
            }) + "\n")
            with self.assertRaisesRegex(ValueError, "individual Go test cases"):
                azure_unit.publish_tests(events, root, ["//internal/hash:hash_test"])
            self.assertFalse((root / "junit-pure.xml").exists())
            events.write_text("")
            with self.assertRaisesRegex(ValueError, "Missing test results"):
                azure_unit.publish_tests(events, root, ["//internal/hash:hash_test"])

    def test_rejects_empty_or_invalid_coverage(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            lcov = root / "coverage.dat"
            for content in ("", "SF:internal/hash/hash.go\nDA:invalid\n"):
                with self.subTest(content=content):
                    lcov.write_text(content)
                    with self.assertRaises(ValueError):
                        azure_unit.publish_coverage(lcov, root / "coverage.xml", root)
                    self.assertFalse((root / "coverage.xml").exists())

    def test_rejects_report_doctypes_before_expanding_entities(self):
        declarations = (
            '<!DOCTYPE testsuite [<!ENTITY value "expanded">]>',
            '<!DOCTYPE testsuite SYSTEM "file:///not-a-report-input">',
        )
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            junit = root / "test.xml"
            events = root / "events.json"
            events.write_text(json.dumps({
                "id": {"testResult": {"label": "//internal/hash:hash_test"}},
                "testResult": {"testActionOutput": [
                    {"name": "test.xml", "uri": junit.as_uri()},
                ]},
            }) + "\n")
            for declaration in declarations:
                for encoding in ("utf-8", "utf-16"):
                    with self.subTest(declaration=declaration, encoding=encoding):
                        junit.write_bytes(
                            (declaration + '<testsuite><testcase name="Test"/></testsuite>')
                            .encode(encoding)
                        )
                        with self.assertRaisesRegex(ValueError, "DOCTYPE"):
                            azure_unit.publish_tests(events, root, ["//internal/hash:hash_test"])

    def test_failed_execution_keeps_junit_but_removes_stale_coverage(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            reports = root / "test-results"
            reports.mkdir()
            for name in ("junit-pure.xml", "coverage-pure.xml", "coverage-pure.lcov"):
                (reports / name).write_text("stale")
            junit = root / "failed.xml"
            junit.write_text(
                '<testsuite><testcase name="TestFailed"><failure>failed</failure>'
                '</testcase></testsuite>'
            )

            def execute(_command):
                (reports / "bazel-unit-events.json").write_text(json.dumps({
                    "id": {"testResult": {"label": "//internal/hash:hash_test"}},
                    "testResult": {"testActionOutput": [
                        {"name": "test.xml", "uri": junit.as_uri()},
                    ]},
                }) + "\n")
                return mock.Mock(returncode=7)

            with mock.patch.object(Path, "cwd", return_value=root), \
                    mock.patch.object(azure_unit.subprocess, "check_output",
                                      return_value="//internal/hash:hash_test\n"), \
                    mock.patch.object(azure_unit.subprocess, "run", side_effect=execute):
                self.assertEqual(azure_unit.main(), 7)
            self.assertEqual(
                azure_unit.read_xml(reports / "junit-pure.xml").find(".//testcase").attrib["name"],
                "TestFailed",
            )
            self.assertFalse((reports / "coverage-pure.xml").exists())
            self.assertFalse((reports / "coverage-pure.lcov").exists())


if __name__ == "__main__":
    unittest.main()
