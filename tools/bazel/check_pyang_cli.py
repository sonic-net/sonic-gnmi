"""Exercise the generated pyang CLI through its Bazel-only test target."""
from pathlib import Path
import subprocess
import sys
import unittest
import xml.etree.ElementTree as ET


class PyangCliTest(unittest.TestCase):
    def run_pyang(self, yang_type):
        source = (
            'module example { namespace "urn:example"; prefix ex; '
            'leaf value { type ' + yang_type + '; } }'
        )
        return subprocess.run(
            [str(PYANG), "-f", "yin"],
            input=source, text=True, capture_output=True, check=False,
        )

    def test_generates_yin(self):
        result = self.run_pyang("string")
        self.assertEqual(result.returncode, 0, result.stderr)
        module = ET.fromstring(result.stdout)
        leaf = module.find("{urn:ietf:params:xml:ns:yang:yin:1}leaf")
        self.assertIsNotNone(leaf)
        self.assertEqual(leaf.attrib["name"], "value")

    def test_rejects_invalid_type(self):
        result = self.run_pyang("missing")
        self.assertNotEqual(result.returncode, 0)
        self.assertIn('type "missing" not found', result.stderr)


if __name__ == "__main__":
    PYANG = Path(sys.argv.pop(1)).absolute()
    unittest.main()
