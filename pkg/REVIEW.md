# pkg Review Guidance

Read the [root review guidance](../REVIEW.md) first. This file adds guidance for `pkg/`.

- Use `pkg/` for focused packages that are reusable outside this module or by several commands. Otherwise prefer `internal/`.
- Keep exported APIs small and documented. Do not export symbols only to make tests or layout easier.
- Keep packages pure and testable with plain `go test`. Put SONiC, Redis, CGo, and host access behind small interfaces.
- Do not import `gnmi_server/` or other server wiring from `pkg/`.
- Exported API changes need tests for the new behavior and a note on compatibility for existing callers.
