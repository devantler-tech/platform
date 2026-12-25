#!/usr/bin/env bash
# Kyverno 1.19 cannot look up a kind for apiVersions "*". It logs an error and
# never watches the kind, so a background policy gets no reports for it, while
# admission keeps working (#4929). Every such rule therefore needs a second rule
# that names the version for the same groups and resources.

set -euo pipefail

root_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
readonly root_dir

# Prints "<policy> <group>/<resource>" for each kind selected only through "*".
unnamed_versions() {
  jq -r '
    select(.kind == "ValidatingPolicy" and .spec.evaluation.background.enabled != false)
    | .metadata.name as $policy
    | [.spec.matchConstraints.resourceRules[]?
       | .apiGroups[] as $group | .resources[] as $resource | .apiVersions[] as $version
       | {kind: "\($group)/\($resource)", $version}] as $rules
    | ([$rules[] | select(.version == "*") | .kind]
       - [$rules[] | select(.version != "*") | .kind])[]
    | "\($policy) \(.)"
  '
}

fail() {
  printf 'FAIL: %s\n' "$1" >&2
  exit 1
}

policy() {
  printf '{"kind":"ValidatingPolicy","metadata":{"name":"probe"},"spec":{"evaluation":{"background":{"enabled":%s}},"matchConstraints":{"resourceRules":[%s]}}}' "$1" "$2"
}
star='{"apiGroups":["example.com"],"apiVersions":["*"],"resources":["widgets"]}'
named='{"apiGroups":["example.com"],"apiVersions":["v1"],"resources":["widgets"]}'
other='{"apiGroups":["example.com"],"apiVersions":["v1"],"resources":["gadgets"]}'
[[ "$(policy true "${star}" | unnamed_versions)" == 'probe example.com/widgets' ]] || fail 'a rule with only "*" must be found'
[[ "$(policy true "${star},${other}" | unnamed_versions)" == 'probe example.com/widgets' ]] || fail 'a named version of another resource must not count'
[[ -z "$(policy true "${star},${named}" | unnamed_versions)" ]] || fail 'a named version of the same resource must count'
[[ -z "$(policy false "${star}" | unnamed_versions)" ]] || fail 'a policy without background checks must be left alone'

rendered="$(kubectl kustomize "${root_dir}/k8s/providers/hetzner/infrastructure" | yq -o=json -I=0 '.')"
[[ "$(jq -r 'select(.kind == "ValidatingPolicy" and .spec.evaluation.background.enabled != false) | .metadata.name' <<<"${rendered}" | wc -l)" -ge 10 ]] ||
  fail 'the production policies must render'

# The listener guard keeps "*" alone: the policy it replaces still makes Kyverno
# watch ConfigMaps. #5464 settles this before that policy is removed.
found="$(unnamed_versions <<<"${rendered}" | grep -vx 'restrict-arc-openbao-listener-settings /configmaps' || true)"
[[ -z "${found}" ]] || fail "these background policies name no version, so they get no reports:
${found}"

echo 'Every background ValidatingPolicy names a version for each kind it reports on.'
