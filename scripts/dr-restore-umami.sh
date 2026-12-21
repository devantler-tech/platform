#!/usr/bin/env bash
set +x
set -euo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
# shellcheck source=scripts/dr-rebuild-context.shlib
source "$root/scripts/dr-rebuild-context.shlib"
namespace=umami
cluster=umami-db
cluster_resource=clusters.postgresql.cnpg.io
backup_resource=backups.postgresql.cnpg.io
state_namespace=flux-system
state_name=umami-rebuild-archive

fail() {
  dr_fail "$@"
}

k() {
  dr_kube "$@"
}

[[ $# == 1 && ("$1" == prepare || "$1" == restore) ]] || fail 'Expected prepare or restore for Umami recovery.'
dr_require_fresh_cluster

run_id="$dr_run"
writer="umami-db-dr-${run_id}"
archive_policy="dr-umami-archive-${run_id}"
provisioning_policy="dr-umami-provisioning-${run_id}"
# Keep the quote characters through Flux substitution so YAML keeps the annotation a string.
paused_value='"true"'
recovered="umami-recovered-${run_id}"
catalogue_job="umami-catalogue-${run_id}"
proof_backup="umami-rebuild-proof-${run_id}"

if [[ "$1" == prepare ]]; then
  dr_require_held_flux
  k -n "$state_namespace" create configmap "$state_name" --from-literal="umami_backup_server=$writer" \
    --from-literal="umami_provisioning_paused=$paused_value" --dry-run=client -o json |
    jq '.metadata.labels["reconcile.fluxcd.io/watch"] = "Enabled"' |
    k create -f - >/dev/null
  # An older signed artifact can bring up Longhorn before publication validates
  # its runtime. Keep that artifact from starting Umami on an earlier archive.
  k create -f - >/dev/null <<EOF
apiVersion: admissionregistration.k8s.io/v1
kind: ValidatingAdmissionPolicy
metadata:
  name: ${archive_policy}
  labels:
    velero.io/exclude-from-backup: "true"
spec:
  failurePolicy: Fail
  matchConstraints:
    resourceRules:
      - operations: ["CREATE", "UPDATE"]
        apiGroups: ["postgresql.cnpg.io"]
        apiVersions: ["v1"]
        resources: ["clusters"]
  matchConditions:
    - name: umami-rebuild-target
      expression: 'request.namespace == "umami" && object.metadata.name == "umami-db"'
  validations:
    - expression: 'object.spec.plugins.exists(p, p.name == "barman-cloud.cloudnative-pg.io" && has(p.isWALArchiver) && p.isWALArchiver && has(p.parameters) && "serverName" in p.parameters && p.parameters.serverName == "${writer}")'
      message: Umami must archive WAL to the destination reserved for this rebuild.
---
apiVersion: admissionregistration.k8s.io/v1
kind: ValidatingAdmissionPolicyBinding
metadata:
  name: ${archive_policy}
  labels:
    velero.io/exclude-from-backup: "true"
spec:
  policyName: ${archive_policy}
  validationActions: ["Deny"]
---
apiVersion: admissionregistration.k8s.io/v1
kind: ValidatingAdmissionPolicy
metadata:
  name: ${provisioning_policy}
  labels:
    velero.io/exclude-from-backup: "true"
spec:
  failurePolicy: Fail
  matchConstraints:
    resourceRules:
      - operations: ["CREATE", "UPDATE"]
        apiGroups: ["umami.m.crossplane.io"]
        apiVersions: ["v1alpha1"]
        resources: ["teams", "users", "teamusers", "websites"]
  matchConditions:
    - name: umami-rebuild-target
      expression: 'request.namespace == "umami"'
  validations:
    - expression: 'has(object.metadata.annotations) && "crossplane.io/paused" in object.metadata.annotations && object.metadata.annotations["crossplane.io/paused"] == "true"'
      message: Keep Umami provisioning paused until rebuild recovery verifies WAL in the new archive.
---
apiVersion: admissionregistration.k8s.io/v1
kind: ValidatingAdmissionPolicyBinding
metadata:
  name: ${provisioning_policy}
  labels:
    velero.io/exclude-from-backup: "true"
spec:
  policyName: ${provisioning_policy}
  validationActions: ["Deny"]
EOF
  exit 0
fi

state_uid="$(k -n "$state_namespace" get configmap "$state_name" -o json |
  jq -er --arg writer "$writer" --arg paused "$paused_value" '
    select(.metadata.deletionTimestamp == null and .data.umami_backup_server == $writer and
      .data.umami_provisioning_paused == $paused) | .metadata.uid |
    strings | select(test("^[a-f0-9-]{36}$"))')" ||
  fail 'The fresh cluster is missing this rebuild archive reservation or provisioning hold.'

umask 077
work="$(mktemp -d "${RUNNER_TEMP:?}/umami-rebuild.XXXXXXXX")"
catalogue_uid=''
original_oid=''
target_primary=''
cleanup() {
  local result=$?
  if [[ -n "$original_oid" ]] && ! restore_connections; then
    printf '::error::The original Umami database connection state could not be restored.\n' >&2
    result=1
  fi
  if [[ -n "$catalogue_uid" ]] && ! delete_catalogue; then
    result=1
  fi
  rm -rf "$work"
  exit "$result"
}
trap cleanup EXIT

delete_catalogue() {
  jq -n --arg uid "$catalogue_uid" \
    '{apiVersion:"v1",kind:"DeleteOptions",propagationPolicy:"Foreground",preconditions:{uid:$uid}}' |
    k delete --raw "/apis/batch/v1/namespaces/$namespace/jobs/$catalogue_job" -f - >/dev/null &&
    k -n "$namespace" wait --for=delete "job/$catalogue_job" --timeout=90s
}

external_secret=externalsecrets.external-secrets.io/umami-db-backup-r2
k -n "$namespace" wait --for=create "$external_secret" --timeout=5m
k -n "$namespace" wait --for=condition=Ready "$external_secret" --timeout=5m
k -n "$namespace" wait --for=create "$cluster_resource/$cluster" --timeout=15m
k -n "$namespace" wait --for="jsonpath={.spec.plugins[0].parameters.serverName}=$writer" "$cluster_resource/$cluster" --timeout=5m
k -n "$namespace" wait --for=condition=Ready "$cluster_resource/$cluster" --timeout=15m
k -n "$namespace" get "$cluster_resource" "$cluster" -o json >"$work/cluster"
k -n "$namespace" get objectstores.barmancloud.cnpg.io "$cluster" -o json >"$work/store"
jq -n --slurpfile cluster "$work/cluster" --slurpfile store "$work/store" \
  '{cluster:$cluster[0],store:$store[0]}' >"$work/observation"

go build -o "$work/restore" "$root/scripts/restore-umami-rebuild"
sidecar="$(k -n cnpg-system get deployment plugin-barman-cloud -o json |
  jq -er '[.spec.template.spec.containers[].env[]? | select(.name == "SIDECAR_IMAGE") | .value] | select(length == 1) | .[0]')"

catalogue() {
  local server=$1
  "$work/restore" catalogue "$DR_RECOVERY_CUTOFF" "$run_id" "$server" "$sidecar" <"$work/observation" |
    k create -f - -o jsonpath='{.metadata.uid}' >"$work/job-uid"
  catalogue_uid="$(cat "$work/job-uid")"
  [[ "$catalogue_uid" =~ ^[a-f0-9-]{36}$ ]] || fail 'Cannot bind the archive catalogue Job.'
  k -n "$namespace" wait --for=condition=Complete "job/$catalogue_job" --timeout=4m >&2
  k -n "$namespace" logs "job/$catalogue_job" >"$work/catalogue"
  delete_catalogue >&2
  catalogue_uid=''
}

"$work/restore" archives "$DR_RECOVERY_CUTOFF" <"$work/observation" \
  3< <(k -n "$namespace" get secret umami-db-backup-r2 -o json) |
  jq -er --arg writer "$writer" 'map(select(. != $writer)) | select(length > 0) | .[]' >"$work/servers"
while IFS= read -r server; do
  catalogue "$server"
  jq -c --arg server "$server" '{server:$server,catalogue:.}' "$work/catalogue"
done <"$work/servers" >"$work/catalogues"
jq -s . "$work/catalogues" |
  "$work/restore" source "$DR_RECOVERY_CUTOFF" >"$work/source"
server="$(jq -er .server "$work/source")"
backup="$(jq -er .backup "$work/source")"

jq -n --arg name "$recovered" --arg namespace "$namespace" '{
  apiVersion:"cilium.io/v2",kind:"CiliumNetworkPolicy",metadata:{name:$name,namespace:$namespace},
  spec:{endpointSelector:{matchLabels:{"cnpg.io/cluster":$name}},
    ingressDeny:[{fromEntities:["all"],toPorts:[{ports:[{port:"5432",protocol:"TCP"}]}]}],
    egressDeny:[{toEndpoints:[{matchLabels:{"k8s:io.kubernetes.pod.namespace":$namespace}}]}]}
}' | k create -f - -o jsonpath='{.metadata.uid}' >"$work/isolation-uid"
"$work/restore" cluster "$DR_RECOVERY_CUTOFF" "$run_id" "$server" "$backup" <"$work/observation" |
  k create -f - >/dev/null
