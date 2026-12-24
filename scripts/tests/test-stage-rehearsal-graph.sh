#!/usr/bin/env bash
set -euo pipefail

cd "$(dirname "${BASH_SOURCE[0]}")/../.."
scratch=$(mktemp -d)
trap 'rm -rf -- "$scratch"' EXIT

jq -n '{
  sourceRevision:"baseline", artifactDigest:"before", kubeSystemUID:"cluster",
  stages:["infrastructure-services","apps","infrastructure-operations"],
  ownership:[
    {id:["apps","StatefulSet","private-mail","private-mail"],uid:"mail",owner:"infrastructure-services"},
    {id:["","PersistentVolumeClaim","private-mail","email-data-encrypted-1x"],uid:"claim",owner:"infrastructure-services"},
    {id:["batch","CronJob","healthchecks","alert-publisher-heartbeat"],uid:"heartbeat",owner:"infrastructure-services"},
    {id:["postgresql.cnpg.io","Cluster","umami","umami-db"],uid:"database",owner:"infrastructure",pruneProtected:false}
  ]
}' >"$scratch/before.json"
jq '
  .sourceRevision = "candidate" | .artifactDigest = "after" |
  .stages |= map(select(. != "infrastructure-services")) |
  .ownership |= map(if .owner == "infrastructure-services" then .pruneProtected = true |
    .owner = (if .id[1] == "CronJob" then "infrastructure-operations" else "apps" end) else . end) |
  .excludedHealthChecks = []
' "$scratch/before.json" >"$scratch/after.json"
jq -es -f scripts/verify-stage-graph-handoff.jq "$scratch/before.json" "$scratch/after.json" |
  jq -e '.objectsPreserved == 3 and .stagesAfter == .stagesBefore - 1' >/dev/null

for change in '.ownership[0].uid = "recreated"' '.kubeSystemUID = "fresh"' '.ownership[2].owner = "apps"' \
  '.ownership[1].pruneProtected = false'; do
  jq "$change" "$scratch/after.json" >"$scratch/invalid.json"
  if jq -es -f scripts/verify-stage-graph-handoff.jq "$scratch/before.json" "$scratch/invalid.json" >/dev/null; then
    echo "The Stage verifier accepted an invalid ownership handoff." >&2
    exit 1
  fi
done

# Umami's database keeps its owner during the upgrade, so it is compared directly.
for change in '.ownership[3].uid = "recreated"' 'del(.ownership[3])'; do
  jq "$change" "$scratch/after.json" >"$scratch/invalid.json"
  if jq -es -f scripts/verify-stage-graph-handoff.jq "$scratch/before.json" "$scratch/invalid.json" >/dev/null; then
    echo "The Stage verifier accepted an upgrade that replaced the Umami database: $change" >&2
    exit 1
  fi
done

# Render a small graph. A health check stays when Stage has its resource, and is
# reported as excluded when it does not.
fixture="$scratch/checkout/k8s/clusters/prod"
mkdir -p "$fixture" "$scratch/resources/infrastructure" "$scratch/artifact"
fixture_stages=()
for layer in bootstrap infrastructure-controllers infrastructure apps; do
  for name in "$layer" "$layer-tests"; do
    mkdir -p "$fixture/$name"
    printf 'resources: []\n' >"$fixture/$name/kustomization.yaml"
    dependencies='[]'
    if [[ $name == *-tests ]]; then dependencies="[{name: $layer}]"; fi
    cat >"$fixture/$name.yaml" <<YAML
apiVersion: kustomize.toolkit.fluxcd.io/v1
kind: Kustomization
metadata: {name: $name, namespace: flux-system}
spec:
  interval: 1m
  prune: true
  path: clusters/prod/$name
  dependsOn: $dependencies
  sourceRef: {kind: OCIRepository, name: flux-system}
YAML
    fixture_stages+=("$name.yaml")
  done
done
cat >>"$fixture/apps.yaml" <<'YAML'
  healthChecks:
    - {apiVersion: postgresql.cnpg.io/v1, kind: Cluster, name: umami-db, namespace: umami}
    - {apiVersion: postgresql.cnpg.io/v1, kind: Cluster, name: umami-db, namespace: other}
    - {apiVersion: pkg.crossplane.io/v1, kind: Provider, name: production-only}
YAML
printf 'resources: [%s]\n' "$(
  IFS=,
  echo "${fixture_stages[*]}"
)" >"$fixture/kustomization.yaml"
cat >"$scratch/resources/infrastructure/database.yaml" <<'YAML'
apiVersion: postgresql.cnpg.io/v1
kind: Cluster
metadata: {name: umami-db, namespace: umami}
YAML
bash scripts/render-stage-rehearsal-graph.sh "$scratch/checkout" "$scratch/resources" "$scratch/artifact" \
  >"$scratch/rendered.json"
