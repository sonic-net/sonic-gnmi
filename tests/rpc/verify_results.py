#!/usr/bin/env python3
"""Reject empty, skipped or incomplete RPC runs, including missing cleanup."""

import json
from pathlib import Path
import sys


def verify(path, package, required, rollback_count):
    events = [json.loads(line) for line in path.read_text().splitlines() if line.strip()]
    runs = {e["Test"] for e in events if e.get("Test") and e["Action"] == "run"}
    passes = {e["Test"] for e in events if e.get("Test") and e["Action"] == "pass"}
    if not required <= runs or runs != passes:
        raise ValueError(f"{path.name}: missing or incomplete tests: {required - runs | runs - passes}")
    if any(e["Action"] in ("fail", "skip", "build-fail") for e in events):
        raise ValueError(f"{path.name}: failed or skipped tests")
    if not any(e["Action"] == "pass" and e.get("Package") == package and not e.get("Test") for e in events):
        raise ValueError(f"{path.name}: package did not pass")
    output = "".join(e.get("Output", "") for e in events)
    if output.count("case rollback verified") < rollback_count:
        raise ValueError(f"{path.name}: missing case rollback evidence")
    for marker in ("group cleanup: gRPC server stopped", "group cleanup: Redis stopped and owned socket removed"):
        if marker not in output:
            raise ValueError(f"{path.name}: missing {marker}")
    return {"top_level": sum("/" not in name for name in passes),
            "subtests": sum("/" in name for name in passes)}


def main(directory):
    prefix = "github.com/sonic-net/sonic-gnmi/tests/rpc"
    summary = {
        "framework": verify(directory / "framework.jsonl", prefix + "/testutil", {
            "TestFixtureRollback", "TestRollbackFailureStopsGroup", "TestMutualTLSLifecycle",
        }, 2),
        "aaa": verify(directory / "aaa.jsonl", prefix, {
            "TestCertificateGetWorkflow",
            "TestCertificateGetWorkflow/readonly",
            "TestCertificateGetWorkflow/noaccess",
            "TestCertificateGetWorkflow/unmapped",
        }, 3),
    }
    (directory / "verified.json").write_text(json.dumps(summary, indent=2) + "\n")
    print("RPC_AUTOMATION_VERIFIED " + json.dumps(summary))


if __name__ == "__main__":
    main(Path(sys.argv[1]))
