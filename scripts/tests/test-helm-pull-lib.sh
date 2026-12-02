#!/usr/bin/env bash

# A chart download that fails once must not fail a test; one that keeps failing
# must, naming the chart (#6926). The stub below stands in for helm.
set -euo pipefail

root_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
# shellcheck source=/dev/null
source "${root_dir}/scripts/tests/lib/helm-pull.lib.sh"
scratch="$(mktemp -d)"
trap 'rm -rf "${scratch}"' EXIT
export HELM_PULL_RETRY_DELAY=0

# Print the supplied failure message to stderr and stop the test.
fail() {
  printf 'FAIL: %s\n' "$1" >&2
  exit 1
}

# Record the call, then fail with status 7 while calls number at most ${failures}.
helm() {
  printf '%s\n' "$*" >>"${scratch}/calls"
  [ "$(wc -l <"${scratch}/calls")" -gt "${failures}" ] || return 7
}

# Expect status $2 after $3 calls when the first $1 downloads fail.
expect() {
  failures="$1"
  : >"${scratch}/calls"
  local status=0
  helm_pull demo --version 1.2.3 2>"${scratch}/stderr" || status=$?
  [ "${status}" -eq "$2" ] || fail "${failures} failed downloads ended with status ${status}, not $2"
  [ "$(grep -cFx 'pull demo --version 1.2.3' "${scratch}/calls")" -eq "$3" ] ||
    fail "${failures} failed downloads must make exactly $3 identical calls"
}

expect 0 0 1
[ ! -s "${scratch}/stderr" ] || fail 'a working download must print nothing'
expect 1 0 2
expect 2 0 3
expect 3 7 3
grep -qF 'chart demo was not downloaded' "${scratch}/stderr" || fail 'a lost download must name the chart'

# A caller's own `set -e` must stop on a lost download.
if bash -c 'set -euo pipefail; source "$1"; helm() { return 7; }; helm_pull demo; echo reached' _ \
  "${root_dir}/scripts/tests/lib/helm-pull.lib.sh" >"${scratch}/stdout" 2>/dev/null; then
  fail 'a lost download must stop its test'
fi
[ ! -s "${scratch}/stdout" ] || fail 'a test must not continue without its chart'

# Every test downloads through the helper, and none renders a chart from its repository.
unguarded="$(grep -nE '^[^#]*(^|[[:space:]])helm (pull|template .*--repo)' "${root_dir}"/scripts/tests/test-*.sh |
  grep -vE '/test-(guard-[a-z-]+|helm-pull-lib)\.sh:' || true)"
[ -z "${unguarded}" ] || fail "download charts with helm_pull: ${unguarded}"
printf 'PASS: chart downloads are retried twice, and a lost one fails its test by name\n'
