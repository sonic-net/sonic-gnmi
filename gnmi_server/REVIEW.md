# gnmi_server Review Guidance

Read the [root review guidance](../REVIEW.md) first. This file adds guidance for `gnmi_server/`.

## Keep handlers thin

- Strongly encourage moving business logic out of `gnmi_server/` into isolated packages under `internal/` or `pkg/`, with their own tests.
- Handlers should parse and validate the request, check authorization, call the package, and map results and errors to the RPC response.
- Make the extraction a blocking request only when you can explain an easy, concrete migration of the touched behavior within this PR: what moves, where, and which tests cover it.
- If the extraction needs a large migration of existing code outside the PR, state the concern and suggest a follow-up. Do not block.

## Prefer direct execution over host services

- Strongly suggest that the server do the operation directly instead of calling a host service. The reasons are the privileges and capabilities granted to the server, and support for KubeSonic deployments.
- This suggestion is never blocking. The author decides.
- Check the actual permissions, capabilities, and dependencies before you call the direct path feasible.
