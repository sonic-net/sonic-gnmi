# gnmi_server Review Guidance

- Strongly encourage moving business logic into `internal/` or `pkg/`. Block only when an easy, concrete in-PR migration of the touched behavior exists; otherwise suggest a follow-up.
- Strongly suggest that the server do the work directly instead of calling a host service, for its granted capabilities and KubeSonic. Never blocking.
