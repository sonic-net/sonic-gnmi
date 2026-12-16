# SONiC-telemetry

## Description
This repository contains implementation for the sonic system telemetry services:
- dial-in mode system telemetry server: `telemetry`
- dial-out mode system telemetry client `dialout_client_cli`

## Getting Started

### Prerequisites

Install __go__ in your system https://golang.org/doc/install. Requires golang1.8+.

### Standalone database-config tests

With the Go version declared in `go.mod`, run:

```sh
CGO_ENABLED=0 go test -tags=pure ./internal/adaptors/dbconfig
```

These tests read temporary JSON fixtures without SWSS, Redis, or system
configuration changes. The pure provider supports the default namespace.
It rejects global and `INCLUDES` configuration.

For formatting, CGO-disabled compilation, and race tests:

```sh
make -f pure.mk PACKAGES=internal/adaptors/dbconfig fmt-check test
```

Race tests require CGO and a C compiler, but not SONiC libraries. Normal builds
still use SWSS and preserve `DB_CONFIG_PATH` and the legacy `sonic_db_config`
APIs. In the SONiC build environment, run both provider and legacy tests:

```sh
go test -gcflags=all=-l ./internal/adaptors/dbconfig ./sonic_db_config
```

The existing pure and normal CI jobs include these tests.

## Installing

To install dial-in mode system telemetry server, run

    go install github.com/sonic-net/sonic-gnmi/cmd/telemetry

To install dial-out mode system telemetry client, run

    go get -u github.com/sonic-net/sonic-gnmi/dialout/dialout_client_cli

There is also a test program dialout_server_cli for collecting data from dial-out mode system telemetry client. _Note_: it is for testing purpose only.

    go get -u github.com/sonic-net/sonic-gnmi/dialout/dialout_server_cli

The binaries will be installed under $GOPATH/bin/, they may be copied to any SONiC switch and run there.

You can also build a debian package and install it:

    git clone https://github.com/sonic-net/sonic-gnmi.git
    pushd sonic-gnmi
    dpkg-buildpackage -rfakeroot -b -us -uc
    popd

## Testing

See [Test layout](tests/README.md) for unit, integration and E2E boundaries,
fixture placement and existing execution entrypoints. Python service integration
tests live in `tests/integration/`; Go package tests stay beside their source.

