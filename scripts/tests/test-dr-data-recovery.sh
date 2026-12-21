#!/usr/bin/env bash
set -euo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
cd "$root"

yq -o=json '.jobs.rebuild.steps' .github/workflows/dr-rebuild.yaml |
  jq -e '
    def position($id): map(.id) | index($id);
    def step($id): .[position($id)];
    . as $steps |
    ([ "create_cluster", "install_rebuild_flux", "reserve_umami", "reserve_stalwart", "enable_workloads", "publish_platform_manifest",
       "reseed_recovery_credential", "restore_umami", "restore_stalwart", "reconcile", "wait_flux", "restore_velero" ]
      | map(. as $id | $steps | position($id))) as $positions |
    ($positions | all(. != null)) and ($positions == ($positions | sort | unique)) and
    step("create_cluster").env.DR_RESTORE_DATA == "${{ inputs.restore }}" and
    all("install_rebuild_flux", "reserve_umami", "reserve_stalwart", "enable_workloads", "restore_umami", "restore_stalwart", "restore_velero";
      . as $id | $steps | step($id).if == "${{ inputs.restore }}") and
    step("restore_velero").env.BACKUP == "${{ steps.restore_stalwart.outputs.backup }}" and
    step("restore_velero").env.BACKUP_UID == "${{ steps.restore_stalwart.outputs.backup_uid }}"' >/dev/null

scratch="$(mktemp -d)"
trap 'rm -rf "$scratch"' EXIT
export PATH="$scratch:$PATH"
cat >"$scratch/ksail" <<'STUB'
#!/usr/bin/env bash
printf '%s\n' "$*"
STUB
chmod +x "$scratch/ksail"
export GITHUB_ACTIONS=true GITHUB_REPOSITORY=devantler-tech/platform \
  GITHUB_WORKFLOW_REF=devantler-tech/platform/.github/workflows/dr-rebuild.yaml@refs/heads/main \
  GITHUB_RUN_ID=12345678 GITHUB_RUN_ATTEMPT=2 DR_RECOVERY_CUTOFF=2026-12-20T07:00:00Z

[[ "$(DR_RESTORE_DATA=false bash scripts/run-ksail-prod.sh cluster create)" == '--config ksail.prod.yaml cluster create' ]]
held="$(DR_RESTORE_DATA=true bash scripts/run-ksail-prod.sh cluster create)"
[[ "$held" == '--config ksail.prod.yaml cluster create --gitops-engine None' ]]
if GITHUB_WORKFLOW_REF=refs/heads/another DR_RESTORE_DATA=true bash scripts/run-ksail-prod.sh cluster create >"$scratch/refused" 2>&1; then
  echo 'A different workflow started the staged bootstrap.' >&2
  exit 1
fi

kubectl kustomize k8s/bases/infrastructure/umami/configuration |
  yq -o=json -I=0 '.' - |
  jq -se --arg variable '${umami_provisioning_paused:="false"}' '
    def provisioning: .apiVersion == "umami.m.crossplane.io/v1alpha1" and
      (.kind == "Team" or .kind == "User" or .kind == "TeamUser" or .kind == "Website");
    ([.[] | select(provisioning) | .kind] | unique) == ["Team", "TeamUser", "User", "Website"] and
    all(.[]; .metadata.annotations["crossplane.io/paused"] == (if provisioning then $variable else null end))
  ' >/dev/null
kubectl kustomize k8s/clusters/prod |
  yq -o=json -I=0 '.' - |
  jq -se '
    [.[] | select(.apiVersion == "kustomize.toolkit.fluxcd.io/v1" and .kind == "Kustomization") |
      select(any(.spec.postBuild.substituteFrom[]?; . == {
        kind:"ConfigMap", name:"umami-rebuild-archive", optional:true
      })) | .metadata.name] | sort == ["infrastructure", "infrastructure-services"]
  ' >/dev/null

export REBUILD_FIXTURES="$scratch"
cat >"$scratch/kubectl" <<'STUB'
#!/usr/bin/env bash
set -euo pipefail
[[ "$1" == --context && "$2" == admin@prod ]]
shift 2
case "$*" in
  'get namespace kube-system '*)
    printf '2026-12-20T08:00:00Z' ;;
  '-n flux-system get fluxinstances.fluxcd.controlplane.io flux -o json')
    printf '{"spec":{"sync":{"kind":"OCIRepository","url":"oci://ghcr.io/devantler-tech/platform/manifests","ref":"latest","path":"./clusters/dr-reserved-12345678-2"}}}' ;;
  '-n flux-system get kustomizations.kustomize.toolkit.fluxcd.io -o json')
    printf '{"items":[{"metadata":{"name":"flux-system"},"spec":{"path":"./clusters/dr-reserved-12345678-2"}}]}' ;;
  '-n flux-system create configmap umami-rebuild-archive '*)
    [[ "$6" == --from-literal=umami_backup_server=umami-db-dr-12345678-2 ]]
    [[ "$7" == '--from-literal=umami_provisioning_paused="true"' ]]
    jq -n --arg archive "${6#*=umami_backup_server=}" --arg paused "${7#*=umami_provisioning_paused=}" \
      '{data:{umami_backup_server:$archive,umami_provisioning_paused:$paused}}' ;;
  'create -f -')
    manifest="$(cat)"
    if [[ "$manifest" == '{'* ]]; then
      printf '%s\n' "$manifest" >"$REBUILD_FIXTURES/umami-state"
    else
      printf '%s\n' "$manifest" >"$REBUILD_FIXTURES/umami.admission"
    fi ;;
  '-n flux-system get configmap umami-rebuild-archive -o json')
    cat "$REBUILD_FIXTURES/umami-state" ;;
  'get validatingadmissionpolicybinding/dr-umami-archive-12345678-2 -o json')
    printf '{"spec":{"policyName":"dr-umami-archive-12345678-2","validationActions":["Deny"]}}' ;;
  *)
    printf 'Unexpected recovery action in fixture: %s\n' "$*" >&2
    exit 1 ;;
