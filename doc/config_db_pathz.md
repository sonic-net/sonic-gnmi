# CONFIG_DB path rules for SONiC DB paths

`-config_db_pathz` (off by default) restricts clients by the CN of their verified
client certificate. It needs a TLS-only TCP listener with mandatory client
certificates (run telemetry with `-unix_socket=`; the default socket is a
second, non-TLS listener) and cannot be combined with the file-based `-pathz_policy`.
Rules are read from CONFIG_DB on every request, so changes apply without a
restart and an open Subscribe is rechecked on the reauthorization interval
(one minute).

## Rules

Rows use the `GNMI_PATHZ_RULE` and `GRPC_AUTHZ_PRINCIPAL` schema of
sonic-buildimage#29087:

| Field | Value |
|---|---|
| `principal` or `role` | Client CN, or a role listed in `GRPC_AUTHZ_PRINCIPAL\|<CN>` `roles@` |
| `origin` | `sonic-db` (required) |
| `target` | Database name, for example `CONFIG_DB` (required). A namespace is not supported. |
| `path` | `/TABLE[key=KEY]/FIELD`, or `/` for the whole database |
| `mode` | `READ` or `WRITE` |
| `action` | `PERMIT` or `DENY` |

A request is split into the elements `[database, table, key parts..., field]`.
A key is split at the database key separator, so `Vlan1000|Ethernet0` and the
two elements `Vlan1000`, `Ethernet0` are the same. Matching is by exact text;
`*` matches one element, only in a key (`[key=Vlan1000|*]`). A rule covers
everything below it. A request is allowed when a PERMIT rule of its mode covers
it and no DENY rule covers it or lies below it.

Known limit: a name containing `/` is denied (see Routing), so keys with `/`,
such as `INTERFACE|Ethernet0|10.0.0.1/31`, cannot be read or written by clients
with rules, and a rule key with `/` never matches. Loading such a rule logs a
warning.

A request names keys as element names, so `[T, K, F]` (table, key, field) and
the single name `K|F` (a key that contains the separator) are the same path.
A PERMIT rule can therefore cover a field of `K` as well as the key `K|F`; a
DENY rule covers both. Only the default namespace is supported.

## Clients

- A client without rules keeps existing access. If no `GNMI_PATHZ_RULE` row
  exists, no client is restricted.
- A client with rules, or without a verified certificate, may use only the
  origin `sonic-db` layout. Every other request is denied: OpenConfig and other
  translib requests, any request with a database as prefix target (such as
  `target: CONFIG_DB`, which includes the COUNTERS_DB virtual paths), and any
  prefix target at all, even with origin `sonic-db` (for example `SHOW`,
  `OPERATIONAL`, `EVENTS`, `OTHERS` or a namespace).
- `union_replace` is rejected.
- An invalid rule row, or an unreadable CONFIG_DB, fails the request with
  `Unavailable`.

## Routing

The check runs on the full path (prefix plus path) after the server picks the
backend. The request must have origin `sonic-db` and an empty prefix target,
which routes Get, Set and Subscribe to `MixedDbClient`. Its path elements are
`[DB, localhost, table, key, field]`, for example
`/CONFIG_DB/localhost/PORT/Ethernet0/admin_status`. The legacy layout with the
database as prefix target goes to `DbClient` and is denied; a client without
rules can still use it.

For clients with rules the following are denied, because the backends read
them differently from their text: any path element key attribute (such as
`[key=...]`), `/` or `~` in a name (a Set turns them into JSON-patch path
syntax), a name ending in `@` (read as a leaf-list), an instance other than
`localhost`, and a target on any path. The fast `bypass` path of Set is
not used.

## Adding a path kind

`internal/configpathz.Matcher` turns a rule and a request into element lists
for one `origin`. `SonicDB` is the only implementation. Another matcher is
registered by origin in `newConfigPathz`.
