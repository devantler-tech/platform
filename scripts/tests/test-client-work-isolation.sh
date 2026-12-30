#!/usr/bin/env bash
# The directory is deliberately absent from every Flux layer. Check both the
# rendered fixture and that neither provider can activate it by accident.
set -euo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
cd "$root"
work="$(mktemp -d)"
trap 'rm -rf "$work"' EXIT
fail() {
  printf 'FAIL: client work: %s\n' "$1" >&2
  exit 1
}

kubectl kustomize scripts/client-work/rehearsal | yq -o=json -I=0 '.' |
  jq -es 'if length == 5 and (map(.kind) | unique | length) == 5
          then INDEX(.kind) else error("unexpected inventory") end' >"$work/resources"

# Scope the deny to this pool even in the privileged worker namespace. Pin
# fields that could grant access implicitly, including workspace and env.
cat >"$work/closed.jq" <<'JQ'
(keys == ["CiliumNetworkPolicy","Namespace","SandboxTemplate","ServiceAccount","WorkerPool"]) and
(.Namespace | .metadata.name == "client-work" and
 .metadata.labels["pod-security.kubernetes.io/enforce"] == "restricted") and
(.ServiceAccount == {
  apiVersion:"v1", kind:"ServiceAccount", automountServiceAccountToken:false,
  metadata:{name:"client-turn-worker", namespace:"agentic-engineer"}}) and
(.CiliumNetworkPolicy == {
  apiVersion:"cilium.io/v2", kind:"CiliumNetworkPolicy",
  metadata:{namespace:"agentic-engineer",name:"isolate-client-turn"},
  spec:{endpointSelector:{matchLabels:{"ate.dev/worker-pool":"client-turn"}},
        egressDeny:[{toEntities:["all"]}]}}) and
(.WorkerPool | .apiVersion == "ate.dev/v1" and .metadata == {
  name:"client-turn",namespace:"agentic-engineer",labels:{
    "kagent.dev/worker-pool-name":"client-turn",
    "kagent.dev/worker-pool-namespace":"agentic-engineer"}} and .spec == {
  replicas:0,
  workerImage:"ghcr.io/kagent-dev/substrate/ateworker-gvisor:v1.1.0@sha256:fe6bac980af991c432ea1ce65c6cc20a38e518fb96593fc0bde9117f5e0ca1d0",
  sandboxClasses:[{name:"gvisor",configRef:{name:"gvisor-default"}}],
  template:{serviceAccountName:"client-turn-worker",
    nodeSelector:{"platform.devantler.tech/client-turn-capacity":"reserved"},
    resources:{requests:{cpu:"3",memory:"6Gi"},limits:{cpu:"3",memory:"6Gi"}}}}) and
(.SandboxTemplate | .apiVersion == "api.kagent.dev/v1alpha3" and
 .metadata == {name:"client-turn",namespace:"client-work"} and .spec == {
  workload:{image:"ghcr.io/kagent-dev/kagent/sandbox-guest@sha256:aa2aca7870655d8825ef7073711b60e44c0c68dec2b4a0cfb5113abc61ece5c4"},
  env:[{name:"HOME",value:"/nonexistent"},{name:"GIT_CONFIG_NOSYSTEM",value:"1"},
       {name:"GIT_TERMINAL_PROMPT",value:"0"}],
  egressPolicyRefs:[],
  substrate:{workerPoolRef:{name:"client-turn",namespace:"agentic-engineer"},
             snapshotPolicy:{location:"gs://ate-snapshots/client-work/"}}})
JQ
check() { jq -e -f "$work/closed.jq" "$1" >/dev/null; }
check "$work/resources" || fail 'review the sandbox, identity, capacity or egress change'
for change in \
  'del(.CiliumNetworkPolicy.spec.egressDeny)' \
  '.CiliumNetworkPolicy.spec.egressDeny[0].toEntities=["world"]' \
  '.CiliumNetworkPolicy.spec.endpointSelector={}' \
  '.ServiceAccount.automountServiceAccountToken=true' \
  '.WorkerPool.spec.replicas=1' \
  'del(.WorkerPool.spec.template.nodeSelector)' \
  '.SandboxTemplate.spec.substrate.workerPoolRef.name="agent-workers"' \
  '.SandboxTemplate.spec.workspace.repositories=[{}]' \
  '.SandboxTemplate.spec.env+=[{name:"KUBECONFIG",value:"/config"}]' \
  '.SandboxTemplate.spec.egressPolicyRefs=[{name:"github"}]' \
  '.Agent={}' '.Secret={}' '.RoleBinding={}' '.CronJob={}' '.PersistentVolumeClaim={}'; do
  jq -e "$change" "$work/resources" >"$work/mutant"
  if check "$work/mutant"; then fail "accepted $change"; fi
done

# Include services (the schedules), agents and every other Flux substage.
for cluster in local prod; do
  kubectl kustomize "k8s/clusters/$cluster" >"$work/wiring"
  yq -N -r 'select(.kind == "Kustomization") | .spec.path' "$work/wiring" >"$work/paths"
  [[ -s "$work/paths" ]] || fail "no Flux paths for $cluster"
  cp "$work/wiring" "$work/render"
  while read -r path; do
    kubectl kustomize "k8s/$path" >>"$work/render"
  done <"$work/paths"
  if grep -E 'client-work|client-turn|worker-mcp' "$work/render" >/dev/null; then
    fail "$cluster reconciles client work"
  fi
done
echo 'PASS: isolated template, no grants, no running workers, no Flux or schedule wiring'
