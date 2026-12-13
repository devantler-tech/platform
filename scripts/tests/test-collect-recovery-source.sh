#!/usr/bin/env bash
# Mock R2, with optional native Kopia copy, verification and readback.
set -Eeuo pipefail
umask 077
[[ $# == 0 || ($# == 2 && -x "$1" && -x "$2") ]] || exit 2
native=${1:-}
restore=${2:-}
root=$(CDPATH='' cd -- "${BASH_SOURCE[0]%/*}/../.." && pwd -P)
temp=$(mktemp -d)
volatile=$(mktemp -d /dev/shm/recovery-source-test.XXXXXXXX)
trap 'rm -rf -- "$temp" "$volatile"' EXIT
trap 'printf "Recovery source fixture failed at line %s\n" "$LINENO" >&2' ERR
fixture="$temp/fixture"
mail_objects="$fixture/objects/velero-fixture/backups/synthetic-mail"
mkdir -p -- "$mail_objects" "$fixture/objects/openbao-snapshots" "$fixture/objects/openbao-unseal" \
  "$temp/trust" "$temp/inputs" "$temp/media/blobs/sha256" "$temp/bin" "$temp/outputs" "$fixture/repo"
cp -- "$root/scripts/tests/fixtures/recovery-source/aws" "$temp/bin/aws"
chmod 700 "$temp/bin/aws"
hash() { sha256sum <"$1" | cut -d' ' -f1; }

snapshot="openbao-snapshots/openbao-$(date -u -d '5 minutes ago' +%Y%m%d-%H%M%S).snap"
chosen_lock="openbao-unseal/${snapshot#openbao-snapshots/openbao-}"
chosen_lock="${chosen_lock%.snap}.age"
earlier_lock="openbao-unseal/$(date -u -d '6 minutes ago' +%Y%m%d-%H%M%S).age"
later_lock="openbao-unseal/$(date -u -d '4 minutes ago' +%Y%m%d-%H%M%S).age"
cutoff=$(date -u -d '1 minute ago' +%FT%TZ)
lease_expires=$(date -u -d '15 minutes' +%FT%TZ)
uid=12345678-4321-4321-4321-1234567890ab
claim=23456789-4321-4321-4321-1234567890ab
printf '%s\n' "$chosen_lock" >"$fixture/selected-lock"
printf 'synthetic native Raft bytes\n' >"$fixture/objects/$snapshot"
printf 'synthetic encrypted same-second lock\n' >"$fixture/objects/$chosen_lock"
jq -nc --arg previous "$earlier_lock" --arg selected "$chosen_lock" --arg later "$later_lock" '
  {Contents:([$later,$previous,$selected]|map({Key:.,Owner:{DisplayName:"synthetic-private-metadata"}}))}
' >"$fixture/locks.json"

snapshot_id=0123456789abcdef0123456789abcdef
if [[ -n "$native" ]]; then
  mkdir -- "$temp/mail-data"
  printf '%s\n' "$native" >"$fixture/native-kopia"
  kopia_seed() (
    export KOPIA_PASSWORD=synthetic-source-kopia-password HOME="$volatile" TMPDIR="$volatile"
    exec "$native" --config-file="$volatile/fixture.config" --log-dir="$volatile/fixture.logs" --no-persist-credentials "$@"
  )
  kopia_seed repository create filesystem --path="$fixture/repo" --no-check-for-updates >"$volatile/fixture.log" 2>&1
  printf '%s\n' 'Selected synthetic message' >"$temp/mail-data/message"
  kopia_seed snapshot create "$temp/mail-data" --json >"$volatile/first.json" 2>>"$volatile/fixture.log"
  snapshot_id=$(jq -er '.id' "$volatile/first.json")
  printf '%s\n' 'Later synthetic message' >"$temp/mail-data/message"
  kopia_seed snapshot create "$temp/mail-data" --json >"$volatile/later.json" 2>>"$volatile/fixture.log"
  [[ $(jq -er '.id' "$volatile/later.json") != "$snapshot_id" ]]
else
  printf 'synthetic encrypted Kopia repository format\n' >"$fixture/repo/kopia.repository"
fi
printf '%s\n' "$snapshot_id" >"$fixture/snapshot"
jq -nc --arg uid "$uid" --arg end "$(date -u -d '2 minutes ago' +%FT%TZ)" '
  {metadata:{name:"synthetic-mail",namespace:"velero",uid:$uid,annotations:{private:"synthetic-private-metadata"}},
   spec:{storageLocation:"default"},status:{phase:"Completed",completionTimestamp:$end}}
' >"$mail_objects/velero-backup.json"
jq -nc --arg uid "$uid" --arg claim "$claim" --arg id "$snapshot_id" --arg end "$(date -u -d '3 minutes ago' +%FT%TZ)" '
  [{metadata:{namespace:"velero",annotations:{private:"synthetic-private-metadata"},
     labels:{"velero.io/pvc-uid":$claim},
     ownerReferences:[{apiVersion:"velero.io/v1",kind:"Backup",name:"synthetic-mail",uid:$uid,controller:true}]},
    spec:{pod:{name:"private-mail-0",namespace:"private-mail"},volume:"data",backupStorageLocation:"default",uploaderType:"kopia"},
    status:{phase:"Completed",snapshotID:$id,completionTimestamp:$end,progress:{totalBytes:4000,bytesDone:4000}}}]
' >"$temp/volumes.json"
gzip -nc "$temp/volumes.json" >"$mail_objects/synthetic-mail-podvolumebackups.json.gz"

printf 'synthetic capsule ciphertext\n' >"$temp/inputs/capsule.kms"
printf 'synthetic source archive\n' >"$temp/media/platform-source.tar"
printf 'synthetic OCI metadata\n' >"$temp/oci"
tool="$root/scripts/tests/fixtures/recovery-source/kopia"
kopia_hash=$(hash "$tool")
oci_hash=$(hash "$temp/oci")
cp -- "$tool" "$temp/media/blobs/sha256/$kopia_hash"
chmod 600 "$temp/media/blobs/sha256/$kopia_hash"
cp -- "$temp/oci" "$temp/media/blobs/sha256/$oci_hash"
jq -ncjS --arg kopia "$kopia_hash" --arg oci "$oci_hash" --arg source "$(hash "$temp/media/platform-source.tar")" '
  {schema:1,git_commit:("a"*40),root_manifest_digest:("sha256:"+$oci),source_bundle_sha256:$source,
   artifacts:[{kind:"tool",name:"kopia",sha256:$kopia},{kind:"oci",name:"synthetic-root",sha256:$oci}]}
' >"$temp/inputs/platform-artifacts.json"
jq -ncjS --arg sops "age1pq1$(printf '%0120d' 0)" --arg bao "age1$(printf '%058d' 0)" '
  {schema:1,environment:"fixture",kms_key_arn:"arn:aws:kms:eu-central-1:111122223333:key/12345678-1234-1234-1234-123456789012",
   max_age_seconds:86400,sops_recipient:$sops,openbao_recipient:$bao}
' >"$temp/trust/settings.json"
jq -nc --arg cutoff "$cutoff" --arg expires "$lease_expires" --arg snapshot "$snapshot" --arg claim "$claim" '
  {schema:1,endpoint:"https://0123456789abcdef0123456789abcdef.r2.cloudflarestorage.com",bucket:"fixture-source-recovery",
   velero_prefix:"velero-fixture/",approval_expires_utc:$expires,cutoff_utc:$cutoff,mail_backup:"synthetic-mail",mail_claim_uid:$claim,
   openbao_snapshot:$snapshot,openbao_version:"2.5.0",stalwart_version:"1.2.1",package_id:"0123456789abcdef0123456789abcdef",
   max_repository_bytes:67108864,max_snapshot_bytes:1048576}
' >"$temp/plan.json"
write_lease() {
  jq -nc --arg expires "$1" '
    {access_key_id:"synthetic-source-access",secret_access_key:"synthetic-source-secret",
     session_token:"synthetic-source-session",expires_utc:$expires,kopia_password:"synthetic-source-kopia-password"}
  ' >"$volatile/delegation.json"
}
collect() {
  env "PATH=$temp/bin:$PATH" RECOVERY_SOURCE_READ_APPROVED="$1" AWS_ENDPOINT_URL=synthetic \
    bash "$root/scripts/collect-recovery-source.sh" "$temp/trust" "$temp/inputs" "$temp/plan.json" \
    "$temp/media" "$volatile" "$temp/outputs/$2" 4<"$volatile/delegation.json"
}
refuses() {
  local stage=$1 result
  shift
  if result=$(collect "$@" refusal); then
    printf 'Expected source refusal at %s.\n' "$stage" >&2
    return 1
  fi
  if [[ "$result" != "RECOVERY_SOURCE=REFUSED stage=$stage" || -e "$temp/outputs/refusal" ]]; then
    printf 'Expected source refusal at %s, got %s.\n' "$stage" "$result" >&2
    return 1
  fi
}

write_lease "$(date -u -d '1 minute ago' +%FT%TZ)"
refuses admission no
refuses delegation yes
[[ ! -e "$fixture/r2-calls" ]]
write_lease "$lease_expires"
if [[ -z "$native" ]]; then
  touch -- "$fixture/incomplete-list"
  refuses openbao-pair yes
  [[ ! -e "$fixture/reads" ]]
  rm -- "$fixture/incomplete-list"
  touch -- "$fixture/changed-object"
  refuses openbao-pair yes
  rm -- "$fixture/changed-object"
  jq -c '.+[.[0]]' "$temp/volumes.json" | gzip -nc >"$mail_objects/synthetic-mail-podvolumebackups.json.gz"
  refuses velero-receipts yes
  [[ ! -e "$fixture/kopia-calls" ]]
  gzip -nc "$temp/volumes.json" >"$mail_objects/synthetic-mail-podvolumebackups.json.gz"
  rm -f -- "$fixture/first-list"
  touch -- "$fixture/changed-lock"
  refuses openbao-pair yes
  rm -- "$fixture/changed-lock"
  for control in missing-snapshot verification-fails; do
    touch -- "$fixture/$control"
    refuses kopia-verification yes
    rm -- "$fixture/$control"
  done
fi

[[ $(collect yes first) == RECOVERY_SOURCE=AWAITING_GENERATION_SIGNATURE ]]
if [[ -z "$native" ]]; then
  [[ $(collect yes retry) == RECOVERY_SOURCE=AWAITING_GENERATION_SIGNATURE ]]
  cmp -s -- "$temp/outputs/first/generation.json" "$temp/outputs/retry/generation.json"
fi
candidate="$temp/outputs/first"
cmp -s -- "$fixture/objects/$snapshot" "$candidate/openbao.snap"
cmp -s -- "$fixture/objects/$chosen_lock" "$candidate/openbao-lock.age"
if grep -Fq 'synthetic-private-metadata' "$candidate/"{mail-backup.json,mail-volume.json,openbao-lock-list.json}; then
  exit 1
fi
jq -e --arg id "$snapshot_id" --arg claim "$claim" --arg object "$chosen_lock" '
  .mail.snapshot_id==$id and .mail.claim_uid==$claim and .lock.object==$object
' "$candidate/generation.json" >/dev/null
openssl genpkey -algorithm RSA -pkeyopt rsa_keygen_bits:2048 -out "$volatile/signer" 2>/dev/null
openssl pkey -in "$volatile/signer" -pubout -out "$temp/trust/signer.pem"
openssl dgst -sha256 -sigopt rsa_padding_mode:pss -sigopt rsa_mgf1_md:sha256 -sigopt rsa_pss_saltlen:32 \
  -sign "$volatile/signer" -out "$candidate/generation.sig" "$candidate/generation.json"
generation=$(hash "$candidate/generation.json")
jq -ncjS --arg digest "$generation" --arg signer "$(hash "$temp/trust/signer.pem")" '
  {manifest_sha256:$digest,signer_sha256:$signer}
' >"$temp/trust/checkpoint.json"
[[ $(bash "$root/scripts/recovery-capsule.sh" verify "$temp/trust" "$candidate" "$cutoff") == RECOVERY_GENERATION=VERIFIED_OFFLINE ]]
if [[ -n "$native" ]]; then
  printf '%s' synthetic-source-kopia-password >"$volatile/restore-password"
  mkdir -- "$temp/restored"
  [[ $("$restore" "$native" "$candidate" "$generation" "$volatile/restore-password" "$volatile" "$temp/restored") == RECOVERY_KOPIA=RESTORED_BYTES ]]
  [[ $(<"$temp/restored/mail/message") == 'Selected synthetic message' ]]
  printf '%s\n' 'The native Kopia copy and restore recovered the selected earlier synthetic message.'
fi
printf '%s\n' 'Read-only source collection selected the exact OpenBao pair and verified the Velero-bound Kopia snapshot.'