esac
STUB
chmod +x "$scratch/kubectl"
bash scripts/dr-restore-umami.sh prepare
jq -e '
  .data == {umami_backup_server:"umami-db-dr-12345678-2",umami_provisioning_paused:"\"true\""} and
  .metadata.labels["reconcile.fluxcd.io/watch"] == "Enabled"
' "$scratch/umami-state" >/dev/null
yq -o=json -I=0 '.' "$scratch/umami.admission" |
  jq -se '
    [.[] | select(.metadata.name == "dr-umami-provisioning-12345678-2")] |
    [map(select(.kind == "ValidatingAdmissionPolicy"))[], map(select(.kind == "ValidatingAdmissionPolicyBinding"))[]] |
    length == 2 and
    .[0].spec.failurePolicy == "Fail" and
    .[0].spec.matchConstraints.resourceRules == [{
      operations:["CREATE","UPDATE"], apiGroups:["umami.m.crossplane.io"], apiVersions:["v1alpha1"],
      resources:["teams","users","teamusers","websites"]
    }] and
    .[0].spec.matchConditions[0].expression == "request.namespace == \"umami\"" and
    (.[0].spec.validations[0].expression | endswith("object.metadata.annotations[\"crossplane.io/paused\"] == \"true\"")) and
    .[1].spec == {policyName:"dr-umami-provisioning-12345678-2", validationActions:["Deny"]}
  ' >/dev/null
if bash scripts/dr-rebuild-flux.sh enable >"$scratch/refused" 2>&1 ||
  ! grep -Fq 'The fresh cluster is missing an Umami recovery admission guard.' "$scratch/refused"; then
  echo 'The rebuild must keep Flux held when its provisioning guard is missing.' >&2
  exit 1
fi
awk '
  /"\$work\/restore" wal/ { wal = NR }
  /patch configmap "\$state_name"/ { release = NR }
  / delete "validatingadmissionpolicybinding\/\$provisioning_policy"/ { remove = NR }
  END { if (!(wal && wal < release && release < remove)) exit 1 }
' scripts/dr-restore-umami.sh

backup_uid=1a1a1a1a-1234-1234-1234-123456789012
source_uid=2a2a2a2a-1234-1234-1234-123456789012
target_uid=3a3a3a3a-1234-1234-1234-123456789012
snapshot=fedcba9876543210fedcba9876543210
backup=velero-daily-full-20261220021500
jq -n --arg name "$backup" --arg uid "$backup_uid" '{
  metadata:{name:$name,uid:$uid},
  status:{startTimestamp:"2026-12-20T02:15:00Z",completionTimestamp:"2026-12-20T02:48:00Z"}
}' >"$scratch/backup.json"
fixture="$(jq -n --arg name "$backup" --arg backup "$backup_uid" --arg source "$source_uid" --arg snapshot "$snapshot" '{
  items:[{
    apiVersion:"velero.io/v1",kind:"PodVolumeBackup",
    metadata:{uid:"12345678-1234-1234-1234-123456789012",namespace:"velero",
      labels:{"velero.io/backup-uid":$backup,"velero.io/pvc-uid":$source},
      ownerReferences:[{apiVersion:"velero.io/v1",kind:"Backup",name:$name,uid:$backup,controller:true}]},
    spec:{volume:"data-1x",backupStorageLocation:"default",uploaderType:"kopia",
      pod:{name:"private-mail-0",namespace:"private-mail",uid:"abcdabcd-1234-1234-1234-123456789012"}},
    status:{phase:"Completed",snapshotID:$snapshot,progress:{bytesDone:1024,totalBytes:1024},
      completionTimestamp:"2026-12-20T02:40:00Z"}
  }]
}')"

select_snapshot() {
  jq -er --arg name "$backup" --arg claim "$target_uid" --slurpfile backup "$scratch/backup.json" \
    -f scripts/select-stalwart-rebuild-snapshot.jq
}

[[ "$(select_snapshot <<<"$fixture")" == "$snapshot" ]]
for broken in \
  '.items += .items' \
  '.items[0].metadata.ownerReferences[0].controller = false' \
  ".items[0].metadata.labels[\"velero.io/pvc-uid\"] = \$target" \
  '.items[0].spec.volume = "data"' \
  '.items[0].status.phase = "InProgress"' \
  '.items[0].status.progress.bytesDone = 1' \
  '.items[0].status.completionTimestamp = "2026-12-20T02:48:01Z"' \
  '.items[0].status.snapshotID = "missing"'; do
  changed="$(jq -c --arg target "$target_uid" "$broken" <<<"$fixture")"
  if select_snapshot <<<"$changed" >/dev/null 2>&1; then
    printf 'Accepted invalid Stalwart backup receipt (%s).\n' "$broken" >&2
    exit 1
  fi
done
printf 'Protected rebuild reserves both destinations, then restores Stalwart and Umami before final readiness.\n'