k -n "$namespace" wait --for=condition=Ready "$cluster_resource/$recovered" --timeout=30m

cluster_uid="$(jq -er .metadata.uid "$work/cluster")"
recovered_uid="$(k -n "$namespace" get "$cluster_resource" "$recovered" -o jsonpath='{.metadata.uid}')"

primary() {
  local name=$1 uid=$2 pod
  pod="$(k -n "$namespace" get "$cluster_resource" "$name" -o json |
    jq -er --arg uid "$uid" 'select(.metadata.uid == $uid and .metadata.deletionTimestamp == null) | .status.currentPrimary')"
  [[ "$pod" == "$name"-* ]] || fail 'The Umami database has no bound primary.'
  k -n "$namespace" get pod "$pod" -o json |
    jq -er --arg uid "$uid" --arg name "$name" '
      select(.metadata.deletionTimestamp == null and .status.phase == "Running" and
        .metadata.labels["cnpg.io/cluster"] == $name and
        any(.metadata.ownerReferences[]?; .uid == $uid and .controller == true) and
        any(.status.conditions[]?; .type == "Ready" and .status == "True")) | .metadata.name'
}

psql_at() {
  local pod=$1 database=$2
  shift 2
  k -n "$namespace" exec -i "$pod" -c postgres -- psql -X -w -U postgres -d "$database" -qtAv ON_ERROR_STOP=1 "$@"
}

