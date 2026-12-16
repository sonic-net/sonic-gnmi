"""Fail closed when canonical Go sources escape the lightweight Bazel checks."""

import os
from pathlib import Path
import shlex
import subprocess
import sys
import xml.etree.ElementTree as ET


ROOTS = ("internal", "pkg", "cmd")
NATIVE_FILES = {
    # The native provider retains its original suite; the file provider is
    # compiled and tested separately under the existing pure adaptor contract.
    "internal/adaptors/dbconfig/provider_swss.go",
}


def canonical_sources(root):
    sources = set()
    for directory in ROOTS:
        for current, dirs, files in os.walk(root / directory):
            dirs[:] = [name for name in dirs if name != "__pycache__"]
            relative = Path(current).relative_to(root)
            if relative.as_posix() == "cmd/telemetry":
                # Exclude only the entry point, not future child packages.
                continue
            sources.update((relative / name).as_posix()
                           for name in files if name.endswith(".go"))
    return sources - NATIVE_FILES


def attributes(rule, name):
    return [item.attrib["value"]
            for item in rule.findall(f"./list[@name='{name}']/*")]


def check(root, document):
    rules = {rule.attrib["name"]: rule for rule in ET.fromstring(document).findall("rule")}
    covered = set()
    errors = []
    suites = 0
    for label, rule in rules.items():
        if "lightweight-sources" not in attributes(rule, "tags"):
            continue
        suites += 1
        base = label.removesuffix("_binary")
        for target in (base, base + "_compile_test"):
            if target not in rules or "lightweight" not in attributes(rules[target], "tags"):
                errors.append(f"{label}: missing runnable check {target}")
            elif "manual" in attributes(rules[target], "tags"):
                errors.append(f"{target}: must not be manual")
        selected = [rule]
        for embedded in attributes(rule, "embed"):
            if embedded not in rules:
                errors.append(f"{label}: embed outside canonical packages: {embedded}")
            else:
                selected.append(rules[embedded])
        for item in selected:
            for source in attributes(item, "srcs"):
                if source.startswith("//"):
                    package, name = source[2:].split(":", 1)
                    if name.endswith("_test.go") and item is not rule:
                        continue
                    covered.add(f"{package}/{name}")
    missing = canonical_sources(root) - covered
    errors.extend(f"Not covered by lightweight Bazel tests/builds: {path}"
                  for path in sorted(missing))
    if not suites:
        errors.append("No lightweight suites found")
    return errors


def main():
    root = Path(__file__).resolve().parents[2]
    command = shlex.split(os.environ.get("BAZEL_COMMAND", "bazel"))
    result = subprocess.run(
        command + ["query", "//internal/... + //pkg/... + //cmd/...", "--output=xml"],
        cwd=root, check=True, stdout=subprocess.PIPE, text=True,
    )
    errors = check(root, result.stdout)
    if errors:
        print("\n".join(errors), file=sys.stderr)
        return 1
    print("All canonical Go sources have lightweight tests and CGO-off build checks.")
    return 0


if __name__ == "__main__":
    sys.exit(main())
