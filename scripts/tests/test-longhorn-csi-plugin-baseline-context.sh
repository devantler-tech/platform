#!/usr/bin/env bash
set -euo pipefail

# Pins the exact scope, reused least-privilege grant and mutation shape of the
# mutate-existing C-0211 retrofit for the longhorn-csi-plugin DaemonSet (#3918).

script_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
test_repo_root="$(cd "${script_dir}/../.." && pwd)"
# shellcheck source=scripts/tests/lib/longhorn-baseline-context.shlib
. "${script_dir}/lib/longhorn-baseline-context.shlib"

verify_longhorn_baseline_variant() {
  local result="$1" expected_target="$2"
  for i in 0 1 2; do
    [[ "$(any "${result}" "(.spec.template.spec.containers[${i}].securityContext // {} | has(\"seLinuxOptions\"))")" == 'true' ]] ||
      fail "container ${i} must receive seLinuxOptions"
    [[ "$(any "${result}" "((.spec.template.spec.containers[${i}].securityContext.seLinuxOptions // {\"x\":1}) | length) == 0")" == 'true' ]] ||
      fail "container ${i}'s seLinuxOptions must stay empty — never pin a level or type"
  done
  [[ "$(any "${result}" '.spec.template.spec.containers[0].securityContext.privileged == true')" == 'true' ]] ||
    fail 'the registrar must keep its existing securityContext — the object must never be replaced'
  [[ "$(any "${result}" '(.spec.template.spec.containers[2].securityContext.privileged == true) and (.spec.template.spec.containers[2].securityContext.allowPrivilegeEscalation == true) and ((.spec.template.spec.containers[2].securityContext.capabilities.add | join(",")) == "SYS_ADMIN")')" == 'true' ]] ||
    fail 'the plugin container must keep every existing securityContext field'
  [[ "$(any "${result}" '(.spec.template.spec.containers[1].securityContext | keys | join(",")) == "seLinuxOptions"')" == 'true' ]] ||
    fail 'the liveness probe must gain a securityContext carrying only seLinuxOptions'

  # Near misses stay untouched — the engine images are sequenced on #3918.
  [[ "$(docs "${result}" tenant-control "${expected_target}")" == '0' ]] ||
    fail 'the same DaemonSet name in another namespace must stay unchanged'
  [[ "$(docs "${result}" longhorn-system engine-image-ei-493e04e7)" == '0' ]] ||
    fail 'an engine-image DaemonSet must stay unchanged'
}

run_longhorn_baseline_context "${test_repo_root}" 'longhorn-csi-plugin' 'longhorn-csi-plugin' \
  'longhorn-csi-plugin C-0211 retrofit is exact, additive, convergent, and reuses the pinned grant.'
