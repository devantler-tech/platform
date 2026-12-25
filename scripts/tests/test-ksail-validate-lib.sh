#!/usr/bin/env bash

# One refused schema download must not fail an authorization test; downloads that
# keep failing must, and a real rejection is never tried again (#5012). The stub
# below stands in for ksail.
set -euo pipefail

root_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
# shellcheck source=/dev/null
source "${root_dir}/scripts/tests/lib/ksail-validate.shlib"
scratch="$(mktemp -d)"
trap 'rm -rf "${scratch}"' EXIT
export KSAIL_VALIDATE_RETRY_DELAY=0
readonly refused='failed downloading schema at https://example.invalid/x.json: giving up after 3 attempt(s)'

# Print the supplied failure message to stderr and stop the test.
fail() {
  printf 'FAIL: %s\n' "$1" >&2
  exit 1
}

# Record the call, then fail with ${message} and status 7 while calls number at most ${failures}.
ksail() {
  printf '%s\n' "$*" >>"${scratch}/calls"
  if [ "$(wc -l <"${scratch}/calls")" -gt "${failures}" ]; then
    printf 'valid\n'
    return 0
  fi
  printf '%s\n' "${message}" >&2
  return 7
}

# Expect status $3, output $4 and $5 calls when the first $1 runs fail with message $2.
expect() {
  failures="$1" message="$2"
  : >"${scratch}/calls"
  local output status=0
  output="$(ksail_validate workload validate a.yaml 2>/dev/null)" || status=$?
  [ "${status}" -eq "$3" ] || fail "${failures} x '${message}' ended with status ${status}, not $3"
  [ "${output}" = "$4" ] || fail "${failures} x '${message}' printed '${output}', not '$4'"
  [ "$(grep -cFx 'workload validate a.yaml' "${scratch}/calls")" -eq "$5" ] ||
    fail "${failures} x '${message}' must make exactly $5 identical calls"
}

expect 0 '' 0 valid 1
expect 1 "${refused}" 0 valid 2
expect 2 "${refused}" 0 valid 3
expect 3 "${refused}" 7 "${refused}" 3
expect 1 'rule "restrict-example" refused the object' 7 'rule "restrict-example" refused the object' 1
expect 1 'could not find schema for Example' 7 'could not find schema for Example' 1

# The authorization tests validate through the helper, never with a bare ksail call.
for name in isolated-chart-namespace-rules production-authorization-rules; do
  path="${root_dir}/scripts/tests/test-${name}.sh"
  grep -qE '^[^#]*ksail_validate ' "${path}" || fail "${name} must validate with ksail_validate"
  if grep -nE '^[^#]*ksail (--config .* )?workload validate' "${path}"; then
    fail "${name} must not call ksail workload validate directly"
  fi
done

# Neither does a workflow step, on main and on a production deploy included.
if grep -nE '^[^#]*ksail (--config .* )?workload validate' "${root_dir}"/.github/workflows/*.yaml; then
  fail 'a workflow must validate with ksail_validate'
fi
printf 'PASS: refused schema downloads are retried twice, and every other result is returned at once\n'
