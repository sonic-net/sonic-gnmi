#!/usr/bin/env bash
# Run after the normal SONiC native build, inside its disposable container.
set -euo pipefail
repo=$(realpath "$(dirname "$0")/../..")
cd "$repo"
results="$repo/test-results/rpc"
[[ -f /.dockerenv && ! -e "$results" ]]
mkdir -p "$results"
trap 'rc=$?; printf "%s\n" "$rc" > "$results/exit"; chmod -R a+rX "$results"' EXIT
export PATH="/usr/local/go/bin:$PATH"
command -v redis-server
python3 -B -m unittest discover -s tests/rpc -p 'verify_results_test.py' -v \
    > "$results/verifier-tests.log" 2>&1
source_sha=$(git -c safe.directory="$repo" rev-parse HEAD)
[[ -z "${BUILD_SOURCEVERSION:-}" || "$source_sha" == "$BUILD_SOURCEVERSION" ]]
{
    printf 'source_sha=%s\nsource_ref=%s\nbuild_id=%s\n' "$source_sha" "${BUILD_SOURCEBRANCH:-local}" "${BUILD_BUILDID:-local}"
    git -c safe.directory="$repo" show -s --format='parents=%P' HEAD
    sha256sum tests/rpc/*.go tests/rpc/testutil/*.go tests/rpc/run.sh tests/rpc/verify_results.py \
        gnmi_server/server.go gnmi_server/clientCertAuth.go go.mod go.sum vendor/modules.txt
    go version
} > "$results/source.txt"
reporter="$repo/build/tools/bin/gotestsum-v1.13.0"
CGO_ENABLED=0 make "$reporter" > "$results/reporter.log" 2>&1
env GIT_CONFIG_COUNT=1 GIT_CONFIG_KEY_0=safe.directory \
    GIT_CONFIG_VALUE_0="$(realpath ../sonic-mgmt-common)" tools/test/env.sh > "$results/native-env.txt"
export YANG_MODELS_PATH="$repo/build/test/yangs"
export CVL_SCHEMA_PATH="$repo/../sonic-mgmt-common/build/cvl/schema"
export CVL_CFG_FILE="$repo/build/test/cvl_cfg.json"
export CGO_CFLAGS='-I/usr/include/swss'
export CGO_CXXFLAGS='-I/usr/include/swss -w -Wall -fpermissive'
export CGO_LDFLAGS='-lswsscommon -lhiredis'

# Each package gets a separate process: framework helpers stay CGO-free, while
# the production AAA consumer uses native SONiC dependencies.
result=0
CGO_ENABLED=0 "$reporter" --format testname --junitfile "$results/framework.xml" \
    --jsonfile "$results/framework.jsonl" -- \
    -mod=vendor -tags=e2e -p=1 -count=1 -timeout=2m -v ./tests/rpc/testutil \
    > "$results/framework.log" 2>&1 || result=1
CGO_ENABLED=1 "$reporter" --format testname --junitfile "$results/aaa.xml" \
    --jsonfile "$results/aaa.jsonl" -- \
    -mod=vendor -tags=e2e -p=1 -count=1 -timeout=2m -v ./tests/rpc \
    > "$results/aaa.log" 2>&1 || result=1
python3 tests/rpc/verify_results.py "$results" || result=1
exit "$result"
