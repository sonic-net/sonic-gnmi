"""Run the standalone Go tests with Bazel and retain Azure-compatible reports."""

import json
from pathlib import Path
import shutil
import subprocess
import sys
import time
from urllib.parse import unquote, urlparse
import xml.etree.ElementTree as ET


UNIT_TESTS = (
    'kind("go_test rule", //internal/... + //pkg/... + //cmd/...) except '
    '(//cmd/telemetry:all + '
    'filter("^//internal/adaptors/(dbconfig|redisconn):.*_binary$", //internal/...))'
)


class ReportTreeBuilder(ET.TreeBuilder):
    def doctype(self, name, pubid, system):
        raise ValueError("DOCTYPE is not allowed in test reports")


def read_xml(path):
    parser = ET.XMLParser(target=ReportTreeBuilder())
    with path.open("rb") as stream:
        while chunk := stream.read(65536):
            parser.feed(chunk)
    return parser.close()


def read_events(path):
    with path.open() as stream:
        for line in stream:
            yield json.loads(line)


def local_file(output):
    uri = urlparse(output["uri"])
    if uri.scheme != "file" or uri.netloc:
        raise ValueError("Expected a local Bazel output: " + output["name"])
    return Path(unquote(uri.path))


def publish_tests(events, reports, targets):
    suites = ET.Element("testsuites")
    seen = set()
    errors = []
    for event in read_events(events):
        if "testResult" not in event:
            continue
        label = event["id"]["testResult"]["label"]
        if label not in targets:
            continue
        destination = reports / "bazel-unit" / label[2:].replace(":", "/")
        destination.mkdir(parents=True, exist_ok=True)
        for output in event["testResult"].get("testActionOutput", []):
            if output["name"] not in ("test.xml", "test.log"):
                continue
            source = local_file(output)
            shutil.copyfile(source, destination / output["name"])
            if output["name"] == "test.xml":
                result = read_xml(source)
                if not list(result.iter("testcase")):
                    errors.append("No individual Go test cases for " + label)
                    continue
                seen.add(label)
                if result.tag == "testsuite":
                    suites.append(result)
                else:
                    suites.extend(result.findall("testsuite"))
    cases = list(suites.iter("testcase"))
    if cases:
        suites.set("tests", str(len(cases)))
        for outcome in ("failure", "error", "skipped"):
            attribute = outcome if outcome == "skipped" else outcome + "s"
            suites.set(attribute, str(sum(case.find(outcome) is not None for case in cases)))
        ET.ElementTree(suites).write(reports / "junit-pure.xml", encoding="utf-8", xml_declaration=True)
    if errors:
        raise ValueError("; ".join(errors))
    if missing := set(targets) - seen:
        raise ValueError("Missing test results: " + ", ".join(sorted(missing)))
    print(f"Published {len(cases)} individual Go cases from {len(seen)} Bazel targets.")


def publish_coverage(lcov, destination, source_root):
    files = {}
    source = None
    for line in lcov.read_text().splitlines():
        if line.startswith("SF:"):
            source = line[3:]
            path = Path(source)
            if path.is_absolute() or ".." in path.parts:
                raise ValueError("Expected repository-relative coverage: " + source)
            files.setdefault(source, {})
        elif line.startswith("DA:"):
            number, hits, *_ = line[3:].split(",")
            number, hits = int(number), int(hits)
            if source is None or number < 1 or hits < 0:
                raise ValueError("Invalid LCOV line: " + line)
            lines = files[source]
            lines[number] = lines.get(number, 0) + hits
        elif line == "end_of_record":
            source = None
    valid = sum(len(lines) for lines in files.values())
    covered = sum(hits > 0 for lines in files.values() for hits in lines.values())
    if not valid:
        raise ValueError("No line coverage in " + str(lcov))
    coverage = ET.Element("coverage", {
        "version": "bazel-lcov", "line-rate": str(covered / valid),
        "branch-rate": "0", "lines-valid": str(valid), "lines-covered": str(covered),
        "branches-valid": "0", "branches-covered": "0", "complexity": "0",
        "timestamp": str(int(time.time())),
    })
    ET.SubElement(ET.SubElement(coverage, "sources"), "source").text = str(source_root)
    packages = ET.SubElement(coverage, "packages")
    grouped = {}
    for filename, lines in sorted(files.items()):
        grouped.setdefault(Path(filename).parent.as_posix(), {})[filename] = lines
    for name, sources in grouped.items():
        total = sum(len(lines) for lines in sources.values())
        hits = sum(count > 0 for lines in sources.values() for count in lines.values())
        package = ET.SubElement(packages, "package", {
            "name": name.replace("/", "."),
            "line-rate": str(hits / total) if total else "0",
            "branch-rate": "0", "complexity": "0",
        })
        classes = ET.SubElement(package, "classes")
        for filename, lines in sources.items():
            rate = str(sum(count > 0 for count in lines.values()) / len(lines)) if lines else "0"
            cls = ET.SubElement(classes, "class", {
                "name": Path(filename).stem, "filename": filename,
                "line-rate": rate, "branch-rate": "0", "complexity": "0",
            })
            ET.SubElement(cls, "methods")
            elements = ET.SubElement(cls, "lines")
            for number, hits in sorted(lines.items()):
                ET.SubElement(elements, "line", {"number": str(number), "hits": str(hits)})
    ET.ElementTree(coverage).write(destination, encoding="utf-8", xml_declaration=True)


def main():
    root = Path.cwd()
    reports = root / "test-results"
    reports.mkdir(exist_ok=True)
    events = reports / "bazel-unit-events.json"
    for name in ("junit-pure.xml", "coverage-pure.xml", "coverage-pure.lcov", events.name):
        (reports / name).unlink(missing_ok=True)
    targets = subprocess.check_output(
        ["bazel", "query", "--lockfile_mode=off", UNIT_TESTS], text=True,
    ).splitlines()
    if not targets:
        raise ValueError("No Bazel unit-test targets found")
    command = [
        "bazel", "coverage", "--config=azure-unit", "--lockfile_mode=off",
        "--remote_cache=", "--remote_executor=", "--jobs=4",
        "--local_resources=memory=8192", "--nocache_test_results",
        "--combined_report=lcov", "--instrumentation_filter=^//(internal|pkg|cmd)[/:]",
        "--build_event_json_file=" + str(events),
        *targets,
    ]
    print("+ " + " ".join(command), flush=True)
    result = subprocess.run(command)
    try:
        publish_tests(events, reports, targets)
    except (OSError, ValueError, ET.ParseError) as error:
        print(str(error), file=sys.stderr)
        return result.returncode or 1
    if result.returncode:
        return result.returncode
    coverage = [
        local_file(output)
        for event in read_events(events)
        for output in event.get("buildToolLogs", {}).get("log", [])
        if output["name"] == "coverage_report.lcov"
    ]
    if len(coverage) != 1:
        raise ValueError("Missing current-run combined LCOV report")
    publish_coverage(coverage[0], reports / "coverage-pure.xml", root)
    shutil.copyfile(coverage[0], reports / "coverage-pure.lcov")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
