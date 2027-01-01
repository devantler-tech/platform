#!/usr/bin/env bash
# Fails unless every volume in a Velero backup has its files back, or is left out
# for a reason in restored-volumes-left-out.yaml. Velero's own phase is no proof:
# it skips a volume whose application already exists and still reports Completed.
# Every claim that has a volume in this cluster must be in the backup too, and so
# must every volume the backup's own record says it saved.
#
# Usage: verify-restored-volumes.sh <backup name> <backup uid>
set +x
set -euo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
# shellcheck source=scripts/dr-rebuild-context.shlib
source "$root/scripts/dr-rebuild-context.shlib"
# shellcheck source=scripts/restore-volumes.shlib
source "$root/scripts/restore-volumes.shlib"
rv_kube() { dr_kube "$@"; }
rv_fail() { dr_fail "$@"; }

[[ $# == 2 && "$1" =~ ^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$ && "$2" =~ ^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$ ]] ||
  dr_fail 'Expected the name and the uid of a Velero backup.'
dr_require_fresh_cluster

work="$(mktemp -d "${RUNNER_TEMP:?}/restored-volumes.XXXXXXXX")"
trap 'rm -rf "$work"' EXIT

warnings="$(dr_kube -n velero get "backups.velero.io/$1" -o json |
  jq -er --arg uid "$2" 'select(.metadata.uid == $uid and .status.phase == "Completed") | .status.warnings // 0')" ||
  dr_fail 'The backup changed or is not complete.'
[[ "$warnings" == 0 ]] || printf '::warning title=Backup warnings::The backup finished with %s warnings.\n' "$warnings"
read_volume_record "$1" "$work/record.json"
dr_kube -n velero get podvolumebackups.velero.io -l "velero.io/backup-uid=$2" -o json >"$work/volumes.json"
dr_kube -n velero get datadownloads.velero.io -o json >"$work/downloads.json"
dr_kube get persistentvolumeclaims -A -o json >"$work/claims.json"
left="$(yq -o=json '.' "$root/scripts/restored-volumes-left-out.yaml")"

jq -r --slurpfile downloads "$work/downloads.json" --slurpfile claims "$work/claims.json" \
  --slurpfile record "$work/record.json" --argjson left "$left" \
  -f "$root/scripts/unrestored-volumes.jq" "$work/volumes.json" >"$work/result" ||
  dr_fail 'The volumes in the backup could not be compared with the restored ones.'

missing=0 notes=0
while IFS=$'\t' read -r state claim why; do
  case "$state" in
    left-out) printf 'Left out: %s. %s\n' "$claim" "$why" ;;
    note)
      printf 'Note: %s. %s\n' "$claim" "$why"
      notes=$((notes + 1))
      ;;
    *)
      printf '::error title=Files not restored::%s: %s.\n' "$claim" "$why"
      missing=$((missing + 1))
      ;;
  esac
done <"$work/result"
total="$(jq '.items | length' "$work/volumes.json")"
((missing == 0)) || dr_fail "$missing volumes do not have their files back. The backup lists $total."
printf 'Every one of the %s volumes in the backup has its files back or is left out for a reason, and no claim is missing from the backup. Notes above: %s.\n' "$total" "$notes"
