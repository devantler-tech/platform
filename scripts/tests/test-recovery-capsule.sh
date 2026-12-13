#!/usr/bin/env bash
# Offline contract: deterministic candidate, independent approval, safe refusal.
set -euo pipefail
umask 077

root=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/../.." && pwd)
script="$root/scripts/recovery-capsule.sh"
temp=$(mktemp -d)
trap 'rm -rf -- "$temp"' EXIT
trust="$temp/trust"
source="$temp/source"
mkdir -p "$trust" "$source/openbao-snapshots" "$source/openbao-unseal"

cutoff=2026-12-13T10:00:00Z
snapshot=openbao-snapshots/openbao-20261213-095500.snap
lock=openbao-unseal/20261213-095000.age
id=0123456789abcdef0123456789abcdef
jq -ncjS --arg sops "age1pq1$(printf '%0120d' 0)" --arg bao "age1$(printf '%058d' 0)" '
  {schema:1,environment:"fixture",kms_key_arn:"arn:aws:kms:eu-central-1:111122223333:key/12345678-1234-1234-1234-123456789012",
   max_age_seconds:86400,sops_recipient:$sops,openbao_recipient:$bao}
' >"$trust/settings.json"
printf 'synthetic ciphertext\n' >"$source/capsule.kms"
printf 'synthetic opaque Raft bytes\n' >"$source/$snapshot"
printf 'synthetic current lock\n' >"$source/$lock"
printf 'synthetic earlier lock\n' >"$source/openbao-unseal/20261213-090000.age"
printf 'synthetic encrypted archive\n' >"$source/kopia-repository.tar"
jq -nc --arg lock "$lock" '
  {IsTruncated:false,Contents:([$lock,"openbao-unseal/20261213-090000.age","openbao-unseal/20261213-100000.age",
    "openbao-unseal/pending-20261213-095400.age"] | map({Key:.}))}
' >"$source/openbao-lock-list.json"
jq -nc '
  {schema:1,git_commit:("a"*40),root_manifest_digest:("sha256:"+("b"*64)),source_bundle_sha256:("c"*64),
   artifacts:[{kind:"oci",name:"fixture",sha256:("b"*64)}]}
' >"$source/platform-artifacts.json"
cat >"$source/mail-backup.json" <<'JSON'
{"apiVersion":"velero.io/v1","kind":"Backup","metadata":{"name":"fixture","namespace":"velero","uid":"fixture-backup"},"spec":{"storageLocation":"default"},"status":{"phase":"Completed","completionTimestamp":"2026-12-13T09:30:01Z"}}
JSON
jq -nc --arg id "$id" '
  {apiVersion:"velero.io/v1",kind:"PodVolumeBackup",
   metadata:{namespace:"velero",labels:{"velero.io/pvc-uid":"12345678-1234-1234-1234-123456789012"},
     ownerReferences:[{apiVersion:"velero.io/v1",kind:"Backup",name:"fixture",uid:"fixture-backup",controller:true}]},
   spec:{pod:{namespace:"private-mail",name:"private-mail-0"},backupStorageLocation:"default",uploaderType:"kopia",volume:"data"},
   status:{phase:"Completed",snapshotID:$id,completionTimestamp:"2026-12-13T09:30:00Z",progress:{totalBytes:8,bytesDone:8}}}
' >"$source/mail-volume.json"

assemble() { bash "$script" assemble "$trust" "$source" "$1" "$cutoff" "$snapshot" "$id" 2.7.3 1.2.1; }
verify() { bash "$script" verify "$trust" "$1" "$cutoff"; }
digest() { local result; result=$(sha256sum <"$1"); printf '%s\n' "${result%% *}"; }
refuses() {
  local stage=$1
  shift
  if "$@" >"$temp/refused.log" 2>&1; then
    printf 'unexpected success at %s\n' "$stage" >&2
    exit 1
  fi
  grep -Fxq "RECOVERY_CAPSULE=REFUSED stage=$stage" "$temp/refused.log"
}

[[ $(assemble "$temp/first") == RECOVERY_GENERATION=ASSEMBLED_UNSIGNED ]]
[[ $(assemble "$temp/second") == RECOVERY_GENERATION=ASSEMBLED_UNSIGNED ]]
cmp -s "$temp/first/generation.json" "$temp/second/generation.json"
cmp -s "$source/$lock" "$temp/first/openbao-lock.age"
[[ ! -e "$temp/first/generation.sig" ]]
refuses assembly-inputs assemble "$temp/first"

openssl genpkey -algorithm RSA -pkeyopt rsa_keygen_bits:2048 -out "$temp/signer" 2>/dev/null
openssl pkey -in "$temp/signer" -pubout >"$trust/signer.pem"
openssl dgst -sha256 -sigopt rsa_padding_mode:pss -sigopt rsa_mgf1_md:sha256 -sigopt rsa_pss_saltlen:32 \
  -sign "$temp/signer" -out "$temp/first/generation.sig" "$temp/first/generation.json"
jq -ncjS --arg manifest "$(digest "$temp/first/generation.json")" --arg signer "$(digest "$trust/signer.pem")" '
  {manifest_sha256:$manifest,signer_sha256:$signer}
' >"$trust/checkpoint.json"
[[ $(verify "$temp/first") == RECOVERY_GENERATION=VERIFIED_OFFLINE ]]
printf 'changed archive\n' >>"$temp/first/kopia-repository.tar"
refuses artifact-digests verify "$temp/first"
refuses trusted-checkpoint verify "$temp/second"
jq '.IsTruncated=true' "$source/openbao-lock-list.json" >"$temp/list.json"
mv "$temp/list.json" "$source/openbao-lock-list.json"
refuses assembly-inputs assemble "$temp/incomplete"
[[ ! -e "$temp/incomplete" ]]
printf 'Independent recovery capsule checks passed.\n'
