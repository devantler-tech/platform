#!/usr/bin/env bash
set -euo pipefail

if [[ $# != 3 || ! -d $1/k8s/clusters/prod || ! -d $2 || ! -d $3 ]]; then
  echo 'Usage: render-stage-rehearsal-graph.sh <Platform checkout> <Stage resources> <empty artifact directory>' >&2
  exit 1
fi

repo=$(cd -- "$1" && pwd -P)
resources=$(cd -- "$2" && pwd -P)
artifact=$(cd -- "$3" && pwd -P)
if [[ -n $(find "$artifact" -mindepth 1 -maxdepth 1 -print -quit) ]]; then
  echo 'The Stage artifact directory must be empty.' >&2
  exit 1
fi

umask 077
scratch=$(mktemp -d)
trap 'rm -rf -- "$scratch"' EXIT

kubectl kustomize "$repo/k8s/clusters/prod" |
  yq -N -o=json -I=0 'select(.apiVersion == "kustomize.toolkit.fluxcd.io/v1" and .kind == "Kustomization")' |
  jq -es '
    def reaches($name; $trail; $nodes):
      if $trail | index($name) then false
      else all(($nodes[$name].spec.dependsOn // [])[]; reaches(.name; $trail + [$name]; $nodes))
      end;
    . as $stages | (map({key:.metadata.name,value:.}) | from_entries) as $nodes |
    select(length == ($nodes | length) and
      all(["bootstrap","infrastructure-controllers","infrastructure","apps"][]; . as $layer |
        ($nodes | has($layer)) and
        ($nodes[$layer + "-tests"].spec.dependsOn // []) == [{name:$layer}]) and
      all(.[]; .metadata.namespace == "flux-system" and
        (.metadata.name | test("^[a-z0-9][a-z0-9-]*$")) and
        (.spec.path | test("^(clusters/prod|providers/hetzner)(/[a-z0-9-]+)*$")) and
        .spec.sourceRef == {kind:"OCIRepository",name:"flux-system"} and
        all(.spec.dependsOn[]?; .name as $dep | ($nodes | has($dep))))) |
    select(all($stages[]; reaches(.metadata.name; []; $nodes)))
  ' >"$scratch/graph.json"

# Build the owner lookup from the production render. Discard values so SOPS
# documents and provider credentials cannot become part of the Stage artifact.
jq -r '.[] | [.metadata.name,.spec.path] | @tsv' "$scratch/graph.json" >"$scratch/paths"
while IFS=$'\t' read -r owner path; do
  kubectl kustomize "$repo/k8s/$path" |
    yq -N -o=json -I=0 '.' |
    jq -c --arg owner "$owner" '
      select(.kind != null and .metadata.name != null) |
      {owner:$owner, id:[(.apiVersion | split("/") | if length==1 then "" else .[0] end),
        .kind, (.metadata.namespace // ""), .metadata.name],
        prune:.metadata.annotations["kustomize.toolkit.fluxcd.io/prune"]}
    '
done <"$scratch/paths" >"$scratch/production.jsonl"

# The only payloads eligible for publication are the synthetic Stage resources.
shopt -s nullglob
for source in "$resources"/*/*.yaml; do
  fallback=$(basename -- "$(dirname -- "$source")")
  yq -N -o=json -I=0 '.' "$source" | jq -c --arg fallback "$fallback" '
    {fallback:$fallback, object:.}
  '
done >"$scratch/stage.jsonl"

jq -en --slurpfile production "$scratch/production.jsonl" --slurpfile stage "$scratch/stage.jsonl" \
  --slurpfile graph "$scratch/graph.json" '
    def id: [(.apiVersion | split("/") | if length==1 then "" else .[0] end),
      .kind, (.metadata.namespace // ""), .metadata.name];
    # A health check names its resource without metadata.
    def reference_id: {apiVersion,kind,metadata:{name,namespace}} | id;
    def safe:
      (.metadata.name | type == "string" and length > 0) and
      (.status == null and .metadata.uid == null and .metadata.managedFields == null) and
      (.kind | IN("Namespace","PriorityClass","ConfigMap","Service","StatefulSet","Deployment","Job","CronJob",
        "NetworkPolicy","PersistentVolumeClaim","StorageClass","VolumeSnapshotClass","Cluster",
        "HelmRelease","HelmRepository","OCIRepository","FluxInstance","TestWorkflow")) and
      (if .kind == "FluxInstance" then .spec.sync == null
       elif .kind == "HelmRelease" then .spec.kubeConfig == null and (.spec.valuesFrom // []) == []
       elif .kind == "OCIRepository" or .kind == "HelmRepository" then .spec.secretRef == null
       else true end);
    ($graph[0] | map(.metadata.name)) as $names |
    $production | group_by(.id) | map({key:(.[0].id | @json), value:.}) | from_entries as $owners |
    select(($stage | length > 0) and all($stage[]; .object | safe)) |
    [$stage[] | . as $input | ($input.object | id) as $id | ($owners[$id | @json] // []) as $matches |
      if ($matches | length) == 1 then
        {owner:$matches[0].owner, id:$id, productionPruneProtected:($matches[0].prune == "disabled"), object:(
          $input.object |
          if $matches[0].prune == "disabled" then
            .metadata.annotations["kustomize.toolkit.fluxcd.io/prune"] = "disabled" else . end)}
      elif ($matches | length) == 0 and ($names | index($input.fallback)) then
        {owner:$input.fallback, id:$id, productionPruneProtected:false, object:$input.object}
      else error("a Stage object has ambiguous production ownership or an invalid Stage fallback")
      end] as $objects |
    select(($objects | length) == ($objects | map(.id) | unique | length)) |
    {
      objects:$objects,
      graph:[$graph[0][] | .metadata.name as $name |
        {
          apiVersion,kind,metadata:{name:$name,namespace:"flux-system"},
          spec:(.spec | {
            interval,retryInterval,timeout,dependsOn,wait,prune,force,deletionPolicy,healthCheckExprs,
            healthChecks:[.healthChecks[]? as $check | select(any($objects[]; .id == ($check | reference_id))) | $check],
            sourceRef:{kind:"OCIRepository",name:"stage-rehearsal-source"}, path:("./"+$name)
          } | with_entries(select(.value != null)))
        }
      ],
      excludedHealthChecks:[$graph[0][] | .metadata.name as $name | .spec.healthChecks[]? as $check |
        select(all($objects[]; .id != ($check | reference_id))) | {stage:$name, check:$check}]
    }
  ' >"$scratch/projected.json"

jq -r '.graph[] | .metadata.name' "$scratch/projected.json" >"$scratch/names"
while IFS= read -r stage; do
  mkdir "$artifact/$stage"
  jq -c --arg stage "$stage" '.objects[] | select(.owner == $stage) | .object' "$scratch/projected.json" |
    while IFS= read -r object; do printf '%s\n%s\n' '---' "$object"; done >"$artifact/$stage/resources.yaml"
  if [[ -s $artifact/$stage/resources.yaml ]]; then
    printf '%s\n' 'apiVersion: kustomize.config.k8s.io/v1beta1' 'kind: Kustomization' 'resources: [resources.yaml]'
  else
    rm "$artifact/$stage/resources.yaml"
    printf '%s\n' 'apiVersion: kustomize.config.k8s.io/v1beta1' 'kind: Kustomization' 'resources: []'
  fi >"$artifact/$stage/kustomization.yaml"
done <"$scratch/names"

jq -c '.graph[]' "$scratch/projected.json" |
  while IFS= read -r stage; do printf '%s\n%s\n' '---' "$stage"; done >"$artifact/graph.yaml"
printf '%s\n' 'apiVersion: kustomize.config.k8s.io/v1beta1' 'kind: Kustomization' \
  'resources: [graph.yaml]' >"$artifact/kustomization.yaml"
jq '{
  stages: [.graph[].metadata.name],
  dependencyContract: [.graph[] | {name:.metadata.name, dependsOn:(.spec.dependsOn // []),
    wait:(.spec.wait // false), prune:.spec.prune, force:(.spec.force // false),
    deletionPolicy:(.spec.deletionPolicy // "MirrorPrune"),
    healthChecks:(.spec.healthChecks // []), healthCheckExprs:(.spec.healthCheckExprs // [])}],
  excludedHealthChecks,
  ownership: [.objects[] | {id,owner,productionPruneProtected}]
}' \
  "$scratch/projected.json"
