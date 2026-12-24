#!/usr/bin/env bash
set -euo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
legacy=infrastructure-services
operations=infrastructure-operations
owner_key=kustomize.toolkit.fluxcd.io/name
owner_namespace=kustomize.toolkit.fluxcd.io/namespace
phase="${1:-}"
snapshot="${2:-}"

k() {
  "${KUBECTL:-kubectl}" --context "${PLATFORM_CONTEXT:-admin@prod}" --request-timeout=15s "$@"
}

fail() {
  printf '::error::%s\n' "$*" >&2
  exit 1
}

work="$(mktemp -d)"
trap 'rm -rf "$work"' EXIT

render() {
  k kustomize "$root/k8s/providers/hetzner/$1" | yq -N -o=json '.' | jq -s '.' >"$2"
}

metadata() {
  local namespace="$1" resource="$2" name="$3"
  local args=(get "$resource" "$name") attempt result
  if [[ -n "$namespace" ]]; then args+=(-n "$namespace"); fi
  # One dropped connection must not undo a completed handoff.
  for attempt in 1 2 3; do
    if result="$(k "${args[@]}" -o go-template='{{if not .metadata.deletionTimestamp}}{{.metadata.uid}}|{{with .metadata.labels}}{{index . "kustomize.toolkit.fluxcd.io/name"}}|{{index . "kustomize.toolkit.fluxcd.io/namespace"}}{{else}}|{{end}}|{{with .metadata.annotations}}{{index . "kustomize.toolkit.fluxcd.io/prune"}}{{end}}{{end}}')"; then
      printf '%s' "$result"
      return 0
    fi
    if ((attempt < 3)); then sleep 2; fi
  done
  return 1
}

