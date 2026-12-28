#!/usr/bin/env bash
# Kyverno 1.19 cannot look up a kind for apiVersions "*". It logs an error and
# does not watch the kind, so a background policy gets reports for it only while
# another policy names its version (#4929). Admission keeps working. The same goes
# for a "*" group or resource.
# Every such rule of a validating policy therefore needs a second rule that names
# the version for the same groups and resources.

set -euo pipefail

root_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
readonly root_dir

# Selects the policies that report on existing objects.
readonly reporting='select((.kind | IN("ValidatingPolicy", "NamespacedValidatingPolicy",
  "ImageValidatingPolicy", "NamespacedImageValidatingPolicy"))
  and .spec.evaluation.background.enabled != false)'

# Prints "<policy> <group>/<resource>" for each kind selected only through "*". A
# rule without groups, versions or resources is an error, never an empty result.
unnamed_versions() {
  # `inputs` stops at the first error. Without it jq carries on, and its exit code
  # only says whether the last document could be read.
  jq -nr '
    inputs | '"${reporting}"'
    | .metadata.name as $policy
    | [.spec.matchConstraints.resourceRules[]?
       | if ([.apiGroups, .apiVersions, .resources] | all(length > 0)) then . else error("incomplete rule") end
       | .apiGroups[] as $group | .resources[] as $resource | .apiVersions[] as $version
       | {kind: "\($group)/\($resource)", $version}] as $rules
    | ([$rules[] | .kind]
       - [$rules[] | select(.version != "*" and (.kind | contains("*") | not)) | .kind])[]
    | "\($policy) \(.)"
  '
}

fail() {
  printf 'FAIL: %s\n' "$1" >&2
  exit 1
}

policy() {
  printf '{"kind":"'"${3:-ValidatingPolicy}"'","metadata":{"name":"probe"},"spec":{"evaluation":{"background":{"enabled":%s}},"matchConstraints":{"resourceRules":[%s]}}}' "$1" "$2"
}
star='{"apiGroups":["example.com"],"apiVersions":["*"],"resources":["widgets"]}'
named='{"apiGroups":["example.com"],"apiVersions":["v1"],"resources":["widgets"]}'
other='{"apiGroups":["example.com"],"apiVersions":["v1"],"resources":["gadgets"]}'
[[ "$(policy true "${star}" | unnamed_versions)" == 'probe example.com/widgets' ]] || fail 'a rule with only "*" must be found'
[[ "$(policy true "${star},${other}" | unnamed_versions)" == 'probe example.com/widgets' ]] || fail 'a named version of another resource must not count'
[[ -z "$(policy true "${star},${named}" | unnamed_versions)" ]] || fail 'a named version of the same resource must count'
[[ -z "$(policy false "${star}" | unnamed_versions)" ]] || fail 'a policy without background checks must be left alone'
for kind in NamespacedValidatingPolicy ImageValidatingPolicy NamespacedImageValidatingPolicy; do
  [[ "$(policy true "${star}" "${kind}" | unnamed_versions)" == 'probe example.com/widgets' ]] || fail "a ${kind} must be checked too"
done
[[ "$(policy true "${named/example.com/*}" | unnamed_versions)" == 'probe */widgets' ]] || fail 'a "*" group must be found'
# A readable policy follows each unreadable one, as in the real render.
for unreadable in "${other/\"apiVersions\":\[\"v1\"\],/}" "${other/\"v1\"/}" "${other/\"example.com\"/}"; do
  [[ "${unreadable}" != "${other}" ]] || fail 'the unreadable rule must differ'
  ! {
    policy true "${star},${unreadable}"
    policy true "${named}"
  } | unnamed_versions >/dev/null 2>&1 ||
    fail "a rule that cannot be read must be an error: ${unreadable}"
done

rendered="$(kubectl kustomize "${root_dir}/k8s/providers/hetzner/infrastructure" | yq -o=json -I=0 '.')"
[[ "$(jq -r "${reporting} | .metadata.name" <<<"${rendered}" | wc -l)" -ge 10 ]] ||
  fail 'the production policies must render'

# The listener guard keeps "*" alone: the policy it replaces still makes Kyverno
# watch ConfigMaps. #5464 settles this before that policy is removed.
found="$(unnamed_versions <<<"${rendered}")" || fail 'a policy could not be read'
found="$(grep -vx 'restrict-arc-openbao-listener-settings /configmaps' <<<"${found}" || true)"
[[ -z "${found}" ]] || fail "these background policies name no version, so their reports depend on another policy:
${found}"

echo 'Every background validating policy names a version for each kind it reports on.'
