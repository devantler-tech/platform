#!/usr/bin/env bash
set -euo pipefail

# Pins the exact scope, least-privilege grant and mutation shape of the
# mutate-existing C-0211 retrofit for the default engine-image DaemonSet (#3918).

script_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
test_repo_root="$(cd "${script_dir}/../.." && pwd)"
# shellcheck source=scripts/tests/lib/longhorn-baseline-context.shlib
. "${script_dir}/lib/longhorn-baseline-context.shlib"

verify_longhorn_baseline_variant() {
  local result="$1" expected_target="$2"
  [[ "$(any "${result}" '(.spec.template.spec.containers[0].securityContext // {} | has("seLinuxOptions"))')" == 'true' ]] ||
    fail 'the engine-image container must receive seLinuxOptions'
  [[ "$(any "${result}" '((.spec.template.spec.containers[0].securityContext.seLinuxOptions // {"x":1}) | length) == 0')" == 'true' ]] ||
    fail "the engine-image container's seLinuxOptions must stay empty — never pin a level or type"
  [[ "$(any "${result}" '(.spec.template.spec.containers[0].securityContext | keys | sort | join(",")) == "privileged,seLinuxOptions"')" == 'true' ]] ||
    fail 'the privileged container must keep its existing securityContext — the object must never be replaced'
  [[ "$(any "${result}" '(.spec.updateStrategy.rollingUpdate.maxUnavailable == "100%") and (.spec.selector.matchLabels["longhorn.io/engine-image"] == "ei-493e04e7")')" == 'true' ]] ||
    fail 'the retrofit must leave the manager-owned strategy and selector alone'

  # Near misses stay untouched — another namespace, another engine version, and
  # the csi-plugin DaemonSet that carries its own retrofit.
  [[ "$(docs "${result}" tenant-control "${expected_target}")" == '0' ]] ||
    fail 'the same DaemonSet name in another namespace must stay unchanged'
  [[ "$(docs "${result}" longhorn-system engine-image-ei-a4d05f02)" == '0' ]] ||
    fail 'another engine version must stay unchanged — the CREATE-time rules own it'
  [[ "$(docs "${result}" longhorn-system longhorn-csi-plugin)" == '0' ]] ||
    fail 'the csi-plugin DaemonSet must stay with its own retrofit'
}

run_longhorn_baseline_context "${test_repo_root}" 'longhorn-engine-image' 'engine-image-ei-493e04e7' \
  'engine-image C-0211 retrofit is exact, additive, convergent, and uses a pinned grant.'