jq -e '
  [.dependencyContract[] | select(.name == "apps") | .healthChecks[] | [.kind,.namespace,.name]]
    == [["Cluster","umami","umami-db"]] and
  ([.excludedHealthChecks[] | [.stage,.check.kind,.check.namespace,.check.name]] | sort)
    == ([["apps","Cluster","other","umami-db"],["apps","Provider",null,"production-only"]] | sort)
' "$scratch/rendered.json" >/dev/null || {
  echo 'The Stage graph did not keep exactly the health checks for its own resources.' >&2
  exit 1
}

digest=sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef
revision=0123456789abcdef0123456789abcdef01234567
jq -n --arg digest "$digest" --arg revision "$revision" '{
  metadata:{generation:2}, spec:{ref:{digest:$digest}},
  status:{artifact:{revision:$digest, metadata:{"org.opencontainers.image.revision":("stage@sha1:" + $revision)}},
    conditions:[{type:"Ready",status:"True",observedGeneration:2}]}
}' >"$scratch/source.json"
jq -n --arg digest "$digest" '
  def stage($name; $dependencies): {
    metadata:{name:$name,generation:2},
    spec:{path:(if $name == "stage-rehearsal-graph" then "./" else "./" + $name end),
      sourceRef:{kind:"OCIRepository",name:"stage-rehearsal-source"},
      prune:true,dependsOn:($dependencies | map({name:.}))},
    status:{lastAppliedRevision:$digest,conditions:[{type:"Ready",status:"True",observedGeneration:2}]}
  };
  {items:[stage("stage-rehearsal-graph"; []), stage("bootstrap"; []),
    stage("bootstrap-tests"; ["bootstrap"]), stage("infrastructure-controllers"; ["bootstrap"]),
    stage("infrastructure-controllers-tests"; ["infrastructure-controllers"]),
    stage("infrastructure"; ["infrastructure-controllers"]),
    stage("infrastructure-tests"; ["infrastructure"]), stage("infrastructure-tenants"; ["infrastructure"]),
    stage("infrastructure-operations"; ["infrastructure"]), stage("apps"; ["infrastructure-tenants"]),
    stage("apps-tests"; ["apps"])]}
' >"$scratch/stages.json"
jq '{stages:[.items[].metadata.name | select(. != "stage-rehearsal-graph")],
  dependencyContract:[.items[] | select(.metadata.name != "stage-rehearsal-graph") |
    {name:.metadata.name, dependsOn:.spec.dependsOn, wait:false, prune:true, force:false,
      deletionPolicy:"MirrorPrune", healthChecks:[], healthCheckExprs:[]}]}
' "$scratch/stages.json" >"$scratch/projection.json"

verify() {
  jq -e --arg digest "$digest" --arg revision "$revision" --slurpfile source "$1" \
    --slurpfile projection "$scratch/projection.json" -f scripts/verify-stage-graph-convergence.jq "$2" >/dev/null
}
verify "$scratch/source.json" "$scratch/stages.json"

for change in '.status.artifact.revision = "old"' '.status.artifact.metadata["org.opencontainers.image.revision"] = "old"' \
  '.status.conditions[0].observedGeneration = 1'; do
  jq "$change" "$scratch/source.json" >"$scratch/invalid.json"
  if verify "$scratch/invalid.json" "$scratch/stages.json"; then
    echo "The Stage verifier accepted an unexpected source: $change" >&2
    exit 1
  fi
done

for change in 'del(.items[10])' '.items[10].spec.dependsOn = [{name:"bootstrap"}]' \
  '.items[10].spec.path = "./apps"' '.items[10].spec.sourceRef.namespace = "other"' \
  '.items[10].spec.sourceRef.kind = "GitRepository"' '.items[10].spec.force = true' \
  '.items[10].spec.suspend = true' '.items[10].status.lastAppliedRevision = "old"' \
  '.items[10].status.conditions[0].observedGeneration = 1'; do
  jq "$change" "$scratch/stages.json" >"$scratch/invalid.json"
  if verify "$scratch/source.json" "$scratch/invalid.json"; then
    echo "The Stage verifier accepted an unexpected graph: $change" >&2
    exit 1
  fi
done

jq -n --arg digest "$digest" --arg revision "$revision" --slurpfile projection "$scratch/projection.json" '
  {sourceRevision:$revision, artifactDigest:$digest, kubeSystemUID:"fresh-cluster", stages:$projection[0].stages,
    ownership:[
      ["helm.toolkit.fluxcd.io", "HelmRelease", "longhorn-system", "longhorn"],
      ["helm.toolkit.fluxcd.io", "HelmRelease", "cnpg-system", "cloudnative-pg"],
      ["helm.toolkit.fluxcd.io", "HelmRelease", "cnpg-system", "plugin-barman-cloud"],
      ["helm.toolkit.fluxcd.io", "HelmRelease", "velero", "velero"],
      ["storage.k8s.io", "StorageClass", "", "longhorn-v2"],
      ["storage.k8s.io", "StorageClass", "", "email-encrypted-v2"],
      ["snapshot.storage.k8s.io", "VolumeSnapshotClass", "", "longhorn-snapshot-vsc"]
    ] | map({id:., uid:.[3], owner:(if .[3] == "email-encrypted-v2" then "apps" else "infrastructure-controllers" end),
      pruneProtected:false})}