For canonical Go packages without native service provisioning, see
[Bazel dependency-light development](BAZEL.md#dependency-light-go-development).

The telemetry command lives in `cmd/telemetry`; its installed binary is still
named `telemetry`. Build it in the SONiC build environment with `make all`.
Its native tests remain part of `make test-integration`, not the pure-package
suite. Existing binary paths, command-line flags and Debian packaging are unchanged.

An independent E2E test repository should exercise the built binary through its
TLS/gRPC endpoint and public configuration, rather than importing server internals.
Pin both the tested build revision and test revision. Test-generated certificates,
private Redis/configuration and a local CRL endpoint can supply real auth inputs;
the production authentication and authorization implementations should still run.
This layout change does not add that E2E suite or a cross-repository CI trigger.

The request-local authentication fallback and role checks can be tested without
Redis, SWSS, or a running gNMI server:

```sh
CGO_ENABLED=0 go test -mod=readonly -count=1 ./internal/authentication
```

The production wrapper supplies the enabled password, JWT, and certificate
authentication functions. These standalone tests exercise orchestration and role
decisions, not the credential backends or TCP/UDS authentication configuration.

Run `make -f pure.mk ci-report` for pure package boundary checks, compilation,
race-enabled tests and CI report generation. Keep `sonic-mgmt-common` checked
out beside this repository for the local module replacement.

To run tests or regenerate coverage separately:

```sh
make -f pure.mk test-pure        # JUnit results and raw Go coverage
make -f pure.mk report-coverage  # Existing profile to Cobertura; no test run
```

`ci-report` orders boundary checks, compilation, tests and conversion, including
under parallel Make. A failed operation stops the aggregate. A new test run
removes its previous reports; failed tests retain JUnit but discard partial
coverage. Conversion fails on missing/invalid input or a converter error and
cannot leave stale XML. Successful report paths remain
`test-results/junit-pure.xml`, `test-results/coverage-pure.txt` and
`test-results/coverage-pure.xml`.

The existing per-package `test`, `test-coverage` and `coverage-xml` commands
still run tests. Neither `ci` nor `ci-report` clears shared Go caches.
Explicit `make -f pure.mk clean` still clears shared Go build/test caches
and per-package coverage files.

In the provisioned SONiC build environment, run `make all` first, then
`ENABLE_TRANSLIB_WRITE=y make test-integration` or
`ENABLE_TRANSLIB_WRITE=y make test-memleak`.
These commands produce local reports; Azure YAML publishes them.
Integration execution writes grouped JUnit results and raw coverage profiles.
Run `ENABLE_TRANSLIB_WRITE=y make report-coverage` afterward to convert only
those profiles to `coverage.xml`, without running tests. Use the same
`ENABLE_DIALOUT` and package-group settings for execution and conversion.
A failed integration group retains its JUnit results but removes the run's
raw coverage. Conversion fails on missing/invalid input or a converter error
and cannot leave stale XML. The old `check_gotest_junit` command still runs
execution and conversion in order, including under parallel Make.
The direct `check_gotest` and `check_memleak` variants keep their distinct
test flags and coverage behavior.
The existing native `check_gotest_junit` and `check_memleak_junit`
entrypoints remain compatible.

## Running
* See [SONiC gRPC telemetry](./doc/grpc_telemetry.md) for how to run dial-in mode system telemetry server
* See [SONiC telemetry in dial-out mode](./doc/dialout.md) for how to run dial-out mode system telemetry client
* See [gNMI Usage Examples](./doc/gNMI_usage_examples.md) for gNMI client usage examples.
* See [gNOI Debug actions](./doc/gnoi_debug.md) for the Debug RPC policy and supported actions.

### gNOI file read permissions

File.Get and File.Stat expose only world-readable regular files. Ancestor
directories must be world-searchable; listing a directory also requires world
read/search permissions. Stat listings omit private children. Missing and
inaccessible paths return the same read denial.

Resolution is bounded to raw paths shorter than 4096 bytes, 40 symlinks and
64 descriptors per ancestor stack, plus a fixed number of anchor/target
handles. A listing captures and validates its pinned ancestor stack once, then
shares that immutable prefix across child lookups. Each child has independent
traversal state and a copy of the remaining symlink budget; following links may
retain one additional bounded ancestor stack. Entries exceeding these safety
limits are not exposed.

The check applies regardless of caller role, including when the server runs as
root. Reads use the validated descriptor; symlink targets must remain inside
the host filesystem view. Extended access ACLs are conservatively denied rather
than assuming mode bits alone establish public access. Put, TransferToRemote,
Remove, authentication and role authorization are unchanged. No managed-image
store, helper process or companion HostService change is required.

## Streaming events
SONiC publishes events of interest via gNMI.
Sample events could be bgp-state change, link-state change.
A sample query URL is as below.
    `gnmi_cli -client_types=gnmi -a 127.0.0.1:50051 -t EVENTS -logtostderr -insecure -v 7 -streaming_type ON_CHANGE -q all -qt s`

The events URL can take the following optional parameters.<br/>
heartbeat:<br/>
    `[heartbeat=<N>]`
<br/>
&nbsp;&nbsp;&nbsp;&nbsp;The SONiC switch publishes periodic hearbeats when there are no events to publish.<br/>
&nbsp;&nbsp;&nbsp;&nbsp;The frequency of the heartbeat can be controlled by this parameter as beat in every N seconds.<br/>

usecache:<br/>
    `[usecache=true/false]`
<br/>
&nbsp;&nbsp;&nbsp;&nbsp;The SONiC switch does offline cache when gNMI client is down.<br/>
&nbsp;&nbsp;&nbsp;&nbsp;The cached events are delivered upon nest gNMI connection<br/>
&nbsp;&nbsp;&nbsp;&nbsp;Only one client should use the cache service<br/>
&nbsp;&nbsp;&nbsp;&nbsp;The cached events are delivered upon nest gNMI connection<br/>
&nbsp;&nbsp;&nbsp;&nbsp;If you are running test clients, use this param to turn off cache use.<br/>

Sample URL: <br/>
`gnmi_cli -client_types=gnmi -a 127.0.0.1:50051 -t EVENTS -logtostderr -insecure -v 7 -streaming_type ON_CHANGE -q all[heartbeat=5][usecache=false] -qt s`

## gnmi_cli is updated with following args
### To receive events to a file:
Add `-output_file=<file>`

### To filter out for specific event:
Add `-expected_event=<event module:event tag>`

e.g. `-expected_event=sonic-events-bgp:bgp-state`

### To read N events and exit
Add `-expected_count <N>`

### To run with a max timeout:
Add `-streaming_timeout 10`

The following cmd will run the tool until it receives 5 test events or timeout upon 10s, whichever is earlier and receives events are written into file "/tmp/ee".

`gnmi_cli -client_types=gnmi -a 127.0.0.1:50051 -t EVENTS -logtostderr -insecure -v 7 -qt s -q all[heartbeat=5] -streaming_type ON_CHANGE -output_file=/tmp/ee -expected_event=":test-tag" -expected_count 5 -streaming_timeout 10`

## Need Help?

For general questions, setup help, or troubleshooting:
- [sonicproject on Google Groups](https://groups.google.com/d/forum/sonicproject)

For bug reports or feature requests, please open an Issue.

## Contribution guide

See the [contributors guide](https://github.com/Azure/SONiC/blob/gh-pages/CONTRIBUTING.md) for information about how to contribute.

### GitHub Workflow

We're following basic GitHub Flow. If you have no idea what we're talking about, check out [GitHub's official guide](https://guides.github.com/introduction/flow/). Note that merge is only performed by the repository maintainer.

Guide for performing commits:

* Isolate each commit to one component/bugfix/issue/feature
* Use a standard commit message format:

>     [component/folder touched]: Description intent of your changes
>
>     [List of changes]
>
> 	  Signed-off-by: Your Name your@email.com

For example:

>     swss-common: Stabilize the ConsumerTable
>
>     * Fixing autoreconf
>     * Fixing unit-tests by adding checkers and initialize the DB before start
>     * Adding the ability to select from multiple channels
>     * Health-Monitor - The idea of the patch is that if something went wrong with the notification channel,
>       we will have the option to know about it (Query the LLEN table length).
>
>       Signed-off-by: user@dev.null


* Each developer should fork this repository and [add the team as a Contributor](https://help.github.com/articles/adding-collaborators-to-a-personal-repository)
* Push your changes to your private fork and do "pull-request" to this repository
* Use a pull request to do code review
* Use issues to keep track of what is going on

## Bazel-only merge queue

`Merge readiness` preserves the existing required PR checks, including their
configured app bindings, but requires only `Bazel queue validation` on
`gh-readonly-queue/master/*` commits. The queue check succeeds only after every
job in the existing Bazel workflow succeeds; skipped, cancelled, missing, or
failed jobs do not pass. Bazel remains optional on ordinary PRs.

The trusted reporter runs from the default branch, never from PR or queue
code. It checks both PR-head and test-merge results, preferring matching
test-merge results per producer when present, and reconciles on
check/status and relevant workflow events. Head results from producers
absent on the test-merge commit remain required. Only the event's affected PRs or queue SHA are
reconciled; there are no scheduled or full-repository scans. Manual runs
require a `pull_request` number; rerun the relevant CI workflow to retry
queue reconciliation. A read-only job resolves the publication SHAs first. Report jobs serialize
fresh evaluation and publication by destination SHA across PR-head,
test-merge, and manual events, with independent jobs for unrelated SHAs. Existing PR pipelines,
tests, coverage reporting, Semgrep, and CodeQL remain unchanged. Queue refs
do not run those legacy pipelines or scans; no coverage-app changes are needed.

### Administrator activation after merging

**Activation blocked:** GitHub Actions does not uniquely identify this reporter.
Another workflow can emit a check named `Merge readiness`. Do not replace
existing required checks or activate aggregate enforcement until a separately
trusted reporter identity is configured. This decision is deferred; the steps
below describe the intended rollout, not permission to activate it now.

PRs associated with the same event combine test-merge results conservatively.
Actions checks are bound to their workflow, and independent producers
cannot mask failures. PR reconciliation failures revoke known PR-head statuses without invalidating
independently evaluated queue commits; queue errors are isolated per SHA.
Event PR metadata and an independent associated-PR lookup identify affected
heads without repository-wide discovery, including test-merge-to-head mapping.
Queue readiness requires the latest Bazel merge-group run/attempt to complete
successfully and all configured gates to pass; unfinished or missing gates
cannot reuse an earlier run's success. Run metadata is rechecked after reading
the latest jobs. Delayed events from older executions cannot override
verified completion of the current run. A queue SHA also identified as a PR head in the event payload is blocked
because one status cannot represent both policies independently.
Revocation remains best effort if all target discovery or status writes fail.

1. Run the `Merge readiness` workflow on `master` with a `pull_request`
   number and verify its status on that PR. The new trusted workflow cannot be exercised from this fork PR.
2. In **every** branch protection and ruleset applying to `master`, replace
   the individual required-status entries with only `Merge readiness`, using
   GitHub Actions as the expected source. Keeping the old individual entries
   would make the queue wait for checks that intentionally do not run there.
3. Preserve required reviews and other non-CI protections, then enable
   **Require merge queue**. Use a status-check timeout that accommodates the
   longest existing Bazel job plus runner waiting and reporter reconciliation.
4. Exclude `refs/heads/gh-readonly-queue/master/*` from unrelated broad
   branch-lifecycle rulesets, or provide a suitable queue bypass, so GitHub can
   create, update, and delete its temporary refs.

Azure CI must honor the YAML branch filters, not an override that includes
queue refs.

Keep `PR_CHECKS` in `.github/scripts/merge_readiness.py` synchronized with
future changes to the mandatory PR policy. This is aggregate enforcement:
the original individual required-status settings must be replaced, not retained.

For gNMI, update ruleset `25755629` as well as the legacy branch protection;
its EasyCLA and Azure requirements otherwise still block queue commits.

When adding Bazel jobs, also update `queue-validation.needs` in
`.github/workflows/bazel.yml` so the queue gate still requires all of them.

Recommended queue status-check timeout: **180 minutes**.
