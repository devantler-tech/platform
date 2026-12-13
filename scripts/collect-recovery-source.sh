#!/usr/bin/env bash
# Collect one explicitly selected recovery generation. The private publisher
# receives a temporary read delegation and the Kopia password on descriptor 4.
set +x
set -Eeuo pipefail
umask 077
export LC_ALL=C
exec 3>&1 2>/dev/null
stage=admission
fail() {
  printf 'RECOVERY_SOURCE=REFUSED stage=%s\n' "$stage" >&3
  exit 1
}
trap fail ERR
[[ $# == 6 && ${RECOVERY_SOURCE_READ_APPROVED:-} == yes ]] || fail
trust=$1 inputs=$2 plan=$3 media=$4 volatile=$5 output=$6
root=$(CDPATH='' cd -- "${BASH_SOURCE[0]%/*}" && pwd -P)
private() { [[ "$1" == /* && -d "$1" && ! -L "$1" && -O "$1" && $(stat -c '%a' -- "$1") == 700 ]]; }
regular() { [[ -f "$1" && ! -L "$1" && -O "$1" && -s "$1" && $(stat -c '%s' -- "$1") -le "$2" ]]; }
digest() {
  local result
  result=$(sha256sum <"$1") || return
  printf '%s\n' "${result%% *}"
}
[[ "$output" == /* && ! -e "$output" && ! -L "$output" ]] || fail
parent=$(dirname -- "$output")
private "$trust" && private "$inputs" && private "$media" && private "$volatile" && private "$parent" &&
  [[ $(stat -f -c '%T' "$volatile") == tmpfs && $(stat -f -c '%T' "$parent") != tmpfs &&
  $(stat -f -c '%T' "$parent") != ramfs ]] || fail
regular "$plan" 4096 || fail
regular "$trust/settings.json" 8192 || fail
regular "$inputs/capsule.kms" 8192 || fail
regular "$inputs/platform-artifacts.json" 2097152 || fail
awk 'NR > 1 {exit 1} END {if (NR == 0) exit 1}' /proc/swaps || fail
IFS= read -r core_pattern </proc/sys/kernel/core_pattern || fail
[[ "$core_pattern" != '|'* ]] || fail
ulimit -c 0 || fail
work=$(mktemp -d "$volatile/.collect-source.XXXXXXXX")
disk=''
cleanup() {
  rm -rf -- "$work"
  if [[ -n "$disk" ]]; then rm -rf -- "$disk"; fi
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM
cp -- "$plan" "$work/plan.json"
cp -- "$inputs/"{capsule.kms,platform-artifacts.json} "$work/"
plan="$work/plan.json"
jq -es '
  def matches($pattern): type=="string" and test($pattern);
  def utc: matches("\\A[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}Z\\z") and (fromdateiso8601|type=="number");
  length==1 and (.[0] | keys==["approval_expires_utc","bucket","cutoff_utc","endpoint","mail_backup","mail_claim_uid",
    "max_repository_bytes","max_snapshot_bytes","openbao_snapshot","openbao_version","package_id","schema","stalwart_version","velero_prefix"] and
    .schema==1 and (.bucket|matches("\\A[a-z0-9][a-z0-9-]{1,61}[a-z0-9]\\z") and .!="platform-backups") and
    (.endpoint|matches("\\Ahttps://[a-f0-9]{32}\\.r2\\.cloudflarestorage\\.com\\z")) and
    (.velero_prefix|matches("\\A([a-z0-9][a-z0-9._-]*/){1,6}\\z") and length<=192) and
    (.mail_backup|matches("\\A[a-z0-9][a-z0-9-]{0,62}\\z")) and
    (.mail_claim_uid|matches("\\A[a-f0-9]{8}(-[a-f0-9]{4}){3}-[a-f0-9]{12}\\z")) and
    (.openbao_snapshot|matches("\\Aopenbao-snapshots/openbao-[0-9]{8}-[0-9]{6}\\.snap\\z")) and
    (.package_id|matches("\\A[a-f0-9]{32}\\z")) and (.approval_expires_utc|utc) and (.cutoff_utc|utc) and
    all(.openbao_version,.stalwart_version; matches("\\A[0-9]+\\.[0-9]+\\.[0-9]+\\z")) and
    all(.max_snapshot_bytes,.max_repository_bytes; type=="number" and .==floor and .>0 and .<=5497558138880))
' "$plan" >/dev/null || fail
cutoff=$(jq -er '.cutoff_utc' "$plan")
expires=$(jq -er '.approval_expires_utc|fromdateiso8601' "$plan")
approval_expires=$expires
until_expiry() {
  local seconds
  seconds=$((expires - $(date -u +%s)))
  ((seconds > 0)) || return 1
  printf '%s\n' "$seconds"
}
until_expiry >/dev/null || fail
max_age=$(jq -er '.max_age_seconds | select(type=="number" and .==floor and .>=1 and .<=315360000)' "$trust/settings.json")
snapshot=$(jq -er '.openbao_snapshot' "$plan")
stamp=${snapshot#openbao-snapshots/openbao-}
stamp=${stamp%.snap}
snapshot_utc="${stamp:0:4}-${stamp:4:2}-${stamp:6:2}T${stamp:9:2}:${stamp:11:2}:${stamp:13:2}Z"
cutoff_epoch=$(date -u -d "$cutoff" +%s)
snapshot_epoch=$(date -u -d "$snapshot_utc" +%s)
((snapshot_epoch <= cutoff_epoch && cutoff_epoch - snapshot_epoch <= max_age && cutoff_epoch <= $(date -u +%s))) || fail
tool_hash=$(jq -er '[.artifacts[] | select(.kind=="tool" and .name=="kopia") | .sha256] |
  select(length==1) | .[0] | select(type=="string" and test("\\A[a-f0-9]{64}\\z"))' "$work/platform-artifacts.json") || fail
tool="$media/blobs/sha256/$tool_hash"
[[ ! -L "$media/blobs" && ! -L "$media/blobs/sha256" ]] || fail
regular "$tool" 268435456 || fail
disk=$(mktemp -d "$parent/.recovery-source.XXXXXXXX")
kopia="$disk/kopia"
cp --reflink=auto -- "$tool" "$kopia"
[[ $(digest "$kopia") == "$tool_hash" ]] || fail
chmod 700 -- "$kopia"

stage=delegation
mkdir -- "$work/home"
timeout 5s head -c 16385 <&4 >"$work/credentials.json" || fail
exec 4<&-
regular "$work/credentials.json" 16384 || fail
jq -es '
  length==1 and (.[0] | keys==["access_key_id","expires_utc","kopia_password","secret_access_key","session_token"] and
    all(.access_key_id,.secret_access_key,.session_token,.kopia_password;
      type=="string" and length>=8 and length<=8192 and (explode|all(.>=33 and .!=127))) and
    (.expires_utc|type=="string" and test("\\A[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}Z\\z")))
' "$work/credentials.json" >/dev/null || fail
lease_end=$(jq -er '.expires_utc|fromdateiso8601' "$work/credentials.json")
if ((lease_end < expires)); then expires=$lease_end; fi
until_expiry >/dev/null || fail

# Read credentials inside the isolated tool environment. The exec arguments
# carry only the locations of private files and other nonsecret inputs.
client() {
  local kind=$1 seconds
  shift
  seconds=$(until_expiry) || return 1
  env -i "PATH=$PATH" LC_ALL=C "HOME=$work/home" "TMPDIR=$work" AWS_CONFIG_FILE=/dev/null \
    AWS_SHARED_CREDENTIALS_FILE=/dev/null AWS_EC2_METADATA_DISABLED=true AWS_IGNORE_CONFIGURED_ENDPOINT_URLS=true \
    AWS_CLI_AUTO_PROMPT=off AWS_MAX_ATTEMPTS=1 AWS_DEFAULT_REGION=auto timeout --kill-after=5s "${seconds}s" bash -c '
      set -euo pipefail
      mode=$1 input=$2
      shift 2
      if [[ "$mode" != kopia-local ]]; then
        AWS_ACCESS_KEY_ID=$(jq -er ".access_key_id" "$input")
        AWS_SECRET_ACCESS_KEY=$(jq -er ".secret_access_key" "$input")
        AWS_SESSION_TOKEN=$(jq -er ".session_token" "$input")
        export AWS_ACCESS_KEY_ID AWS_SECRET_ACCESS_KEY AWS_SESSION_TOKEN
      fi
      if [[ "$mode" != r2 ]]; then
        KOPIA_PASSWORD=$(jq -er ".kopia_password" "$input")
        export KOPIA_PASSWORD
      fi
      exec "$@"
    ' _ "$kind" "$work/credentials.json" "$@" </dev/null 3>&-
}
bucket=$(jq -er '.bucket' "$plan")
endpoint=$(jq -er '.endpoint' "$plan")
prefix=$(jq -er '.velero_prefix' "$plan")
backup_name=$(jq -er '.mail_backup' "$plan")
claim=$(jq -er '.mail_claim_uid' "$plan")
max_snapshot=$(jq -er '.max_snapshot_bytes' "$plan")
max_repo=$(jq -er '.max_repository_bytes' "$plan")
stage=workspace
source="$disk/source"
repo="$disk/repository"
mkdir -p -- "$source/openbao-snapshots" "$source/openbao-unseal" "$repo"
cp -- "$work/"{capsule.kms,platform-artifacts.json} "$source/"
s3() {
  local action=$1
  shift
  client r2 aws --endpoint-url "$endpoint" --no-cli-pager --no-cli-auto-prompt --output json \
    --cli-connect-timeout 8 --cli-read-timeout 30 s3api "$action" --bucket "$bucket" "$@"
}
read_object() {
  local key=$1 limit=$2 file=$3 head bytes etag range
  head=$(s3 head-object --key "$key") || return 1
  bytes=$(jq -er --argjson limit "$limit" '.ContentLength | select(type=="number" and .==floor and .>0 and .<=$limit)' <<<"$head") || return 1
  etag=$(jq -er '.ETag | select(type=="string" and test("\\A\"[0-9a-f]{32}(-[0-9]+)?\"\\z"))' <<<"$head") || return 1
  range="bytes 0-$((bytes - 1))/$bytes"
  s3 get-object --key "$key" --if-match "$etag" --range "bytes=0-$((bytes - 1))" "$file" |
    jq -e --arg range "$range" --arg etag "$etag" --argjson bytes "$bytes" '
      .ContentRange==$range and .ETag==$etag and .ContentLength==$bytes
    ' >/dev/null || return 1
  regular "$file" "$bytes" && [[ $(stat -c '%s' -- "$file") == "$bytes" ]]
}
read_lock() {
  local list=$1
  # Let the AWS CLI paginator finish before admitting any lock selection.
  s3 list-objects-v2 --prefix openbao-unseal/ >"$work/locks.json" || return 1
  regular "$work/locks.json" 10485760 || return 1
  jq -ers -L "$root" --arg stamp "$stamp" '
    include "recovery-source"; recovery_select_lock($stamp)
  ' "$work/locks.json" >"$work/selected" || return 1
  jq -cjS '{IsTruncated:false,Contents:(.Contents |
    map(select(.Key|test("\\Aopenbao-unseal/[0-9]{8}-[0-9]{6}\\.age\\z")) | {Key}) | unique_by(.Key))}' \
    "$work/locks.json" >"$list" || return 1
  cat "$work/selected"
}
stage='openbao-pair'
lock=$(read_lock "$source/openbao-lock-list.json") || fail
read_object "$snapshot" "$max_snapshot" "$source/$snapshot" || fail
read_object "$lock" 1048576 "$source/$lock" || fail

stage='velero-receipts'
velero_key="${prefix}backups/$backup_name"
read_object "$velero_key/velero-backup.json" 2097152 "$work/backup.json" || fail
read_object "$velero_key/$backup_name-podvolumebackups.json.gz" 4194304 "$work/volumes.json.gz" || fail
jq -ces -L "$root" --arg name "$backup_name" '
  include "recovery-source"; select(length==1) | .[0] | recovery_backup_receipt($name)
' "$work/backup.json" >"$source/mail-backup.json" || fail
gzip -cd -- "$work/volumes.json.gz" | head -c 8388609 >"$work/volumes.json" || fail
regular "$work/volumes.json" 8388608 || fail
jq -ces -L "$root" --slurpfile b "$source/mail-backup.json" --arg claim "$claim" '
  include "recovery-source"; select(length==1) | .[0] | recovery_volume_receipt($b[0];$claim)
' "$work/volumes.json" >"$source/mail-volume.json" || fail
jq -en --slurpfile b "$source/mail-backup.json" --slurpfile v "$source/mail-volume.json" \
  --argjson cutoff "$cutoff_epoch" --argjson max_age "$max_age" '
  ($v[0].status.completionTimestamp|fromdateiso8601) as $volume |
  ($b[0].status.completionTimestamp|fromdateiso8601) as $backup |
  $volume<=$backup and $backup<=$cutoff and $cutoff-$volume<=$max_age
' >/dev/null || fail
snapshot_id=$(jq -er '.status.snapshotID' "$source/mail-volume.json")

stage='kopia-copy'
kop() {
  local mode=$1
  shift
  client "kopia-$mode" "$kopia" --config-file="$work/$mode.config" --log-dir="$work/$mode.logs" --no-persist-credentials "$@"
}
kop remote repository connect s3 --endpoint="${endpoint#https://}" --region=auto --bucket="$bucket" \
  --prefix="${prefix}kopia/private-mail/" --readonly --no-check-for-updates --no-enable-actions \
  --cache-directory="$work/remote-cache" >/dev/null || fail
kop remote repository sync-to filesystem --path="$repo" --no-delete >/dev/null || fail
[[ $(du -sb -- "$repo" | cut -f1) -le "$max_repo" ]] || fail

stage='openbao-pair'
[[ $(read_lock "$work/final-lock-inventory.json") == "$lock" ]] || fail
jq -c '{kopia_password}' "$work/credentials.json" >"$work/password.json" || fail
mv -fT -- "$work/password.json" "$work/credentials.json"
rm -rf -- "$work/remote.config" "$work/remote-cache" "$work/remote.logs"
expires=$approval_expires
stage='kopia-verification'
kop local repository connect filesystem --path="$repo" --readonly --no-check-for-updates --no-enable-actions \
  --cache-directory="$work/local-cache" >/dev/null || fail
kop local snapshot list --all --json --manifest-id --no-retention --show-identical |
  jq -e --arg id "$snapshot_id" '
    map(select(.id==$id)) | length==1 and (.[0] | (.incomplete // "")=="" and .rootEntry.type=="d" and
      (.rootEntry.obj|type=="string" and test("\\A(I{1,255}|Z)?[g-z]?([a-f0-9]{2}){16,32}\\z")))
  ' >/dev/null || fail
kop local snapshot verify "$snapshot_id" --verify-files-percent=100 >/dev/null || fail

stage='generation'
unexpected=$(find "$repo" ! -type d ! -type f -print -quit) || fail
[[ -z "$unexpected" ]] || fail
tar --format=gnu --sort=name --mtime=@0 --owner=0 --group=0 --numeric-owner --mode='u+rwX,go-rwx' \
  -cf "$source/kopia-repository.tar" -C "$repo" .
regular "$source/kopia-repository.tar" "$max_repo" || fail
rm -rf -- "$repo"
bash "$root/recovery-capsule.sh" assemble "$trust" "$source" "$output" "$cutoff" "$snapshot" \
  "$(jq -er '.package_id' "$plan")" "$(jq -er '.openbao_version' "$plan")" "$(jq -er '.stalwart_version' "$plan")" \
  </dev/null >/dev/null 3>&- || fail
printf '%s\n' RECOVERY_SOURCE=AWAITING_GENERATION_SIGNATURE >&3
