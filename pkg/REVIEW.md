# pkg Review Guidance

Read the [root review guidance](../REVIEW.md) first. This file adds guidance for `pkg/`.

- Use `pkg/` for focused packages that are reusable outside this module or by several commands. Otherwise prefer `internal/`.
- Keep exported APIs small and documented. Do not export symbols only to make tests or layout easier.
- Keep business logic testable without a running SONiC system. Suggest a small seam where it helps; do not require an interface for every dependency.
- Do not import `gnmi_server/` or other server wiring from `pkg/`.
- Exported API changes need tests for the new behavior and a note on compatibility for existing callers.
