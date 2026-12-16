# Review Guidance

Also read any `REVIEW.md` in a changed file's directory or its parents.

## Blocking

Block only for:

- Demonstrably wrong behavior, with the contract or evidence that shows it.
- Harm that is concretely hard to reverse or recover from.
- A substantial end-to-end feature without meaningful end-to-end tests.
- The easy `gnmi_server/` extraction described in [gnmi_server/REVIEW.md](gnmi_server/REVIEW.md). No other file adds blocking reasons.

Everything else is a suggestion. Look for the smallest practical compromise and accept incremental progress.

## Direction

- The direction is to retire `pure.mk` in phases through Bazel. Move its real test, CI, and report users instead of dropping them, and do not argue for keeping Make. Keep plain `go test` working where SONiC is not intrinsic.
- Move toward `cmd/`, `pkg/`, and `internal/` step by step. No whole-repo moves or new public APIs just for layout.
- Do not repeat nits Copilot review already covers. A clean bot review does not prove spec or end-to-end correctness.
