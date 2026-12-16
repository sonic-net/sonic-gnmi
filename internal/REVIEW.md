# internal Review Guidance

Read the [root review guidance](../REVIEW.md) first. This file adds guidance for `internal/`.

- `internal/` is the default home for logic moved out of `gnmi_server/` that other modules do not need to import.
- Each package should have one clear purpose and test its behavior directly with plain `go test`, without a running SONiC system.
- Keep packages pure. Put SONiC, Redis, CGo, and host access behind small interfaces so tests can replace them.
- Do not import `gnmi_server/` or other server wiring from `internal/`.
- Prefer a new focused package over adding unrelated behavior to an existing one.
