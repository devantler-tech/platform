#!/usr/bin/env bash
# Native synthetic field-to-archive proof on an independent Linux test host.
set -euo pipefail
umask 077

[[ $# == 2 && "$1" == /* && "$2" == /* && -d "$1" && -d "$2" ]] || exit 2
tools=$1
stalwart_image=${RECOVERY_SYNTHETIC_STALWART_IMAGE:-}
root=$(CDPATH='' cd -- "${BASH_SOURCE[0]%/*}/../.." && pwd -P)
stage=workspace
trap 'printf "Synthetic mail recovery failed at %s (line %s)\n" "$stage" "$LINENO" >&2' ERR
disk=$(mktemp -d "$2/recovery-mail-fixture.XXXXXXXX")
ram=$(mktemp -d /dev/shm/recovery-mail-fixture.XXXXXXXX)
trap 'rm -rf -- "$ram" "$disk"' EXIT

source="$disk/source"
trust="$disk/trust"
media="$disk/media"
candidate="$disk/candidate"
snapshot=openbao-snapshots/openbao-20261213-095500.snap
lock=openbao-unseal/20261213-095000.age
cutoff=2026-12-13T10:00:00Z
package=0123456789abcdef0123456789abcdef
mkdir -p "$ram/vault" "$ram/handoff" "$source/openbao-snapshots" "$source/openbao-unseal" \
  "$trust" "$media/blobs/sha256" "$disk/repo" "$disk/mail" "$disk/stage" "$disk/refused-stage"
export LC_ALL=C HOME="$ram" TMPDIR="$ram"
digest() {
  local result
  result=$(sha256sum <"$1")
  printf '%s\n' "${result%% *}"
}

stage='existing-vault-proof'
mkdir "$ram/legacy"
result=$(bash "$root/scripts/run-openbao-backup-sandbox.sh" fixture-email "$ram/legacy" "$tools/openbao-backup-recovery")
[[ "$result" == OPENBAO_BACKUP_FIXTURE=PASS ]]
result=$(bash "$root/scripts/run-openbao-backup-sandbox.sh" verify-email "$ram/legacy" "$tools/openbao-backup-recovery")
[[ "$result" == 'OPENBAO_BACKUP_RESTORE=PASS records=3 version=2.7.3' ]]
rm -rf -- "$ram/legacy"

stage='source-vault'
result=$(bash "$root/scripts/run-openbao-backup-sandbox.sh" fixture-kopia "$ram/vault" "$tools/openbao-backup-recovery")
[[ "$result" == OPENBAO_BACKUP_FIXTURE=PASS ]]
install -m 600 -- "$ram/vault/root-token" "$ram/vault/unseal-key" "$ram/handoff/"
install -m 600 -- "$ram/vault/snapshot.snap" "$source/$snapshot"
password=$(jq -er '.["infrastructure/velero/repository"].password | select(length == 64)' "$ram/vault/expected.json")
kop() (
  export KOPIA_PASSWORD="$password"
  exec "$tools/kopia" --config-file="$ram/repo.config" --log-dir="$ram/kopia-log" --no-persist-credentials "$@"
)
stage='source-kopia'
kop repository create filesystem --path="$disk/repo" --no-check-for-updates >"$ram/kopia-create.log" 2>&1
printf '%s\n' 'first synthetic closed mailbox file' >"$disk/mail/message"
if [[ -n "$stalwart_image" ]]; then
  stage='source-stalwart'
  mkdir "$ram/stalwart"
  mail_fixture=$(bash "$root/scripts/tests/seed-synthetic-recovery-mail.sh" "$stalwart_image" "$disk/mail" "$ram/stalwart")
  stage='source-kopia'
fi
kop snapshot create "$disk/mail" --json >"$ram/first.json" 2>"$ram/kopia-first.log"
first=$(jq -er '.id | select(test("^[a-f0-9]{32}$"))' "$ram/first.json")
if [[ -n "$stalwart_image" ]]; then
  # A newer snapshot deliberately lacks a usable mailbox.
  rm -rf -- "$disk/mail/data"
fi
printf '%s\n' 'later distinct synthetic closed mailbox file' >"$disk/mail/message"
kop snapshot create "$disk/mail" --json >"$ram/latest.json" 2>"$ram/kopia-latest.log"
latest=$(jq -er '.id | select(test("^[a-f0-9]{32}$"))' "$ram/latest.json")
[[ "$first" != "$latest" ]]
unset password
tar -cf "$source/kopia-repository.tar" -C "$disk/repo" .
archive_sha=$(digest "$source/kopia-repository.tar")
rm -rf -- "$ram/vault" "$ram/repo.config" "$ram/kopia-log" "$disk/repo" "$disk/mail"

printf '%s\n' 'synthetic ciphertext placeholder' >"$source/capsule.kms"
stage=assembly
printf '%s\n' 'synthetic lock placeholder' >"$source/$lock"
jq -nc --arg lock "$lock" '{IsTruncated:false,Contents:[{Key:$lock}]}' >"$source/openbao-lock-list.json"
jq -ncjS --arg sops "age1pq1$(printf '%0120d' 0)" --arg bao "age1$(printf '%058d' 0)" '
  {schema:1,environment:"fixture",kms_key_arn:"arn:aws:kms:eu-central-1:111122223333:key/12345678-1234-1234-1234-123456789012",
   max_age_seconds:86400,sops_recipient:$sops,openbao_recipient:$bao}
' >"$trust/settings.json"
jq -nc '
  {apiVersion:"velero.io/v1",kind:"Backup",metadata:{name:"fixture",namespace:"velero",uid:"fixture-backup"},
   spec:{storageLocation:"default"},status:{phase:"Completed",completionTimestamp:"2026-12-13T09:30:01Z"}}
' >"$source/mail-backup.json"
jq -nc --arg id "$first" '
  {apiVersion:"velero.io/v1",kind:"PodVolumeBackup",
   metadata:{namespace:"velero",labels:{"velero.io/pvc-uid":"12345678-1234-1234-1234-123456789012"},
     ownerReferences:[{apiVersion:"velero.io/v1",kind:"Backup",name:"fixture",uid:"fixture-backup",controller:true}]},
   spec:{pod:{namespace:"private-mail",name:"private-mail-0"},backupStorageLocation:"default",uploaderType:"kopia",volume:"data"},
   status:{phase:"Completed",snapshotID:$id,completionTimestamp:"2026-12-13T09:30:00Z",progress:{totalBytes:8,bytesDone:8}}}
' >"$source/mail-volume.json"

printf '%s\n' 'synthetic Platform source' >"$media/platform-source.tar"
printf '%s\n' 'synthetic OCI metadata' >"$disk/oci"
oci=$(digest "$disk/oci")
cp "$disk/oci" "$media/blobs/sha256/$oci"
for name in openbao-backup-recovery kopia restore-recovery-kopia; do
  cp "$tools/$name" "$media/blobs/sha256/$(digest "$tools/$name")"
done
jq -nc --arg root "$oci" --arg source "$(digest "$media/platform-source.tar")" \
  --arg vault "$(digest "$tools/openbao-backup-recovery")" --arg kopia "$(digest "$tools/kopia")" \
  --arg reader "$(digest "$tools/restore-recovery-kopia")" '
  {schema:1,git_commit:("a"*40),root_manifest_digest:("sha256:"+$root),source_bundle_sha256:$source,
   artifacts:[{kind:"oci",name:"fixture",sha256:$root},{kind:"tool",name:"openbao-backup-recovery",sha256:$vault},
     {kind:"tool",name:"kopia",sha256:$kopia},{kind:"tool",name:"restore-recovery-kopia",sha256:$reader}]}
' >"$source/platform-artifacts.json"
if [[ -n "$stalwart_image" ]]; then
  stage=stalwart-closure
  platform=$(jq -er '.platform | select(IN("linux/amd64","linux/arm64"))' <<<"$mail_fixture")
  image_root=${stalwart_image#sha256:}
  verifier_sha=$(digest "$tools/verify-email-data-recovery")
  docker image save --platform "$platform" "$stalwart_image" >"$disk/image.tar"
  image_config_path=$(tar -xOf "$disk/image.tar" manifest.json | jq -er '
    if length==1 then .[0].Config | select(test("\\Ablobs/sha256/[a-f0-9]{64}\\z")) else error("image config") end
  ')
  image_config=${image_config_path##*/}
  tar -xOf "$disk/image.tar" "$image_config_path" >"$media/blobs/sha256/$image_config"
  [[ $(digest "$media/blobs/sha256/$image_config") == "$image_config" ]]
  if [[ "$image_config" != "$image_root" ]]; then
    if ! tar -xOf "$disk/image.tar" "blobs/sha256/$image_root" >"$media/blobs/sha256/$image_root" 2>/dev/null; then
      root_blob=${RECOVERY_SYNTHETIC_STALWART_ROOT_BLOB:?missing exact local image root blob}
      [[ -f "$root_blob" && ! -L "$root_blob" ]]
      cp -- "$root_blob" "$media/blobs/sha256/$image_root"
    fi
    [[ $(digest "$media/blobs/sha256/$image_root") == "$image_root" ]]
  fi
  rm -- "$disk/image.tar"
  cp "$tools/verify-email-data-recovery" "$media/blobs/sha256/$verifier_sha"
  jq -c --arg image "$image_config" --arg root "$image_root" --arg verifier "$verifier_sha" '
    .artifacts += [{kind:"trust",name:"stalwart-recovery-image-config",sha256:$image},
                   {kind:"image",name:"stalwart-recovery-offline",sha256:$root},
                   {kind:"tool",name:"verify-email-data-recovery",sha256:$verifier}]
  ' "$source/platform-artifacts.json" >"$ram/catalog"
  mv -- "$ram/catalog" "$source/platform-artifacts.json"
fi
result=$(bash "$root/scripts/recovery-capsule.sh" assemble "$trust" "$source" "$candidate" "$cutoff" \
  "$snapshot" "$package" 2.7.3 1.2.1)
[[ "$result" == RECOVERY_GENERATION=ASSEMBLED_UNSIGNED ]]
openssl genpkey -algorithm RSA -pkeyopt rsa_keygen_bits:2048 -out "$ram/signer" 2>/dev/null
openssl pkey -in "$ram/signer" -pubout >"$trust/signer.pem"
openssl dgst -sha256 -sigopt rsa_padding_mode:pss -sigopt rsa_mgf1_md:sha256 -sigopt rsa_pss_saltlen:32 \
  -sign "$ram/signer" -out "$candidate/generation.sig" "$candidate/generation.json"
generation=$(digest "$candidate/generation.json")
jq -ncjS --arg manifest "$generation" --arg signer "$(digest "$trust/signer.pem")" '
  {manifest_sha256:$manifest,signer_sha256:$signer}
' >"$trust/checkpoint.json"

run() { bash "$root/scripts/restore-recovery-mail.sh" "$trust" "$candidate" "$cutoff" "$generation" \
  "$media" "$ram/handoff" "$ram" "$1" "$tools"; }
stage=restore-worker
if ! result=$(run "$disk/stage" 2>&1) || [[ "$result" != RECOVERY_MAIL=STAGED_BYTES ]]; then
  # Only the entry point's bounded stage code may appear in the fixture log.
  if [[ "$result" =~ ^RECOVERY_MAIL=REFUSED\ stage=(arguments|workspace|destination|generation|tools|handoff|openbao|kopia|cleanup|runtime)$ ]]; then
    printf '%s\n' "$result" >&2
  fi
  printf '%s\n' 'Synthetic mail restore did not reach staged bytes.' >&2
  exit 1
fi
stage=readback
[[ $(cat "$disk/stage/mail/message") == 'first synthetic closed mailbox file' ]]
[[ $(digest "$candidate/kopia-repository.tar") == "$archive_sha" ]]
[[ -z $(find "$ram" -maxdepth 1 -name 'recovery-mail.*' -print) ]]
if [[ -n "$stalwart_image" ]]; then
  stage=stalwart-readback
  result=$(bash "$root/scripts/verify-staged-recovery-mail.sh" "$candidate" "$generation" "$disk/stage" \
    "$ram" "$tools/verify-email-data-recovery" "$media") || {
    printf '%s\n' "$result" >&2
    exit 1
  }
  [[ "$result" == RECOVERY_MAIL=MAILBOX_READ ]]
  [[ -z $(find "$ram" -maxdepth 1 -name 'mail-reader.*' -print) ]]
  cp -- "$media/blobs/sha256/$image_config" "$disk/verified-image-config"
  printf '\n' >>"$media/blobs/sha256/$image_config"
  if bash "$root/scripts/verify-staged-recovery-mail.sh" "$candidate" "$generation" "$disk/stage" \
    "$ram" "$tools/verify-email-data-recovery" "$media" >"$ram/refused"; then exit 1; fi
  [[ $(<"$ram/refused") == 'RECOVERY_MAIL=REFUSED stage=image' ]]
  mv -- "$disk/verified-image-config" "$media/blobs/sha256/$image_config"
  ln -s /untrusted "$disk/stage/mail/adversarial-link"
  if bash "$root/scripts/verify-staged-recovery-mail.sh" "$candidate" "$generation" "$disk/stage" \
    "$ram" "$tools/verify-email-data-recovery" >"$ram/refused"; then exit 1; fi
  [[ $(<"$ram/refused") == 'RECOVERY_MAIL=REFUSED stage=store' ]]
  rm -- "$disk/stage/mail/adversarial-link"
  printf '%s\n' "$result"
  stage=target-volume
  mkdir "$disk/final" "$ram/target-proof" "$ram/target-credential"
  install -m 600 -- "$ram/handoff/root-token" "$ram/handoff/unseal-key" "$ram/target-proof/"
  digest "$candidate/openbao.snap" | tr -d '\n' >"$ram/target-proof/snapshot.sha256"
  result=$(bash "$root/scripts/run-openbao-backup-sandbox.sh" recover-kopia-password "$ram/target-proof" \
    "$tools/openbao-backup-recovery" "$candidate/openbao.snap" "$ram/target-credential")
  [[ "$result" == OPENBAO_KOPIA_CREDENTIAL=READY ]]
  run_receiver() {
    local mount="$disk/final" uid gid
    uid=$(id -u) gid=$(id -g)
    docker run --rm -i --platform "$platform" --pull never --network none --log-driver none --read-only --user "$uid:$gid" \
      --cap-drop ALL --cap-add NET_BIND_SERVICE --security-opt no-new-privileges --ulimit core=0:0 \
      --tmpfs "/tmp:rw,nosuid,nodev,noexec,size=64m,mode=0700,uid=$uid,gid=$gid" \
      --tmpfs /etc/stalwart:ro --tmpfs /var/lib/stalwart:ro \
      --mount "type=bind,source=$mount,target=/volume" \
      --mount "type=bind,source=$candidate,target=/candidate,readonly" \
      --mount "type=bind,source=$tools/verify-email-data-recovery,target=/verify,readonly" \
      --mount "type=bind,source=$tools/kopia,target=/kopia,readonly" \
      --mount "type=bind,source=$tools/restore-recovery-kopia,target=/restore,readonly" \
      --entrypoint /verify "$stalwart_image" restore-mailbox-volume /volume /candidate "$generation" /kopia /restore "$@"
  }
  if printf '%s' 'wrong synthetic Kopia password' | run_receiver >"$ram/refused"; then exit 1; fi
  [[ $(<"$ram/refused") == 'RECOVERY_MAIL=REFUSED stage=volume_kopia' && -z $(ls -A "$disk/final") ]]
  result=$(run_receiver --handshake <"$ram/target-credential/kopia-password") || {
    printf '%s\n' "$result" >&2
    exit 1
  }
  [[ "$result" == $'RECOVERY_MAIL=READY_FOR_STDIN\nRECOVERY_MAIL=TARGET_MAILBOX_READ' && ! -e "$disk/final/.mail-incoming" ]]
  jq -e --arg gen "$generation" --arg snapshot "$first" '
    . == {schema:1,generation_sha256:$gen,kopia_snapshot_id:$snapshot,stalwart_version:"1.2.1"}
  ' "$disk/final/recovered-mail/receipt.json" >/dev/null
  if run_receiver </dev/null >"$ram/refused"; then exit 1; fi
  [[ $(<"$ram/refused") == 'RECOVERY_MAIL=REFUSED stage=volume_occupied' ]]
  rm -rf -- "$ram/target-credential" "$ram/target-proof"
  printf '%s\n' RECOVERY_MAIL=TARGET_MAILBOX_READ
  printf 'RECOVERY_MAIL_IMAGE=VERIFIED sha256=%s platform=%s\n' "$image_root" "$platform"
fi
stage=duplicate-refusal
if run "$disk/stage" >"$ram/refused" 2>&1; then exit 1; fi
[[ $(cat "$ram/refused") == 'RECOVERY_MAIL=REFUSED stage=destination' ]]
[[ $(cat "$disk/stage/mail/message") == 'first synthetic closed mailbox file' ]]
printf 'changed snapshot\n' >>"$candidate/openbao.snap"
stage=tamper-refusal
if run "$disk/refused-stage" >"$ram/refused" 2>&1; then exit 1; fi
[[ $(cat "$ram/refused") == 'RECOVERY_MAIL=REFUSED stage=generation' && ! -e "$disk/refused-stage/mail" ]]
printf '%s\n' 'Native OpenBao-to-Kopia recovery restored the admitted older snapshot and removed the credential workspace.'
