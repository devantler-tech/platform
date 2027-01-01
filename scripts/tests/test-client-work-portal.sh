#!/usr/bin/env bash
# Offline with a populated Go module cache. No portal or database connections.
set -euo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
source_dir="${BUSINESS_SITE_SOURCE:?set BUSINESS_SITE_SOURCE to the reviewed business-site checkout}"
revision=7896a5d068e3153255eced1dcafc2862e266aa6e
fail() {
  printf 'FAIL: client work portal: %s\n' "$1" >&2
  exit 1
}
export GIT_NO_LAZY_FETCH=1
[[ "$(git -C "$source_dir" rev-parse HEAD)" == "$revision" ]] || fail "expected business-site at $revision"

# Add the profile test to an archive of committed sources. Neither checkout is changed.
work="$(mktemp -d)"
trap 'rm -rf "$work"' EXIT
git -C "$source_dir" archive "$revision" server | tar -xf - -C "$work"
target="$work/server/internal/identity/platform_client_work_test.go"
[[ ! -e "$target" ]] || fail 'unexpected fixture collision'
cp "$root/scripts/tests/client-work/testdata/portal/identity_test.go" "$target"

export CLIENT_WORK_PROFILE="$root/scripts/client-work/portal.json"
export GOPROXY=off GOWORK=off GOTOOLCHAIN=local GOFLAGS=''
cd "$work/server"
go test -count=1 -mod=readonly -v ./cmd/worker-mcp ./internal/workermcp | tee "$work/tools"
go test -count=1 -mod=readonly -v -run '^Test(PlatformClientWork|OperatorWorker(Policy|Grants|Token)|WorkerConfiguration)' \
  ./internal/identity ./internal/runtimeapp | tee "$work/policy"
grep -q '^--- PASS: TestWorkerMCPDelegatesFourCalls ' "$work/tools" || fail 'four-tool check did not run'
grep -q '^--- PASS: TestPlatformClientWorkIdentity ' "$work/policy" || fail 'identity check did not run'
echo 'PASS: isolated portal identity and worker tools checked offline'
