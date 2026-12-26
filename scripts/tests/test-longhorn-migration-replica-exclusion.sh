#!/usr/bin/env bash
set -euo pipefail

root=$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)
policy="$root/k8s/providers/hetzner/infrastructure/cluster-policies/restrict-storage-to-baseline-workers.yaml"
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

kyverno apply "$policy" --resource "$root/tests/longhorn-migration-replica-exclusion/resources.yaml" --output "$work" --remove-color >"$work/apply.log" 2>&1 || {
  cat "$work/apply.log"
  exit 1
}
found=0
for file in "$work"/*.yaml; do
  [[ -f "$file" ]] || continue
  found=1
  yq -o=json -I=0 ea 'select(.kind == "Node")' "$file" >>"$work/nodes.jsonl"
done
[[ "$found" == 1 ]]
jq -s -e '
  def node($name): [.[]|select(.metadata.name==$name)]|if length==1 then .[0] else error("missing or duplicate fixture") end;
  def fenced($name): node($name)|.spec.allowScheduling==false and .spec.evictionRequested==true;
  def allowed($name): node($name)|.spec.allowScheduling==true and .spec.evictionRequested==false;
  fenced("autoscale-cx43-0123456789abcdef") and
  fenced("autoscale-cx43-1123456789abcdef") and
  fenced("autoscale-longhorn-v1-0123456789abcdef") and
  fenced("autoscale-longhorn-v10-0123456789abcdef") and
  fenced("autoscale-longhorn-v1-10123456789abcdef") and
  allowed("autoscale-longhorn-v1-1123456789abcdef") and
  allowed("autoscale-longhorn-v2-2123456789abcdef") and
  allowed("autoscale-longhorn-v1-f00000000000004") and
  allowed("prod-worker-1")
' "$work/nodes.jsonl" >/dev/null || {
  echo 'replica exclusion did not distinguish protected migration capacity from ordinary compute' >&2
  exit 1
}

# Existing Nodes are fenced by the same policy: Kyverno lists them by this match
# and evaluates each one on its own. A condition or patch that read the request
# could judge a Node by another Node, or by an older copy without its protection.
settings='[.spec.failurePolicy // "Fail", .spec.evaluation.mutateExisting, .spec.targetMatchConstraints, .spec.variables, .spec.matchConstraints]'
[[ "$(yq -o=json '.' "$policy" | jq -c "$settings")" == '["Fail",{"enabled":true},null,null,{"resourceRules":[{"apiGroups":["longhorn.io"],"apiVersions":["v1beta2"],"operations":["CREATE","UPDATE"],"resources":["nodes"]}]}]' ]] || {
  echo 'the policy must fence new, updated and existing Nodes, fail closed, and use no variables' >&2
  exit 1
}
expressions="$(yq '[.spec.matchConditions[].expression, .spec.mutations[].jsonPatch.expression] | join("\n")' "$policy")"
[[ "$expressions" == *'object.metadata.'* ]]
if [[ "$expressions" =~ (request|oldObject|namespaceObject)([^A-Za-z]|$) ]]; then
  echo 'the policy must judge a Node only by the Node itself' >&2
  exit 1
fi

# A Node without a usable spec is fenced too.
printf 'apiVersion: longhorn.io/v1beta2\nkind: Node\nmetadata:\n  name: autoscale-%s\n  namespace: longhorn-system\nspec: %s\n---\n' \
  null null empty '{}' >"$work/odd.yaml"
kyverno apply "$policy" --resource "$work/odd.yaml" --output "$work/odd" --remove-color >"$work/odd.log" 2>&1 || {
  cat "$work/odd.log"
  exit 1
}
[[ "$(for file in "$work/odd"/*.yaml; do yq -o=json -I=0 ea 'select(.kind == "Node") | .spec' "$file"; done | jq -cS . | sort | uniq -c | tr -s ' ')" == ' 2 {"allowScheduling":false,"evictionRequested":true}' ]] || {
  echo 'a Node without a usable spec must be fenced' >&2
  exit 1
}

# A fenced Node must come out the same when it is evaluated again.
mkdir "$work/again"
jq -r '"---\n" + tojson' "$work/nodes.jsonl" | yq -P '.' >"$work/fenced.yaml"
kyverno apply "$policy" --resource "$work/fenced.yaml" --output "$work/again" --remove-color >"$work/again.log" 2>&1 || {
  cat "$work/again.log"
  exit 1
}
canonical() { jq -cS '{name: .metadata.name, spec: .spec}' | sort; }
cmp <(canonical <"$work/nodes.jsonl") \
  <(for file in "$work/again"/*.yaml; do yq -o=json -I=0 ea 'select(.kind == "Node")' "$file"; done | canonical)
echo 'PASS: only armed, exactly named migration pools escape compute-node exclusion; each Node is judged by itself'
