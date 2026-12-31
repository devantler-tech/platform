#!/usr/bin/env bash
# Tests that no server is replaced while a volume's engine is fixed to it.
set -euo pipefail
cd "$(dirname "$0")/../.."
work=$(mktemp -d)
trap 'rm -rf "${work}"' EXIT

fail() {
  echo "FAIL: $*" >&2
  exit 1
}
check() { bash scripts/require-free-engines.sh "${work}/volumes" "${work}/servers" >/dev/null 2>&1; }

echo '{"items":[{"metadata":{"name":"old-1"}},{"metadata":{"name":"old-2"}}]}' >"${work}/servers"
echo '{"items":[{"spec":{"engineNodeID":""}},{"spec":{"engineNodeID":"store"}},{"spec":{}}]}' >"${work}/volumes"
check || fail 'free engines stopped the replacement'
echo '{"items":[{"spec":{"engineNodeID":""}},{"spec":{"engineNodeID":"old-2"}}]}' >"${work}/volumes"
check && fail 'an engine that is fixed to a leaving server passed'
for bad in '' '{}' '{"items":[]}' 'no JSON'; do
  echo "${bad}" >"${work}/volumes"
  check && fail "unreadable volumes passed: ${bad}"
done
echo '{"items":[{"spec":{"engineNodeID":""}}]}' >"${work}/volumes"
echo '{"items":[]}' >"${work}/servers"
check && fail 'an empty list of servers passed'
echo 'PASS: a server leaves only when no engine is fixed to it'
