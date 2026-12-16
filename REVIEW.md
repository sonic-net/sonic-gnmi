# Review Guidance

This file sets how AI and human reviewers review changes in sonic-gnmi.
Directories can add a `REVIEW.md` with local guidance. Read it together with this file.

## Blocking findings

Block a change only for one of these reasons:

- Behavior is demonstrably wrong. Cite the contract, spec, or behavior that shows it.
- The change can cause harm that is concretely hard to reverse or recover from.
- The change adds a substantial end-to-end feature without meaningful end-to-end tests.

The only other blocking request is the easy in-PR business-logic extraction from `gnmi_server/` that [gnmi_server/REVIEW.md](gnmi_server/REVIEW.md) describes. Scoped files add guidance, not new blocking reasons.

## Code-health suggestions

- Encourage separable business logic and testable boundaries in the touched code. Say how a boundary makes the behavior testable on its own. Genuine SONiC integration code does not need to be pure, and not every dependency needs an interface.
- Prefer Go/Bazel tests with minimal setup, and keep plain `go test` working for logic where SONiC is not intrinsic. The direction is to retire `pure.mk` in phases through Bazel, moving its real test, CI, and report users rather than dropping them. Do not argue for keeping Make for its own sake. Bazel migration is a suggestion, not a blocking reason.
- Move toward idiomatic `cmd/`, `pkg/`, and `internal/` layout step by step. Do not ask for whole-repo moves or new public APIs only for layout.
- Look for the smallest practical compromise: a small fix in the touched area, an alternative, or a follow-up. Accept incremental progress.
- Do not repeat routine style or lint nits that automated review already covers. A clean bot review does not prove spec or end-to-end correctness.
