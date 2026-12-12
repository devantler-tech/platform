#!/usr/bin/env bash
set -Eeuo pipefail

usage() {
  echo 'Usage: bash scripts/preview-gitops.sh <prod|local> [base-ref [head-ref]]'
  echo 'Preview the working tree, or compare the base with the working tree or a named commit.'
}

die() {
  printf 'GitOps preview: %s\n' "$*" >&2
  exit 2
}
trap 'die "unable to produce a complete preview"' ERR

if [[ ${1:-} == --help && $# == 1 ]]; then
  usage
  exit 0
fi
case ${1:-} in
  prod | local) cluster=$1 ;;
  *)
    usage >&2
    exit 2
    ;;
esac
[[ $# -le 3 ]] || die 'expected a cluster and up to two Git refs'
if [[ $# -ge 2 ]]; then
  command -v ksail >/dev/null || die 'install KSail with experimental workload diff support'
fi

root_dir="$(git rev-parse --show-toplevel)" || die 'run from a Platform Git checkout'
script_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
scratch="$(mktemp -d)"
trap 'rm -rf "$scratch"' EXIT

# shellcheck source=scripts/flux-render.lib.sh
source "$script_dir/flux-render.lib.sh"

snapshot() {
  local tree=$1 output=$2 work=$3
  local doc rendered_path stage
  flux_render_cluster "$tree" "$tree/clusters/$cluster" "$work"
  yq -N ea -o=json -I=0 '[.] | map(select(. != null))' "$work/root.yaml" >"$work/wiring.json"
  while IFS="$flux_render_tab" read -r doc rendered_path _; do
    stage="$(yq -r '(.metadata.namespace // "default") + "/" + .metadata.name' "$doc")"
    yq -N ea -o=json -I=0 '[.] | map(select(. != null))' "$rendered_path.resolved.yaml" >"$work/resources.json"
    jq -cn --arg stage "$stage" --slurpfile resources "$work/resources.json" \
      '{key: $stage, value: $resources[0]}'
  done <"$work/layers.tsv" >"$work/stages.jsonl"
  jq -nS --slurpfile wiring "$work/wiring.json" --slurpfile stages "$work/stages.jsonl" '
    def ordered: sort_by(.apiVersion, .kind, .metadata.namespace, .metadata.name);
    {
      wiring: ($wiring[0] | ordered),
      stages: ($stages | from_entries | map_values(ordered))
    }' >"$output"
}

archive_ref() {
  local ref=$1 destination=$2 commit
  commit="$(git -C "$root_dir" rev-parse --verify --end-of-options "$ref^{commit}")" ||
    die "cannot resolve Git ref '$ref'"
  mkdir "$destination"
  git -C "$root_dir" archive "$commit" k8s | tar -xf - -C "$destination"
}

redacted_yaml() {
  jq '
    def redact: del(.data, .stringData, .sops, .metadata.annotations["kubectl.kubernetes.io/last-applied-configuration"]);
    walk(if type == "object" and .kind == "Secret" then redact
      elif type == "object" and .apiVersion == "v1" and .kind == "SecretList" and (.items | type) == "array" then
        .items |= map(if type == "object" then redact else . end)
      else . end)
  ' "$@" |
    yq -p=json -o=yaml -P
}

head_tree="$root_dir/k8s"
if [[ $# == 3 ]]; then
  archive_ref "$3" "$scratch/head"
  head_tree="$scratch/head/k8s"
fi
if [[ $# -ge 2 ]]; then
  archive_ref "$2" "$scratch/base"
  snapshot "$scratch/base/k8s" "$scratch/base.json" "$scratch/base-render"
fi
snapshot "$head_tree" "$scratch/head.json" "$scratch/head-render"
if [[ $# == 1 ]]; then
  redacted_yaml "$scratch/head.json"
  exit 0
fi

# Keep Flux ownership visible even when the same identity appears in two stages.
jq -nr --slurpfile before "$scratch/base.json" --slurpfile after "$scratch/head.json" '
  (["wiring"] + (($before[0].stages | keys) + ($after[0].stages | keys) | unique))[]
' >"$scratch/stages"
result=0
while IFS= read -r stage; do
  for tree in base head; do
    jq --arg stage "$stage" '
      {apiVersion: "v1", kind: "List",
       items: (if $stage == "wiring" then .wiring else .stages[$stage] // [] end)}
    ' "$scratch/$tree.json" >"$scratch/$tree.stream.json"
  done
  diff_status=0
  ksail --experimental workload diff --exit-code "$scratch/base.stream.json" "$scratch/head.stream.json" \
    >"$scratch/stage.diff" 2>/dev/null || diff_status=$?
  case $diff_status in
    0) ;;
    2)
      awk -v stage="$stage" '/^## / { $0 = $0 " [" stage "]" } { print }' "$scratch/stage.diff"
      result=1
      ;;
    *) die "KSail could not compare stage '$stage'. Check that your version supports experimental workload diff." ;;
  esac
done <"$scratch/stages" >"$scratch/preview.diff"
cat "$scratch/preview.diff"
exit "$result"
