# Review Guidance

## Blocking

Block only for:

- Demonstrably wrong behavior.
- Harm that is concretely hard to reverse or recover from.
- A substantial end-to-end feature without meaningful end-to-end tests.
- The easy extraction in [gnmi_server/REVIEW.md](gnmi_server/REVIEW.md).

Otherwise suggest, seek the smallest practical compromise, and accept incremental progress.

## Direction

- Retire `pure.mk` in phases through Bazel, migrating its real test, CI, and report users and keeping plain `go test` where SONiC is not intrinsic.
- Move the legacy layout toward `cmd/`, `pkg/`, and `internal/` incrementally.
- Skip nits Copilot review already covers.

## Comments

- Do not add comments by default.
- Never restate what the code does.
- Prefer descriptive names, types, assertions, and tests.
- Only add comments for non-obvious design rationale, external constraints, invariants, compatibility requirements, or counterintuitive behavior.
- Preserve meaningful existing comments.
- Follow mandatory API documentation conventions.
- Remove redundant or obsolete comments when modifying code.