save_handoff() {
  k -n flux-system get kustomization "$legacy" --ignore-not-found -o json >"$work/legacy"
  : >"$snapshot"
  if [[ ! -s "$work/legacy" ]]; then
    printf '%s is already retired; there is nothing to hand over.\n' "$legacy"
    return 0
  fi
  jq -e 'select(.metadata.deletionTimestamp == null and .spec.deletionPolicy == "Orphan") |
    .status.inventory.entries | length > 0' "$work/legacy" >/dev/null ||
    fail 'The retiring Flux Kustomization has no inventory or does not preserve its resources.'
  render apps "$work/apps"
  render infrastructure/operations "$work/operations"
  jq -ern --slurpfile legacy "$work/legacy" --slurpfile apps "$work/apps" --slurpfile ops "$work/operations" '
    def objects($items; $owner):
      $items[] | {owner:$owner, id:([(.metadata.namespace // ""), .metadata.name,
        (.apiVersion | if contains("/") then split("/")[0] else "" end), .kind] | join("_")),
        prune:.metadata.annotations["kustomize.toolkit.fluxcd.io/prune"]};
    [objects($apps[0];"apps"), objects($ops[0];"infrastructure-operations")] as $desired |
    $legacy[0].status.inventory.entries[].id as $id |
    [$desired[] | select(.id == $id)] |
    if length == 1 and .[0].prune == "disabled" then
      [.[0].owner, $id] | join("|")
    else error("a retiring resource must have exactly one prune-protected destination") end
  ' >"$work/moves"
  while IFS='|' read -r owner id; do
    IFS=_ read -r namespace name group kind <<<"$id"
    resource="$(tr '[:upper:]' '[:lower:]' <<<"$kind")${group:+.$group}"
    local entry
    entry="$(metadata "$namespace" "$resource" "$name")" ||
      fail "Could not read the existing identity for $resource/$name."
    IFS='|' read -r uid from from_namespace _ <<<"$entry"
    [[ "$uid" =~ ^[a-f0-9-]{36}$ && "$from" == "$legacy" && "$from_namespace" == flux-system ]] ||
      fail "Could not capture the existing Flux-owned identity for $resource/$name."
    printf '%s|%s|%s\n' "$owner" "$id" "$uid" >>"$snapshot"
  done <"$work/moves"
}

current_inventory() {
  k -n flux-system get kustomizations -o json |
    jq -eRs --rawfile moves "$snapshot" '
      fromjson | .items as $items |
      all($moves | split("\n")[] | select(length > 0) | split("|");
        . as [$owner,$id,$uid] |
        [$items[] | select(any(.status.inventory.entries[]?; .id == $id)) | .metadata.name] == [$owner])
    ' >/dev/null
}

verify_handoff() {
  [[ -f "$snapshot" ]] || fail 'The pre-deployment Flux ownership snapshot is missing.'
  if [[ ! -s "$snapshot" ]]; then
    printf 'No resources were handed over in this deployment.\n'
    return 0
  fi
  k -n flux-system wait --for=delete "kustomization/$legacy" --timeout=10m
  # Operations inventories settle even when an independent health check fails.
  local deadline=$((SECONDS + 1200))
  until current_inventory; do
    ((SECONDS < deadline)) || fail 'The new Flux inventories did not adopt every retiring resource.'
    sleep 5
  done
  while IFS='|' read -r owner id uid; do
    IFS=_ read -r namespace name group kind <<<"$id"
    resource="$(tr '[:upper:]' '[:lower:]' <<<"$kind")${group:+.$group}"
    local entry
    entry="$(metadata "$namespace" "$resource" "$name")" &&
      [[ "$entry" == "$uid|$owner|flux-system|disabled" ]] ||
      fail "The ownership handoff did not preserve $resource/$name."
  done <"$snapshot"
  printf 'Verified the handoff of %d resources.\n' "$(wc -l <"$snapshot")"
}

ready_resource() {
  local kind="$1" resource="$2" namespace="$3" name="$4" condition="$5"
  jq -ce --arg kind "$kind" --arg name "$name" --arg namespace "$namespace" '
    [.[] | select(.kind == $kind and .metadata.name == $name and .metadata.namespace == $namespace)] |
    select(length == 1) | .[0].spec' "$work/operations" >"$work/spec"
  local deadline=$((SECONDS + 1200))
  until k -n "$namespace" get "$resource" "$name" --ignore-not-found -o json |
    jq -e --slurpfile manifest "$work/spec" --arg field "$owner_key" --arg namespace "$owner_namespace" \
      --arg owner "$operations" --arg condition "$condition" --arg kind "$kind" '
      # The API omits empty EnvVar values when it serializes a Job.
      def normalize:
        if $kind == "Job" then
          (.template.spec | (.containers[]?, .initContainers[]?) | .env[]?) |=
            if .valueFrom == null then (.value //= "") | .valueFrom = null else . end
        else . end;
      . as $live | ($manifest[0] | normalize) as $expected | ($live.spec | normalize) as $spec |
      $live.metadata.deletionTimestamp == null and
      $live.metadata.labels[$field] == $owner and $live.metadata.labels[$namespace] == "flux-system" and
      all($expected | paths(type != "object" and type != "array"); . as $path |
        ($spec | getpath($path)) == ($expected | getpath($path))) and
      all($expected | paths(type == "array"); . as $path |
        ($spec | getpath($path) | length) == ($expected | getpath($path) | length)) and
      any($live.status.conditions[]?; .type == $condition and .status == "True" and
        ($condition == "Complete" or .observedGeneration == $live.metadata.generation))
    ' >/dev/null; do
    ((SECONDS < deadline)) || fail "$resource $namespace/$name did not complete deployment readiness."
    sleep 5
  done
}

case "$phase" in
  before-publish)
    [[ -n "$snapshot" ]] || fail 'A Flux ownership snapshot path is required.'
    save_handoff
    ;;
  after-reconcile)
    [[ -n "$snapshot" ]] || fail 'A Flux ownership snapshot path is required.'
    verify_handoff
    ;;
  wait)
    render infrastructure/operations "$work/operations"
    ready_resource HelmRelease helmrelease.helm.toolkit.fluxcd.io testkube testkube Ready
    ready_resource Job job.batch agentic-engineer agent-schedules Complete
    ;;
  *) fail 'Expected before-publish, after-reconcile or wait.' ;;
esac