database_oid() {
  local pod=$1 name=$2
  psql_at "$pod" postgres -v database="$name" <<'SQL'
SELECT oid FROM pg_database WHERE datname = :'database' AND datallowconn;
SQL
}

restore_connections() {
  local pod
  pod="$(primary "$cluster" "$cluster_uid")" || return 1
  psql_at "$pod" postgres -v original_oid="$original_oid" <<'SQL'
SELECT 'ALTER DATABASE umami ALLOW_CONNECTIONS true' FROM pg_database
WHERE datname = 'umami' AND oid = :'original_oid'::oid AND NOT datallowconn
\gexec
SQL
}

source_primary="$(primary "$recovered" "$recovered_uid")"
target_primary="$(primary "$cluster" "$cluster_uid")"
shadow_database="umami_recovery_${GITHUB_RUN_ID}_${GITHUB_RUN_ATTEMPT}"
retained_database="umami_original_${GITHUB_RUN_ID}_${GITHUB_RUN_ATTEMPT}"
team_manifests="$root/k8s/bases/infrastructure/umami/configuration"
site_team="$(yq -er '.metadata.annotations["crossplane.io/external-name"]' "$team_manifests/team-devantler-tech.yaml")"
customer_team="$(yq -er '.metadata.annotations["crossplane.io/external-name"]' "$team_manifests/team-ascoachingogvaner.yaml")"
[[ "$site_team" =~ ^[a-f0-9-]{36}$ && "$customer_team" =~ ^[a-f0-9-]{36}$ && "$site_team" != "$customer_team" ]] ||
  fail 'The declared Umami team identities could not be loaded.'

