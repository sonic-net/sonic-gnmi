# Certificate authentication workflow example

[`auth_test.go`](auth_test.go) demonstrates the framework using a real gNMI Get
authentication/authorization scenario adapted from PR #884. It directly registers
the `*Server` returned by `NewGNMIHandler`; no Get wrapper or mocked RPC is used.

## Workflow

1. The parent test starts empty private Redis and connects production database
   lookups to it, creates a CA, constructs the handler and starts an mTLS server.
2. Each case verifies Redis is empty, writes query data and optionally maps the
   certificate common name `reader` to a role in `GNMI_CLIENT_CERT`.
3. A native gNMI client presents that certificate and requests
   `CONFIG_DB /DEVICE_METADATA/localhost/cloudtype` over real TLS.
4. The case checks the actual response, closes its client, and the fixture restores
   Redis. The next case reuses the server and the same identity with fresh data.
5. Parent cleanup stops gRPC, restores the original database-client map, resets
   temporary database configuration, and stops Redis/removes temporary files.

| Case | Redis role | Expected result |
| --- | --- | --- |
| readonly | `gnmi_config_db_readonly` | Exactly one StringVal containing the seeded `Private` value |
| noaccess | `gnmi_config_db_noaccess` | PermissionDenied, no response |
| unmapped | No role entry | Unauthenticated, no response |

Both denial cases query an existing valid data path. Authentication, role checks
and data reads are production code. [`native_test.go`](native_test.go) only points
SWSS connection metadata and the process-global data-client map at private Redis;
it does not replace a reader or grant authentication. Groups must run sequentially.

## Run locally

Use a disposable SONiC native build/test container with Go, Redis, SWSS/libyang,
generated bindings, patched vendor dependencies and YANG/CVL test setup prepared
through the repository's normal native build workflow. Then, from repository root:

```sh
CGO_ENABLED=1 CGO_CFLAGS='-I/usr/include/swss' CGO_LDFLAGS='-lswsscommon -lhiredis' \
  CGO_CXXFLAGS='-I/usr/include/swss -w -Wall -fpermissive' \
  go test -mod=vendor -tags=e2e -count=1 -timeout=2m -v \
  ./tests/rpc -run '^TestCertificateGetWorkflow$'
```

The environment must supply `YANG_MODELS_PATH`, `CVL_SCHEMA_PATH` and
`CVL_CFG_FILE` from the normal native test setup. Dispose the container on failure
as well as success; native package imports can initialize state before the test.
In the isolated local run, translib logged an attempted default Redis socket
connection before fixture startup; the three case RPCs used the private fixture
and passed. This example does not eliminate native import-time side effects.
The [framework self-tests](testutil/README.md) remain runnable with CGO disabled.

This is real RPC authentication/authorization coverage, not the complete AAA
suite: accounting/audit records, password/JWT, CRL and packaged telemetry startup
are not exercised.

## CI automation

The existing Azure `Integration tests` job runs `bash tests/rpc/run.sh` after
`make all`, before the broader integration suite. It reuses that job's native
dependencies and disposable container rather than creating another pipeline.

The runner executes all framework tests with CGO disabled and all RPC consumer
tests with CGO enabled. Each package has its own process. It requires the readonly,
noaccess and unmapped cases to pass, rejects missing/failed/skipped tests, and
checks the case rollback and group cleanup markers. Missing JUnit results fail CI.

JUnit is published under `RPC framework and certificate AAA`. The `rpc-tests`
artifact contains raw Go events, test logs, exit status, a verified summary and
source revision/hashes. `source.txt` binds the checkout to `Build.SourceVersion`;
its module hashes describe the actual native build inputs after preparation.
To run the same automation locally in a prepared disposable container:

```sh
bash tests/rpc/run.sh
```

Run `make build/test/env.txt` as the checkout owner before invoking the runner.
The RPC tests need no root privileges: the runner and environment preparation run
as that same user, preserving shared build-directory ownership for the subsequent
integration suite.
CI gives this runner a private IPC namespace while retaining the checkout user's
UID/GID. Production handler counters therefore cannot leave a shared-memory
segment for the later root-run integration suite; the namespace is disposed when
the runner exits.

The runner requires a fresh `test-results/rpc` directory so old results cannot be
mistaken for this execution. Test failures fail the job; logs are published even
on failure. Native import diagnostics remain visible in the raw logs.
