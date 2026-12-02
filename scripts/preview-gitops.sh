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
  jq 'walk(if type == "object" and .kind == "Secret" then
    del(.data, .stringData, .sops, .metadata.annotations["kubectl.kubernetes.io/last-applied-configuration"])
    else . end)' "$1" |
    yq -p=json -o=yaml -P
}

head_tree="$root_dir/k8s"
head_label=working-tree
if [[ $# == 3 ]]; then
  archive_ref "$3" "$scratch/head"
  head_tree="$scratch/head/k8s"
  head_label=$3
fi
if [[ $# -ge 2 ]]; then
  archive_ref "$2" "$scratch/base"
  snapshot "$scratch/base/k8s" "$scratch/base.json" "$scratch/base-render"
  redacted_yaml "$scratch/base.json" >"$scratch/base.yaml"
fi
snapshot "$head_tree" "$scratch/head.json" "$scratch/head-render"
if [[ $# == 1 ]]; then
  redacted_yaml "$scratch/head.json"
  exit 0
fi

redacted_yaml "$scratch/head.json" >"$scratch/head.yaml"
diff_status=0
diff -u -L "$2/$cluster" -L "$head_label/$cluster" "$scratch/base.yaml" "$scratch/head.yaml" || diff_status=$?
[[ $diff_status -le 1 ]] || die 'cannot compare the rendered manifests'

# Report a changed payload even when its redacted resource is identical.
jq -nr --slurpfile before "$scratch/base.json" --slurpfile after "$scratch/head.json" '
  def secrets:
    [{key: "wiring", value: .wiring}] + (.stages | to_entries)
    | map(.key as $stage | .value[] | select(.kind == "Secret") |
      {key: ([$stage, (.metadata.namespace // "default"), .metadata.name] | join("/")),
       value: {data, stringData, sops,
         lastApplied: .metadata.annotations["kubectl.kubernetes.io/last-applied-configuration"]}})
    | from_entries;
  ($before[0] | secrets) as $base | ($after[0] | secrets) as $head
  | ($base | keys[]) as $name
  | select(($head | has($name)) and $base[$name] != $head[$name])
  | "Secret content changed: \($name)"' >"$scratch/secret-changes.txt"
cat "$scratch/secret-changes.txt"
if [[ $diff_status == 1 || -s "$scratch/secret-changes.txt" ]]; then
  exit 1
fi
