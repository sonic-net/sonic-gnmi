# internal Review Guidance

Read the [root review guidance](../REVIEW.md) first. This file adds guidance for `internal/`.

- `internal/` is the default home for logic moved out of `gnmi_server/` that other modules do not need to import.
- Each package should have one clear purpose. Business logic where SONiC is not intrinsic should be testable directly, without a running SONiC system.
- Keep that logic separate from SONiC, Redis, CGo, and host access. Suggest a small seam where it helps a test; adapters that genuinely integrate with SONiC can stay integration code.
- Do not import `gnmi_server/` or other server wiring from `internal/`.
- Prefer a new focused package over adding unrelated behavior to an existing one.