' >"$scratch/infrastructure.json"
jq '.artifactDigest = "recovered-digest" | .excludedHealthChecks = [] |
  .ownership += [{id:["apps", "StatefulSet", "private-mail", "private-mail"],
    uid:"mail",owner:"apps",pruneProtected:true}]' "$scratch/infrastructure.json" >"$scratch/recovered.json"
jq -es -f scripts/verify-stage-graph-fresh.jq "$scratch/infrastructure.json" "$scratch/recovered.json" |
  jq -e '.infrastructureObjectsPreserved == 7 and .stages == 10' >/dev/null

for change in '.ownership[0].uid = "recreated"' '.kubeSystemUID = "source-cluster"' \
  '.sourceRevision = "other-candidate"' ".artifactDigest = \$digest" '.stages += ["infrastructure-services"]'; do
  jq --arg digest "$digest" "$change" "$scratch/recovered.json" >"$scratch/invalid.json"
  if jq -es -f scripts/verify-stage-graph-fresh.jq "$scratch/infrastructure.json" "$scratch/invalid.json" >/dev/null; then
    echo "The fresh Stage verifier accepted unexpected recovery evidence: $change" >&2
    exit 1
  fi
done
jq 'del(.ownership[0])' "$scratch/infrastructure.json" >"$scratch/missing.json"
if jq -es -f scripts/verify-stage-graph-fresh.jq "$scratch/missing.json" "$scratch/recovered.json" >/dev/null; then
  echo 'The fresh Stage verifier accepted storage that Flux did not own before recovery.' >&2
  exit 1
fi
jq '.ownership += [{id:["apps", "StatefulSet", "private-mail", "private-mail"],
  uid:"mail",owner:"apps",pruneProtected:true}]' "$scratch/infrastructure.json" >"$scratch/early-app.json"
if jq -es -f scripts/verify-stage-graph-fresh.jq "$scratch/early-app.json" "$scratch/recovered.json" >/dev/null; then
  echo 'The fresh Stage verifier accepted mail running before application recovery.' >&2
  exit 1
fi

mkdir "$scratch/bin"
cat >"$scratch/bin/gh" <<'BASH'
#!/usr/bin/env bash
set -euo pipefail
case "$*" in
  "api repos/devantler-tech/platform/compare/$STAGE_BASE...$STAGE_CANDIDATE?per_page=1")
    jq -n --arg base "$STAGE_BASE" --arg root "$STAGE_MERGE_ROOT" \
      '{base_commit:{sha:$base},merge_base_commit:{commit:{tree:{sha:$root}}}}'
    ;;
  "api repos/devantler-tech/platform/git/trees/$STAGE_MERGE_ROOT")
    jq -n --arg root "$STAGE_MERGE_ROOT" --arg tree "$STAGE_MERGE_K8S" \
      '{sha:$root,truncated:false,tree:[{path:"k8s",type:"tree",sha:$tree}]}'
    ;;
  *) exit 99 ;;
esac
BASH
chmod +x "$scratch/bin/gh"
export PATH="$scratch/bin:$PATH"
export STAGE_BASE=1111111111111111111111111111111111111111
export STAGE_CANDIDATE=2222222222222222222222222222222222222222
export STAGE_MERGE_ROOT=3333333333333333333333333333333333333333
export STAGE_MERGE_K8S=4444444444444444444444444444444444444444
bash .github/scripts/verify-stage-candidate-tree.sh "$STAGE_BASE" "$STAGE_CANDIDATE" "$STAGE_MERGE_K8S"
if bash .github/scripts/verify-stage-candidate-tree.sh \
  "$STAGE_BASE" "$STAGE_CANDIDATE" 5555555555555555555555555555555555555555; then
  echo 'The Stage workflow accepted a candidate missing protected Kubernetes changes.' >&2
  exit 1
fi

echo 'PASS: Stage graph handoff preserves workload and storage UIDs on the same cluster'
echo 'PASS: the rehearsal graph keeps the health checks for its own resources'
echo 'PASS: Stage graph convergence binds the source and all test layers to the intended artifact'
echo 'PASS: the fresh graph owns the storage stack before recovery and preserves it afterward'
echo 'PASS: the Stage candidate includes the protected Kubernetes tree'
