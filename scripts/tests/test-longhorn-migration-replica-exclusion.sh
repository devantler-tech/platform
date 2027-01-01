#!/usr/bin/env bash
set -euo pipefail

root=$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)
policy="$root/k8s/providers/hetzner/infrastructure/cluster-policies/restrict-storage-to-baseline-workers.yaml"
fixtures="$root/tests/longhorn-migration-replica-exclusion"
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

fail() {
  printf 'FAIL: %s\n' "$1" >&2
  exit 1
}

# The CLI exercises admission; the policy must also enable mutation of existing
# objects. Use the same exact admission match for that path.
retrofit_error='existing Longhorn Nodes must be protected by mutateExisting'
require_retrofit() {
  if ! yq -e '.spec.evaluation.mutateExisting.enabled == true' "$1" >/dev/null 2>&1; then
    printf '%s\n' "$retrofit_error" >&2
    return 1
  fi
}
require_retrofit "$policy"
yq '.spec.evaluation.mutateExisting.enabled = false' "$policy" >"$work/disabled.yaml"
if require_retrofit "$work/disabled.yaml" 2>"$work/disabled.log"; then
  fail 'the retrofit guard accepted mutateExisting=false'
fi
grep -Fxq "$retrofit_error" "$work/disabled.log" || fail 'the negative control failed for the wrong reason'

yq -o=json '.' "$policy" | jq -e '
  .apiVersion == "policies.kyverno.io/v1" and .kind == "MutatingPolicy" and
  .spec.failurePolicy == "Fail" and .spec.evaluation.admission.enabled != false and
  .spec.targetMatchConstraints == null and
  .spec.matchConstraints == {
    matchPolicy: "Exact",
    namespaceSelector: {matchLabels: {"kubernetes.io/metadata.name": "longhorn-system"}},
    resourceRules: [{apiGroups: ["longhorn.io"], apiVersions: ["v1beta2"],
      operations: ["CREATE", "UPDATE"], resources: ["nodes"]}]
  }
' >/dev/null || fail 'admission and retrofit must use the exact Longhorn Node match'

# The patched fixtures name the expected changes. Everything else, including
# the already fenced Node and unrelated objects, must round-trip unchanged.
yq -o=json -I=0 '.' "$fixtures/patched-resources.yaml" >"$work/patches.jsonl"
yq -o=json -I=0 '.' "$fixtures/resources.yaml" | jq -Ss --slurpfile patches "$work/patches.jsonl" '
  def identity: [.apiVersion, .kind, .metadata.namespace, .metadata.name] | join("/");
  INDEX($patches[]; identity) as $patched | map($patched[identity] // .) | sort_by(identity)
' >"$work/expected.json"

for operation in CREATE UPDATE; do
  out="$work/$operation"
  mkdir "$out"
  KYVERNO_FIXTURE_OPERATION="$operation" yq '.globalValues."request.operation" = strenv(KYVERNO_FIXTURE_OPERATION)' \
    "$fixtures/values.yaml" >"$work/values.yaml"
  if ! kyverno apply "$policy" --resource "$fixtures/resources.yaml" --values-file "$work/values.yaml" \
    --output "$out" --remove-color >"$work/apply.log" 2>&1; then
    cat "$work/apply.log" >&2
    fail "$operation: kyverno apply failed"
  fi
  documents=("$out"/*.yaml)
  [[ -s "${documents[0]}" ]] || fail "$operation: Kyverno wrote no resources"
  yq -o=json -I=0 ea 'select(. != null)' "${documents[@]}" |
    jq -Ss 'sort_by([.apiVersion, .kind, .metadata.namespace, .metadata.name] | join("/"))' >"$work/actual.json"
  diff -u "$work/expected.json" "$work/actual.json" || fail "$operation: replica exclusion changed unexpected fields or targets"
done

echo 'PASS: CREATE and UPDATE fence every autoscaled Longhorn Node in the managed namespace, and the retrofit guard rejects mutateExisting=false'
