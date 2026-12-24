#!/usr/bin/env bash
set +x
set -euo pipefail

cd "$(dirname "${BASH_SOURCE[0]}")/.."
# shellcheck source=scripts/stage-rehearsal-workflow.shlib
source scripts/stage-rehearsal-workflow.shlib
wait_seconds=${5:-600}
if [[ $# -lt 4 || $# -gt 5 || ! $2 =~ ^(upgrade|fresh)$ || ! -f $3 || ! -f $4 ||
  ! $wait_seconds =~ ^[1-9][0-9]{0,3}$ ]] ||
  ! require_stage_rehearsal_workflow; then
  echo 'Usage: verify-stage-rehearsal-graph.sh <workspace> <upgrade|fresh> <graph projection> <artifact receipt> [wait seconds]' >&2
  exit 1
fi

work=$(cd -- "$1" && pwd -P)
projection=$3
receipt=$4
identity=$(bash scripts/verify-stage-rehearsal-cluster.sh "$work" "$2")
unset HCLOUD_TOKEN
if ! jq -e --argjson actual "$identity" '
  .name == $actual.name and .kubeSystemUID == $actual.kubeSystemUID and
    (.artifactDigest | test("^sha256:[a-f0-9]{64}$")) and
    (.sourceRevision | test("^[a-f0-9]{40}$"))
' "$receipt" >/dev/null; then
  echo 'The Stage artifact is not bound to this cluster.' >&2
  exit 1
fi
cluster_name=$(jq -er '.name' <<<"$identity")
digest=$(jq -er '.artifactDigest' "$receipt")
revision=$(jq -er '.sourceRevision' "$receipt")
kube=(kubectl --kubeconfig "$work/kubeconfig.yaml" --context "admin@$cluster_name" --request-timeout=15s)

umask 077
scratch=$(mktemp -d "$work/graph-readback.XXXXXXXX")
trap 'rm -rf -- "$scratch"' EXIT

converged() {
  "${kube[@]}" -n flux-system get ocirepository/stage-rehearsal-source -o json >"$scratch/source.json" &&
    "${kube[@]}" -n flux-system get kustomizations -o json >"$scratch/stages.json" &&
    jq -e --arg digest "$digest" --arg revision "$revision" \
      --slurpfile source "$scratch/source.json" --slurpfile projection "$projection" \
      -f scripts/verify-stage-graph-convergence.jq "$scratch/stages.json" >/dev/null
}

deadline=$((SECONDS + wait_seconds))
until converged; do
  if ((SECONDS >= deadline)); then
    echo 'The Stage graph did not converge at the published digest.' >&2
    exit 1
  fi
  sleep 5
done

jq -er '.ownership[] | (.id + [.owner, (.productionPruneProtected | tostring)]) | join("|")' \
  "$projection" >"$scratch/ownership"
while IFS='|' read -r group kind namespace name owner prune_protected; do
  type="$(tr '[:upper:]' '[:lower:]' <<<"$kind")${group:+.$group}"
  args=(get "$type" "$name")
  if [[ -n $namespace ]]; then args+=(-n "$namespace"); fi
  uid=$("${kube[@]}" "${args[@]}" -o json |
    jq -er --arg owner "$owner" --arg protected "$prune_protected" '
      select(.metadata.deletionTimestamp == null and
        .metadata.labels["kustomize.toolkit.fluxcd.io/name"] == $owner and
        .metadata.labels["kustomize.toolkit.fluxcd.io/namespace"] == "flux-system" and
        ($protected != "true" or .metadata.annotations["kustomize.toolkit.fluxcd.io/prune"] == "disabled")) |
      .metadata.uid | select(test("^[a-f0-9-]{36}$"))
    ')
  inventory_id="${namespace}_${name}_${group}_${kind}"
  jq -e --arg owner "$owner" --arg id "$inventory_id" '
    [.items[] | select(any(.status.inventory.entries[]?; .id == $id)) | .metadata.name] == [$owner]
  ' "$scratch/stages.json" >/dev/null
  jq -cn --arg group "$group" --arg kind "$kind" --arg namespace "$namespace" --arg name "$name" \
    --arg owner "$owner" --arg uid "$uid" --argjson protected "$prune_protected" \
    '{id:[$group,$kind,$namespace,$name],owner:$owner,uid:$uid,pruneProtected:$protected}'
done <"$scratch/ownership" >"$scratch/verified.jsonl"

jq -s --slurpfile receipt "$receipt" --slurpfile projection "$projection" '
  $receipt[0] + {stages:$projection[0].stages, excludedHealthChecks:$projection[0].excludedHealthChecks, ownership:.}
' "$scratch/verified.jsonl"
