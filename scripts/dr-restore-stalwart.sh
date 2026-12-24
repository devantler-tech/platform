#!/usr/bin/env bash
set +x
set -euo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
# shellcheck source=scripts/dr-rebuild-context.shlib
source "$root/scripts/dr-rebuild-context.shlib"
namespace=private-mail
claim=email-data-encrypted-1x
storage_class=email-encrypted-v2
velero=velero
mode="${1:-}"

[[ $# == 1 && ("$mode" == prepare || "$mode" == restore) ]] ||
  dr_fail 'Expected prepare or restore for Stalwart recovery.'
dr_require_fresh_cluster
download="dr-stalwart-$dr_run"
claim_label="velero.io/dynamic-pv-restore"
if [[ "$mode" == prepare ]]; then
  dr_require_held_flux
  mail="$root/k8s/bases/infrastructure/stalwart"
  dr_kube create --field-manager=platform-dr-stalwart -f "$mail/storage/namespace.yaml" >/dev/null
  yq -o=json "$mail/encrypted-storage/persistent-volume-claim-1x.yaml" |
    jq -e --arg key "$claim_label" --arg reservation "$download" --arg namespace "$namespace" --arg claim "$claim" '
      select(.kind == "PersistentVolumeClaim" and .metadata.name == $claim and .metadata.namespace == $namespace and
        .spec.volumeName == null and .spec.selector == null) |
      del(.metadata.labels["platform.devantler.tech/storage-stage"]) |
      .spec.selector.matchLabels[$key] = $reservation' |
    dr_kube create --field-manager=platform-dr-stalwart -f - >/dev/null
  exit 0
fi

claim_json="$(dr_kube -n "$namespace" get "pvc/$claim" -o json)"
claim_uid="$(jq -er --arg key "$claim_label" --arg reservation "$download" --arg sc "$storage_class" '
  select(.metadata.deletionTimestamp == null and .spec.storageClassName == $sc and
    .spec.volumeMode == "Filesystem" and .spec.accessModes == ["ReadWriteOnce"] and
    .spec.selector == {matchLabels: {($key): $reservation}} and
    .status.phase == "Pending" and (.spec.volumeName // "") == "") | .metadata.uid' <<<"$claim_json")" ||
  dr_fail 'The reserved Stalwart claim is missing or already bound.'

dr_kube -n "$velero" wait --for=create deployment/velero --timeout=15m
dr_kube -n "$velero" rollout status deployment/velero --timeout=10m
dr_kube -n "$velero" wait --for=create externalsecrets.external-secrets.io/velero-repo-credentials --timeout=5m
bash "$root/scripts/resync-velero-external-secrets.sh" "velero-restore-$dr_run"
location=backupstoragelocations.velero.io/default
dr_kube -n "$velero" wait "$location" --for=jsonpath='{.status.phase}'=Available --timeout=15m
baseline="$(dr_kube -n "$velero" get "$location" -o json)"

# Velero syncs backup and volume receipts one at a time in arbitrary order.
# Select after one complete sync with the restored vault's credentials.
deadline=$((SECONDS + 600))
while ! dr_kube -n "$velero" get "$location" -o json |
  jq -e --argjson before "$baseline" '
    .metadata.uid == $before.metadata.uid and .status.phase == "Available" and
    (.status.lastSyncedTime | type == "string" and . > ($before.status.lastSyncedTime // ""))' >/dev/null; do
  ((SECONDS < deadline)) || dr_fail 'Velero did not finish syncing the restored backup location.'
  sleep 10
done

umask 077
backup_file="$(mktemp "${RUNNER_TEMP:?}/stalwart-backup.XXXXXXXX")"
trap 'rm -f "$backup_file"' EXIT

backup="$(dr_kube -n "$velero" get backups.velero.io -o json |
  jq -e --arg cutoff "$DR_RECOVERY_CUTOFF" -f "$root/scripts/select-velero-rebuild-backups.jq" |
  jq -er '.full | strings | select(length > 0)')" ||
  dr_fail 'Velero did not sync a completed full backup preceding the rebuild.'
dr_kube -n "$velero" get "backups.velero.io/$backup" -o json >"$backup_file"
jq -e '{items:[.]}' "$backup_file" |
  jq -e --arg cutoff "$DR_RECOVERY_CUTOFF" -f "$root/scripts/select-velero-rebuild-backups.jq" |
  jq -e --arg name "$backup" '.full == $name' >/dev/null ||
  dr_fail 'The selected Velero backup changed before Stalwart recovery.'
backup_uid="$(jq -er '.metadata.uid' "$backup_file")"
receipts="$(dr_kube -n "$velero" get podvolumebackups.velero.io -l "velero.io/backup-uid=$backup_uid" -o json)"
snapshot="$(jq -er --arg name "$backup" --arg claim "$claim_uid" --slurpfile backup "$backup_file" \
  -f "$root/scripts/select-stalwart-rebuild-snapshot.jq" <<<"$receipts")" ||
  dr_fail 'The full backup has no uniquely owned, completed Stalwart data receipt.'

# The serving Pod is the first consumer of this WFFC claim. Its scheduler
# annotation lets Velero place the temporary restore volume on the right node.
dr_kube -n "$namespace" wait --for=create statefulset/private-mail --timeout=15m
dr_kube -n "$namespace" get statefulset/private-mail -o json |
  jq -e --arg claim "$claim" '
    any(.spec.template.spec.volumes[]; .name == "data-1x" and .persistentVolumeClaim.claimName == $claim) and
    any(.spec.template.spec.initContainers[]; .name == "configure" and (.args | index("--migrated-store")) != null)' >/dev/null ||
  dr_fail 'Stalwart is not configured to serve the reserved encrypted claim.'
dr_kube -n "$namespace" wait --for='jsonpath={.metadata.annotations.volume\.kubernetes\.io/selected-node}' "pvc/$claim" --timeout=15m
dr_kube -n "$namespace" get "pvc/$claim" -o json |
  jq -e --arg uid "$claim_uid" --arg key "$claim_label" --arg reservation "$download" '
    .metadata.uid == $uid and .metadata.deletionTimestamp == null and
    .status.phase == "Pending" and (.spec.volumeName // "") == "" and
    .spec.selector.matchLabels[$key] == $reservation' >/dev/null ||
  dr_fail 'The selected Stalwart claim no longer holds the unbound reservation.'

download_uid="$(jq -n --arg name "$download" --arg claim "$claim" --arg namespace "$namespace" --arg snapshot "$snapshot" '{
    apiVersion:"velero.io/v2alpha1",kind:"DataDownload",metadata:{
      name:$name,namespace:"velero",labels:{"velero.io/exclude-from-backup":"true"}},
    spec:{targetVolume:{pvc:$claim,namespace:$namespace,pv:""},backupStorageLocation:"default",
      datamover:"velero",snapshotID:$snapshot,sourceNamespace:$namespace,operationTimeout:"30m0s",nodeOS:"linux"}
  }' | dr_kube create -f - -o jsonpath='{.metadata.uid}')"
[[ -n "$download_uid" ]] || dr_fail 'Velero did not return a DataDownload identity.'
deadline=$((SECONDS + 2400))
while :; do
  transfer="$(dr_kube -n "$velero" get "datadownloads.velero.io/$download" -o json)"
  phase="$(jq -er --arg uid "$download_uid" --arg claim "$claim" --arg namespace "$namespace" --arg snapshot "$snapshot" '
    select(.metadata.uid == $uid and .metadata.deletionTimestamp == null and
      .spec.targetVolume.pvc == $claim and .spec.targetVolume.namespace == $namespace and
      .spec.backupStorageLocation == "default" and .spec.sourceNamespace == $namespace and .spec.snapshotID == $snapshot) |
    .status.phase // "New"' <<<"$transfer")" || dr_fail 'The Stalwart DataDownload identity changed.'
  case "$phase" in
    Completed) break ;;
    Failed | Canceled | Cancelled) dr_fail 'Velero could not restore the Stalwart store.' ;;
  esac
  ((SECONDS < deadline)) || dr_fail 'The Stalwart DataDownload did not complete before its deadline.'
  sleep 10
done
jq -e '.status.progress.totalBytes > 0 and .status.progress.totalBytes == .status.progress.bytesDone' <<<"$transfer" >/dev/null ||
  dr_fail 'Velero did not verify that all Stalwart data was transferred.'

pv="$(dr_kube -n "$namespace" get "pvc/$claim" -o json |
  jq -er --arg uid "$claim_uid" --arg sc "$storage_class" '
    select(.metadata.uid == $uid and .metadata.deletionTimestamp == null and
      .status.phase == "Bound" and .spec.storageClassName == $sc) |
    .spec.volumeName | strings | select(length > 0)')" || dr_fail 'The restored claim did not bind.'
volume="$(dr_kube get pv "$pv" -o json |
  jq -er --arg claim "$claim" --arg namespace "$namespace" --arg uid "$claim_uid" --arg sc "$storage_class" '
    select(.metadata.deletionTimestamp == null and .status.phase == "Bound" and
      .spec.storageClassName == $sc and .spec.persistentVolumeReclaimPolicy == "Retain" and
      .spec.claimRef.name == $claim and .spec.claimRef.namespace == $namespace and .spec.claimRef.uid == $uid and
      .spec.csi.driver == "driver.longhorn.io" and
      (.spec.csi | all(.nodeStageSecretRef, .nodePublishSecretRef, .nodeExpandSecretRef;
        .name == "email-storage-key" and .namespace == $namespace))) |
    .spec.csi.volumeHandle | strings | select(length > 0)')" || dr_fail 'The restored PV does not match the retained encrypted mail claim.'
dr_kube -n longhorn-system get volumes.longhorn.io "$volume" -o json |
  jq -e '.metadata.deletionTimestamp == null and .spec.encrypted == true and
    .spec.dataEngine == "v2" and .spec.numberOfReplicas == 3' >/dev/null ||
  dr_fail 'Longhorn did not confirm the expected encrypted V2 volume.'
printf 'backup=%s\nbackup_uid=%s\n' "$backup" "$backup_uid" >>"${GITHUB_OUTPUT:?}"
printf 'Stalwart data recovered from a completed pre-rebuild backup to the encrypted serving claim.\n'