check_teams() {
  local pod=$1 database=$2 result
  result="$(
    psql_at "$pod" "$database" -v site="$site_team" -v customer="$customer_team" <<'SQL'
SELECT count(*) FROM public.team WHERE team_id IN (:'site'::uuid, :'customer'::uuid);
SQL
  )"
  [[ "$result" == 2 ]] || fail 'The recovered database does not contain both Umami teams.'
}

check_teams "$source_primary" umami
psql_at "$target_primary" postgres -v recovered="$shadow_database" <<'SQL'
CREATE DATABASE :"recovered" OWNER umami TEMPLATE template0;
SQL
# Use the existing Kubernetes API connections to stream the private data.
# Only fixed, data-free diagnostics go to the workflow log.
if ! k -n "$namespace" exec "$source_primary" -c postgres -- pg_dump -w -U postgres -Fc --no-tablespaces umami 2>/dev/null |
  k -n "$namespace" exec -i "$target_primary" -c postgres -- pg_restore -w -U postgres --single-transaction --exit-on-error -d "$shadow_database" >/dev/null 2>&1; then
  fail 'The isolated Umami archive could not be imported into the fresh database server.'
fi
check_teams "$target_primary" "$shadow_database"
[[ "$(primary "$cluster" "$cluster_uid")" == "$target_primary" ]] || fail 'The fresh Umami primary changed before cutover.'
recovered_oid="$(database_oid "$target_primary" "$shadow_database")"
original_oid="$(database_oid "$target_primary" umami)"
[[ "$recovered_oid" =~ ^[0-9]+$ && "$original_oid" =~ ^[0-9]+$ && "$recovered_oid" != "$original_oid" ]] ||
  fail 'The Umami recovery databases could not be identified.'
if ! psql_at "$target_primary" umami -v original_oid="$original_oid" \
  <"$root/scripts/restore-umami-rebuild/fence-cold-database.sql" >/dev/null ||
  ! psql_at "$target_primary" postgres -v original_oid="$original_oid" -v recovered_oid="$recovered_oid" \
    -v recovered_name="$shadow_database" -v retained_name="$retained_database" \
    <"$root/scripts/restore-umami-rebuild/swap-databases.sql" >/dev/null; then
  fail 'The fresh Umami database did not pass the cutover checks.'
fi
original_oid=''
check_teams "$target_primary" umami

[[ "$(k -n "$namespace" get "$cluster_resource" "$cluster" -o jsonpath='{.spec.plugins[0].parameters.serverName}')" == "$writer" ]] ||
  fail 'The Umami archive destination changed after recovery.'
jq -n --arg name "$proof_backup" --arg namespace "$namespace" --arg cluster "$cluster" '{
  apiVersion:"postgresql.cnpg.io/v1",kind:"Backup",metadata:{name:$name,namespace:$namespace},
  spec:{cluster:{name:$cluster},method:"plugin",pluginConfiguration:{name:"barman-cloud.cloudnative-pg.io"}}
}' | k create -f - >/dev/null
k -n "$namespace" wait --for=jsonpath='{.status.phase}'=completed "$backup_resource/$proof_backup" --timeout=15m
receipt="$(k -n "$namespace" get "$backup_resource" "$proof_backup" -o json |
  jq -ce --arg uid "$cluster_uid" 'select(.status.pluginMetadata.clusterUID == $uid and
    .status.method == "plugin" and .status.phase == "completed") | .status | {backupId,endWal}')"
proof_id="$(jq -er .backupId <<<"$receipt")"
proof_wal="$(jq -er .endWal <<<"$receipt")"
[[ "$proof_id" =~ ^[0-9]{8}T[0-9]{6}$ ]] || fail 'The new Umami backup did not report a valid archive identity.'
catalogue "$writer"
jq -e --arg id "$proof_id" 'any(.backups_list[]; .backup_id == $id and .status == "DONE")' "$work/catalogue" >/dev/null ||
  fail 'The verified Umami backup was not found in the new archive destination.'
