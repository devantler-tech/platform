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
    else . end)' "$@" |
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
fi
snapshot "$head_tree" "$scratch/head.json" "$scratch/head-render"
if [[ $# == 1 ]]; then
  redacted_yaml "$scratch/head.json"
  exit 0
fi

# Match a resource across API versions within its group and reconciliation stage.
jq -nc --slurpfile before "$scratch/base.json" --slurpfile after "$scratch/head.json" '
  def resource_index:
    [{key: "wiring", value: .wiring}] + (.stages | to_entries)
    | map(.key as $stage | .value[] |
      (.apiVersion | split("/") | .[0:-1] | join("/")) as $group |
      {key: ([$stage, $group, .kind, .metadata.namespace,
              (.metadata.name // .metadata.generateName // "<unnamed>")] | @json), value: .})
    | group_by(.key) | map({key: .[0].key, value: map(.value)})
    | from_entries;
  def secret_content:
    map({data, stringData, sops,
         lastApplied: .metadata.annotations["kubectl.kubernetes.io/last-applied-configuration"]});
  ($before[0] | resource_index) as $base | ($after[0] | resource_index) as $head
  | (($base | keys) + ($head | keys) | unique[]) as $key
  | ($base[$key] // []) as $old | ($head[$key] // []) as $new
  | select($old != $new)
  | ($key | fromjson) as [$stage, $_group, $kind, $namespace, $name]
  | {
      heading: "## \($kind) \($namespace // "<unset>")/\($name) [\($stage)]",
      before: $old, after: $new,
      secretChanged: ($kind == "Secret" and ($old | length) > 0 and ($new | length) > 0
                      and ($old | secret_content) != ($new | secret_content))
    }' >"$scratch/changes.jsonl"

result=0
while IFS= read -r resource_change; do
  jq -c '.before[]' <<<"$resource_change" | redacted_yaml >"$scratch/base.yaml"
  jq -c '.after[]' <<<"$resource_change" | redacted_yaml >"$scratch/head.yaml"
  diff_status=0
  diff -u -L "$2/$cluster" -L "$head_label/$cluster" "$scratch/base.yaml" "$scratch/head.yaml" \
    >"$scratch/resource.diff" || diff_status=$?
  [[ $diff_status -le 1 ]] || die 'cannot compare the rendered resource'
  secret_changed="$(jq -r '.secretChanged' <<<"$resource_change")"
  if [[ $diff_status == 0 && $secret_changed != true ]]; then
    continue
  fi
  if [[ $result == 1 ]]; then
    printf '\n'
  fi
  jq -r '.heading' <<<"$resource_change"
  cat "$scratch/resource.diff"
  if [[ $secret_changed == true ]]; then
    printf 'Secret content changed\n'
  fi
  result=1
done <"$scratch/changes.jsonl"
exit "$result"
