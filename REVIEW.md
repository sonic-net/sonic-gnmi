# Review Guidance

This file sets how AI and human reviewers review changes in sonic-gnmi.
Directories can add a `REVIEW.md` with local guidance. Read it together with this file.

## Blocking findings

Block a change only for one of these reasons:

- Behavior is demonstrably wrong. Cite the contract, spec, or behavior that shows it.
- The change can cause harm that is concretely hard to reverse or recover from.
- The change adds a substantial end-to-end feature without meaningful end-to-end tests.
- A scoped `REVIEW.md` permits it, for example an easy in-PR package extraction from `gnmi_server/`.

## Code-health suggestions

- Encourage separable packages and testable boundaries in the touched code. Say how a boundary makes the behavior testable on its own.
- Prefer packages that pass with plain `go test` when SONiC is not intrinsic. Keep the existing pure-package CI checks working; do not weaken them.
- Move toward idiomatic `cmd/`, `pkg/`, and `internal/` layout step by step. Do not ask for whole-repo moves or new public APIs only for layout.
- Look for the smallest practical compromise: a small fix in the touched area, an alternative, or a follow-up. Accept incremental progress.
- Do not repeat routine style or lint nits that automated review already covers. A clean bot review does not prove spec or end-to-end correctness.
