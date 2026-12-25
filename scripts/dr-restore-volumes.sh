#!/usr/bin/env bash
# prepare: holds the claims in restored-volumes.yaml, before their applications exist.
# restore: copies their files from the newest full backup and lets them start.
set +x
set -euo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
# shellcheck source=scripts/dr-rebuild-context.shlib
source "$root/scripts/dr-rebuild-context.shlib"
# shellcheck source=scripts/restore-volumes.shlib
source "$root/scripts/restore-volumes.shlib"
rv_kube() { dr_kube "$@"; }
rv_fail() { dr_fail "$@"; }

[[ $# == 1 && ("$1" == prepare || "$1" == restore) ]] || dr_fail 'Expected prepare or restore for the volumes.'
dr_require_fresh_cluster
claims="$(yq -o=json -I=0 '.' "$root/scripts/restored-volumes.yaml")"
jq -e 'length > 0 and (unique | length) == length and all(.[]; test("\\A[a-z0-9-]+/[a-z0-9.-]+\\z"))' <<<"$claims" >/dev/null ||
  dr_fail 'The list of restored volumes is empty, repeats a claim or cannot be read.'

if [[ "$1" == prepare ]]; then
  dr_require_held_flux
  hold_claims "$dr_run" "$claims"
  exit 0
fi

work="$(mktemp -d "${RUNNER_TEMP:?}/restore-volumes.XXXXXXXX")"
trap 'rm -rf "$work"' EXIT
dr_select_backup "$work/backup.json"
dr_kube -n velero get podvolumebackups.velero.io -o json \
  -l "velero.io/backup-uid=$(jq -er .metadata.uid "$work/backup.json")" >"$work/volumes.json"
number=0
while IFS= read -r claim; do
  number=$((number + 1))
  copy_volume "$dr_run" "$number" "$claim" "$work/volumes.json"
done < <(jq -r '.[]' <<<"$claims")
release_claims "$dr_run"
printf 'The files of all %s listed volumes are back.\n' "$number"
