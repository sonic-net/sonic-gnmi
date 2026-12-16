import tempfile
from pathlib import Path
import unittest

from check_lightweight import check


QUERY = """<query>
<rule name="//pkg/logic:logic">
  <list name="srcs"><label value="//pkg/logic:logic.go"/></list>
</rule>
<rule name="//pkg/logic:logic_test_binary">
  <list name="tags"><string value="lightweight-sources"/></list>
  <list name="srcs"><label value="//pkg/logic:logic_test.go"/></list>
  <list name="embed"><label value="//pkg/logic:logic"/></list>
</rule>
<rule name="//pkg/logic:logic_test">
  <list name="tags"><string value="lightweight"/></list>
</rule>
<rule name="//pkg/logic:logic_test_compile_test">
  <list name="tags"><string value="lightweight"/></list>
</rule>
</query>"""


class CoverageTest(unittest.TestCase):
    def setUp(self):
        temporary = tempfile.TemporaryDirectory()
        self.addCleanup(temporary.cleanup)
        self.root = Path(temporary.name)
        self.source("pkg/logic/logic.go")
        self.source("pkg/logic/logic_test.go")

    def source(self, name):
        path = self.root / name
        path.parent.mkdir(parents=True, exist_ok=True)
        path.write_text("package logic\n")

    def test_existing_sources_are_covered(self):
        self.assertEqual(check(self.root, QUERY), [])

    def test_new_package_and_test_cannot_escape(self):
        for path in ("cmd/other/main.go", "pkg/logic/new_test.go",
                     "internal/new/logic.go", "cmd/telemetry/child/logic.go"):
            with self.subTest(path=path):
                self.source(path)
                self.assertIn(f"Not covered by lightweight Bazel tests/builds: {path}",
                              check(self.root, QUERY))

    def test_only_native_entry_point_and_provider_are_exempt(self):
        self.source("cmd/telemetry/telemetry.go")
        self.source("internal/adaptors/dbconfig/provider_swss.go")
        self.assertEqual(check(self.root, QUERY), [])
        self.source("internal/adaptors/dbconfig/provider_new.go")
        self.assertTrue(check(self.root, QUERY))

    def test_test_file_in_library_does_not_count_as_executed(self):
        self.source("pkg/logic/new_test.go")
        query = QUERY.replace(
            '<label value="//pkg/logic:logic.go"/>',
            '<label value="//pkg/logic:logic.go"/><label value="//pkg/logic:new_test.go"/>',
        )
        self.assertIn("Not covered by lightweight Bazel tests/builds: pkg/logic/new_test.go",
                      check(self.root, query))

    def test_missing_or_manual_checks_are_rejected(self):
        self.assertTrue(check(self.root, QUERY.replace(
            'name="//pkg/logic:logic_test_compile_test"',
            'name="//pkg/logic:removed"')))
        self.assertTrue(check(self.root, QUERY.replace(
            '<string value="lightweight"/>',
            '<string value="lightweight"/><string value="manual"/>')))


if __name__ == "__main__":
    unittest.main()
