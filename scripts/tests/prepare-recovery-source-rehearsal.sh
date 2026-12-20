#!/usr/bin/env bash
# Produce native synthetic source objects for the isolated provider rehearsal.
set +x
set -Eeuo pipefail
umask 077
export LC_ALL=C
stage=admission
fail() {
  printf 'RECOVERY_SOURCE_FIXTURE=REFUSED stage=%s\n' "$stage" >&2
  exit 1
}
trap fail ERR
[[ $# == 5 && $(uname -s) == Linux && $(id -u) != 0 ]] || fail
root=$(CDPATH='' cd -- "${BASH_SOURCE[0]%/*}/../.." && pwd -P)
openbao=$1 kopia=$2 stalwart=$3 ram=$4 output=$5
private_directory() {
  [[ "$1" == /* && -d "$1" && ! -L "$1" && -O "$1" && $(stat -c %a -- "$1") == 700 ]]
}
[[ "$openbao" == /* && -x "$openbao" && "$kopia" == /* && -x "$kopia" && "$stalwart" =~ ^sha256:[a-f0-9]{64}$ ]] || fail
[[ "$output" == /* && -n "${output##*/}" && ! -e "$output" && ! -L "$output" ]] || fail
private_directory "${output%/*}" && private_directory "$ram" && [[ $(stat -f -c %T -- "$ram") == tmpfs ]] || fail
handoff="$ram/source-fixture-handoff"
[[ ! -e "$handoff" && ! -L "$handoff" ]] || fail
ulimit -c 0 || fail
work=$(mktemp -d -- "$ram/.source-fixture.XXXXXXXX")
staged=$(mktemp -d -- "${output%/*}/.source-fixture.XXXXXXXX")
complete=no
handoff_owned=no
cleanup() {
  rm -rf -- "$work" "$staged"
  if [[ "$complete" != yes && "$handoff_owned" == yes ]]; then rm -rf -- "$handoff"; fi
}
trap cleanup EXIT
mkdir -- "$handoff"
handoff_owned=yes
mkdir -- "$work/vault" "$work/mail" "$work/stalwart"
export HOME="$work" TMPDIR="$work"
stamp=$(date -u +%Y%m%d-%H%M%S)
backup=synthetic-mail
prefix=velero-rehearsal/
claim=23456789-4321-4321-4321-1234567890ab
backup_uid=12345678-4321-4321-4321-1234567890ab
objects="$staged/objects"
snapshot="openbao-snapshots/openbao-$stamp.snap"
lock="openbao-unseal/$stamp.age"
receipts="$objects/${prefix}backups/$backup"
repository="$objects/${prefix}kopia/private-mail"
mkdir -p -- "$objects/openbao-snapshots" "$objects/openbao-unseal" "$receipts" "$repository" "$objects/scope-control"

stage=age-identities
age-keygen -pq=false -o "$handoff/openbao.age-identity" 2>"$work/keygen.log"
age-keygen -pq -o "$handoff/sops.age-identity" 2>>"$work/keygen.log"
openbao_recipient=$(age-keygen -y "$handoff/openbao.age-identity")
sops_recipient=$(age-keygen -y "$handoff/sops.age-identity")
[[ "$sops_recipient" == age1pq1* && "$openbao_recipient" == age1* && "$openbao_recipient" != age1pq1* ]] || fail

stage=openbao
[[ $(bash "$root/scripts/run-openbao-backup-sandbox.sh" fixture-kopia "$work/vault" "$openbao" 2>"$work/openbao.log") == OPENBAO_BACKUP_FIXTURE=PASS ]] || fail
install -m 600 -- "$work/vault/snapshot.snap" "$objects/$snapshot"
jq -jer '.["infrastructure/velero/repository"].password | select(type=="string" and length==64)' \
  "$work/vault/expected.json" >"$handoff/kopia-password"
jq -ncjS --rawfile key "$work/vault/unseal-key" --rawfile token "$work/vault/root-token" \
  '{"unseal-key":($key|rtrimstr("\n")),"root-token":($token|rtrimstr("\n"))}' |
  age -r "$openbao_recipient" -o "$objects/$lock" 2>"$work/age.log"
rm -rf -- "$work/vault"

stage=mail
mail_fixture=$(bash "$root/scripts/tests/seed-synthetic-recovery-mail.sh" "$stalwart" "$work/mail" "$work/stalwart" \
  2>"$work/stalwart.log")
kop() (
  export KOPIA_PASSWORD
  KOPIA_PASSWORD=$(<"$handoff/kopia-password")
  exec "$kopia" --config-file="$work/repo.config" --log-dir="$work/kopia-log" --no-persist-credentials "$@"
)
stage=kopia
kop repository create filesystem --path="$work/kopia-source" --flat --no-check-for-updates >"$work/kopia.log" 2>&1
kop snapshot create "$work/mail" --json >"$work/selected.json" 2>>"$work/kopia.log"
selected=$(jq -er '.id | select(test("^[a-f0-9]{32}$"))' "$work/selected.json")
mail_bytes=$(find "$work/mail" -type f -printf '%s\n' | awk '{sum += $1} END {if (sum > 0) print sum; else exit 1}')
printf '%s\n' 'Later synthetic snapshot' >"$work/mail/later-fixture"
kop snapshot create "$work/mail" --json >"$work/later.json" 2>>"$work/kopia.log"
[[ $(jq -er '.id' "$work/later.json") != "$selected" ]] || fail
selected_root=$(jq -ser -L "$root/scripts" --arg id "$selected" '
  include "recovery-source"; recovery_kopia_snapshot_root($id)
' "$work/selected.json") || fail
kop snapshot verify --directory-id="$selected_root" --verify-files-percent=100 >>"$work/kopia.log" 2>&1
# S3 uses the logical blob IDs. Copy the native bytes of each reported blob
# from its flat filesystem path and leave storage-specific metadata behind.
kop blob list --json >"$work/blobs.json" 2>>"$work/kopia.log"
jq -er '
  select(length>0 and (map(.id)|length==(unique|length)) and all(.[]; .id|type=="string"))
  | .[] | [.id,.length] | @tsv
' "$work/blobs.json" >"$work/blobs.tsv"
while IFS=$'\t' read -r blob bytes; do
  [[ "$blob" =~ ^[A-Za-z0-9_][A-Za-z0-9._-]*$ && "$bytes" =~ ^[1-9][0-9]*$ ]] || fail
  file="$work/kopia-source/$blob.f"
  [[ -f "$file" && ! -L "$file" && $(stat -c %s -- "$file") == "$bytes" ]] || fail
  install -m 600 -- "$file" "$repository/$blob"
done <"$work/blobs.tsv"
[[ -s "$repository/kopia.repository" ]] || fail

stage=inventory
finished=$(date -u +%FT%TZ)
jq -nc --arg backup "$backup" --arg uid "$backup_uid" --arg end "$finished" '
  {metadata:{name:$backup,namespace:"velero",uid:$uid},spec:{storageLocation:"default"},
   status:{phase:"Completed",completionTimestamp:$end}}
' >"$receipts/velero-backup.json"
jq -nc --arg backup "$backup" --arg uid "$backup_uid" --arg claim "$claim" --arg id "$selected" --arg end "$finished" \
  --argjson bytes "$mail_bytes" '
  [{metadata:{namespace:"velero",labels:{"velero.io/pvc-uid":$claim},
     ownerReferences:[{apiVersion:"velero.io/v1",kind:"Backup",name:$backup,uid:$uid,controller:true}]},
    spec:{pod:{name:"private-mail-0",namespace:"private-mail"},volume:"data",backupStorageLocation:"default",uploaderType:"kopia"},
    status:{phase:"Completed",snapshotID:$id,completionTimestamp:$end,progress:{totalBytes:$bytes,bytesDone:$bytes}}}]
' | gzip -nc >"$receipts/$backup-podvolumebackups.json.gz"
backup_receipt=$(jq -ce -L "$root/scripts" --arg backup "$backup" \
  'include "recovery-source"; recovery_backup_receipt($backup)' "$receipts/velero-backup.json")
gzip -dc "$receipts/$backup-podvolumebackups.json.gz" |
  jq -e -L "$root/scripts" --argjson backup "$backup_receipt" --arg claim "$claim" --arg selected "$selected" \
    'include "recovery-source"; recovery_volume_receipt($backup;$claim) | .status.snapshotID==$selected' >/dev/null
printf '%s\n' 'Synthetic scope control outside the recovery lease.' >"$objects/scope-control/outside-lease.txt"

while IFS= read -r -d '' object; do
  key=${object#"$objects/"}
  checksum=$(sha256sum <"$object")
  jq -nc --arg key "$key" --arg sha "${checksum%% *}" --argjson bytes "$(stat -c %s -- "$object")" \
    '{key:$key,sha256:$sha,bytes:$bytes}'
done < <(find "$objects" -type f -print0 | sort -z) | jq -s '.' >"$staged/objects.json"
jq -nc --arg bucket platform-recovery-rehearsal --arg prefix "$prefix" --arg backup "$backup" \
  --arg claim "$claim" --arg snapshot "$snapshot" --arg lock "$lock" --arg selected "$selected" \
  --arg ended "$finished" --arg bao "$openbao_recipient" --arg sops "$sops_recipient" \
  --argjson mail "$mail_fixture" --slurpfile inventory "$staged/objects.json" '
  {bucket:$bucket,velero_prefix:$prefix,mail_backup:$backup,mail_claim_uid:$claim,openbao_snapshot:$snapshot,
   openbao_lock:$lock,kopia_snapshot_id:$selected,backup_completed_utc:$ended,openbao_recipient:$bao,sops_recipient:$sops,
   stalwart_version:$mail.version,stalwart_platform:$mail.platform,
   objects:($inventory[0]|length),bytes:($inventory[0]|map(.bytes)|add)}
' >"$staged/fixture.json"
jq -e '.objects >= 6 and .objects < 1000 and .bytes > 0 and .bytes <= 2000000000' "$staged/fixture.json" >/dev/null
mv -T --no-clobber -- "$staged" "$output"
[[ ! -e "$staged" ]] || fail
complete=yes
jq -c '{status:"synthetic_source_ready",objects,bytes}' "$output/fixture.json"
