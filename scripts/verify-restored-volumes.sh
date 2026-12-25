#!/usr/bin/env bash
# Fails unless every volume in a Velero backup has its files back, or is left out
# for a reason in restored-volumes-left-out.yaml. Velero's own phase is no proof:
# it skips a volume whose application already exists and still reports Completed.
# Every claim that has a volume in this cluster must be in the backup too.
#
# Not covered: a volume that is neither in the backup's list nor claimed in this
# cluster, such as one of an application that no longer exists.
#
# Usage: verify-restored-volumes.sh <backup name> <backup uid>
set +x
set -euo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
# shellcheck source=scripts/dr-rebuild-context.shlib
source "$root/scripts/dr-rebuild-context.shlib"

[[ $# == 2 && "$1" =~ ^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$ && "$2" =~ ^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$ ]] ||
  dr_fail 'Expected the name and the uid of a Velero backup.'
dr_require_fresh_cluster

work="$(mktemp -d "${RUNNER_TEMP:?}/restored-volumes.XXXXXXXX")"
trap 'rm -rf "$work"' EXIT

# Velero copies a volume that no application used at backup time by snapshot. The
# backup keeps only the number of those, so they are named here, not compared.
numbers="$(dr_kube -n velero get "backups.velero.io/$1" -o json |
  jq -er --arg uid "$2" 'select(.metadata.uid == $uid and .status.phase == "Completed") |
    "\(.status.backupItemOperationsAttempted // 0) \(.status.warnings // 0)"')" ||
  dr_fail 'The backup changed or is not complete.'
read -r unused warnings <<<"$numbers"
[[ "$warnings" == 0 ]] || printf '::warning title=Backup warnings::The backup finished with %s warnings.\n' "$warnings"
[[ "$unused" == 0 ]] ||
  printf '::warning title=Volumes not compared::%s volumes that no application used at backup time are not restored or compared.\n' "$unused"
dr_kube -n velero get podvolumebackups.velero.io -l "velero.io/backup-uid=$2" -o json >"$work/volumes.json"
dr_kube -n velero get datadownloads.velero.io -o json >"$work/downloads.json"
dr_kube get persistentvolumeclaims -A -o json >"$work/claims.json"
left="$(yq -o=json '.' "$root/scripts/restored-volumes-left-out.yaml")"

jq -r --slurpfile downloads "$work/downloads.json" --slurpfile claims "$work/claims.json" --argjson left "$left" \
  -f "$root/scripts/unrestored-volumes.jq" "$work/volumes.json" >"$work/result" ||
  dr_fail 'The volumes in the backup could not be compared with the restored ones.'

missing=0
while IFS=$'\t' read -r state claim why; do
  if [[ "$state" == left-out ]]; then
    printf 'Left out: %s. %s\n' "$claim" "$why"
  else
    printf '::error title=Files not restored::%s: %s.\n' "$claim" "$why"
    missing=$((missing + 1))
  fi
done <"$work/result"
total="$(jq '.items | length' "$work/volumes.json")"
((missing == 0)) || dr_fail "$missing volumes do not have their files back. The backup lists $total."
printf 'Every one of the %s volumes in the backup has its files back or is left out for a reason, and no claim is missing from the backup.\n' "$total"