"$work/restore" wal "$DR_RECOVERY_CUTOFF" "$run_id" "$writer" "$proof_wal" <"$work/observation" \
  3< <(k -n "$namespace" get secret umami-db-backup-r2 -o json)

k -n "$state_namespace" patch configmap "$state_name" --type=json --patch "$(
  jq -nc --arg uid "$state_uid" --arg writer "$writer" --arg paused "$paused_value" '[
    {op:"test",path:"/metadata/uid",value:$uid},
    {op:"test",path:"/data/umami_backup_server",value:$writer},
    {op:"test",path:"/data/umami_provisioning_paused",value:$paused},
    {op:"replace",path:"/data/umami_provisioning_paused",value:"\"false\""}
  ]'
)" >/dev/null
k delete "validatingadmissionpolicybinding/$provisioning_policy" "validatingadmissionpolicy/$provisioning_policy" >/dev/null

# The clone is disposable, but its Longhorn volumes default to Retain.
# Reclaim only the one bound volume whose claim belongs to this run's clone.
claim="$(k -n "$namespace" get pvc -l "cnpg.io/cluster=$recovered" -o json |
  jq -cer --arg uid "$recovered_uid" --arg name "$source_primary" '
    .items | select(length == 1) | .[0] |
    select(.metadata.name == $name and .metadata.deletionTimestamp == null and
      any(.metadata.ownerReferences[]?; .uid == $uid and .controller == true) and
      .status.phase == "Bound" and .spec.storageClassName == "longhorn-v2") |
    {name:.metadata.name,uid:.metadata.uid,volume:.spec.volumeName}')"
claim_name="$(jq -er .name <<<"$claim")"
claim_uid="$(jq -er .uid <<<"$claim")"
volume="$(jq -er .volume <<<"$claim")"
[[ "$volume" =~ ^pvc-[a-f0-9-]{36}$ ]] || fail 'The disposable recovery volume could not be identified.'
volume_uid="$(k get pv "$volume" -o json |
  jq -er --arg namespace "$namespace" --arg name "$claim_name" --arg uid "$claim_uid" --arg volume "$volume" '
    select(.metadata.deletionTimestamp == null and .status.phase == "Bound" and .spec.persistentVolumeReclaimPolicy == "Retain" and
      .spec.csi.driver == "driver.longhorn.io" and .spec.csi.volumeHandle == $volume and .spec.storageClassName == "longhorn-v2" and
      .spec.claimRef.name == $name and .spec.claimRef.uid == $uid and .spec.claimRef.namespace == $namespace) | .metadata.uid')"
k patch pv "$volume" --type=json --patch "$(jq -nc --arg uid "$volume_uid" --arg claim "$claim_uid" '[
  {op:"test",path:"/metadata/uid",value:$uid},
  {op:"test",path:"/spec/claimRef/uid",value:$claim},
  {op:"test",path:"/spec/persistentVolumeReclaimPolicy",value:"Retain"},
  {op:"replace",path:"/spec/persistentVolumeReclaimPolicy",value:"Delete"}
]')" >/dev/null
jq -n --arg uid "$recovered_uid" '{apiVersion:"v1",kind:"DeleteOptions",propagationPolicy:"Foreground",preconditions:{uid:$uid}}' |
  k delete --raw "/apis/postgresql.cnpg.io/v1/namespaces/$namespace/clusters/$recovered" -f - >/dev/null
k -n "$namespace" wait --for=delete "pvc/$claim_name" --timeout=10m
k wait --for=delete "pv/$volume" --timeout=10m
k -n longhorn-system wait --for=delete "volumes.longhorn.io/$volume" --timeout=10m
isolation_uid="$(cat "$work/isolation-uid")"
jq -n --arg uid "$isolation_uid" '{apiVersion:"v1",kind:"DeleteOptions",preconditions:{uid:$uid}}' |
  k delete --raw "/apis/cilium.io/v2/namespaces/$namespace/ciliumnetworkpolicies/$recovered" -f - >/dev/null
k delete "validatingadmissionpolicybinding/$archive_policy" "validatingadmissionpolicy/$archive_policy" >/dev/null
printf 'Umami recovery verified both team identities, a completed backup and its WAL in the new archive.\n'
