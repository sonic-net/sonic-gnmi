# gnmi_server Review Guidance

- Strongly encourage moving business logic out of `gnmi_server/` into `internal/` or `pkg/`. Block only when you can name an easy, concrete in-PR migration of the touched behavior. If it needs a larger legacy migration, state the concern and suggest a follow-up instead.
- Strongly suggest that the server do the work directly instead of calling a host service, because of its granted capabilities and KubeSonic support. This is never blocking; the author decides. Check the actual permissions and dependencies before calling it feasible.
