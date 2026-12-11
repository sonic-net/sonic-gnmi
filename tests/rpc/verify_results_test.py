import json
from pathlib import Path
import tempfile
import unittest

from verify_results import verify


class VerifyResultsTest(unittest.TestCase):
    def setUp(self):
        temporary = tempfile.TemporaryDirectory()
        self.addCleanup(temporary.cleanup)
        self.path = Path(temporary.name) / "results.jsonl"
        self.events = [
            {"Action": "run", "Test": "TestCase"},
            {"Action": "output", "Output": "case rollback verified\n"},
            {"Action": "output", "Output": "group cleanup: gRPC server stopped\n"},
            {"Action": "output", "Output": "group cleanup: Redis stopped and owned socket removed\n"},
            {"Action": "pass", "Test": "TestCase"},
            {"Action": "pass", "Package": "example"},
        ]

    def check_events(self):
        self.path.write_text("\n".join(json.dumps(e) for e in self.events))
        return verify(self.path, "example", {"TestCase"}, 1)

    def test_complete_run(self):
        self.assertEqual(self.check_events(), {"top_level": 1, "subtests": 0})

    def test_empty_selection(self):
        self.events = [{"Action": "pass", "Package": "example"}]
        with self.assertRaises(ValueError):
            self.check_events()

    def test_skip(self):
        self.events.append({"Action": "skip", "Test": "OtherCase"})
        with self.assertRaises(ValueError):
            self.check_events()

    def test_cleanup_failure_after_case_pass(self):
        self.events[-1] = {"Action": "fail", "Package": "example"}
        with self.assertRaises(ValueError):
            self.check_events()

    def test_missing_cleanup(self):
        self.events = [e for e in self.events if "Redis stopped" not in e.get("Output", "")]
        with self.assertRaises(ValueError):
            self.check_events()

    def test_incomplete_case(self):
        self.events.append({"Action": "run", "Test": "OtherCase"})
        with self.assertRaises(ValueError):
            self.check_events()


if __name__ == "__main__":
    unittest.main()
