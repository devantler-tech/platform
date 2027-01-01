#!/usr/bin/env bash
# prepare: holds every claim in restored-volumes.yaml, before its application exists.
# before-mail, after-mail: copies the files of that group from the newest full
# backup and lets its applications start. The hold ends after the second group.
set +x
set -euo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
# shellcheck source=scripts/dr-rebuild-context.shlib
source "$root/scripts/dr-rebuild-context.shlib"
# shellcheck source=scripts/restore-volumes.shlib
source "$root/scripts/restore-volumes.shlib"
rv_kube() { dr_kube "$@"; }
rv_fail() { dr_fail "$@"; }

[[ $# == 1 && "$1" =~ ^(prepare|before-mail|after-mail)$ ]] ||
  dr_fail 'Expected prepare, before-mail or after-mail for the volumes.'
dr_require_fresh_cluster
claims="$(yq -o=json -I=0 '.' "$root/scripts/restored-volumes.yaml")"
jq -e 'keys == ["after-mail", "before-mail"] and all(.[]; length > 0) and
  (add | (unique | length) == length and all(.[]; test("\\A[a-z0-9-]+/[a-z0-9.-]+\\z")))' <<<"$claims" >/dev/null ||
  dr_fail 'The list of restored volumes has an empty group, repeats a claim or cannot be read.'

if [[ "$1" == prepare ]]; then
  dr_require_held_flux
  hold_claims "$dr_run" "$(jq -c 'add' <<<"$claims")"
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
  copy_volume "$dr_run" "$1-$number" "$claim" "$work/volumes.json"
done < <(jq -r --arg group "$1" '.[$group][]' <<<"$claims")
[[ "$1" == before-mail ]] || release_claims "$dr_run"
printf 'The files of all %s volumes in this group are back.\n' "$number"
