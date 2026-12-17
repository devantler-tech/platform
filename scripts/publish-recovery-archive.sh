#!/usr/bin/env bash
# Publish a signed generation to the approved COMPLIANCE archive, then prepare
# the unsigned version index for the independent signer.
set +x
set -Eeuo pipefail
umask 077
export LC_ALL=C
exec 3>&1 2>/dev/null
stage=admission
fail() {
  printf 'RECOVERY_ARCHIVE_PUBLISH=REFUSED stage=%s\n' "$stage" >&3
  exit 1
}
trap fail ERR
[[ $# == 7 && ${RECOVERY_ARCHIVE_PUBLISH_APPROVED:-} == yes ]] || fail
trust=$1 candidate=$2 cutoff=$3 media=$4 plan=$5 volatile=$6 output=$7
root=$(CDPATH='' cd -- "${BASH_SOURCE[0]%/*}" && pwd -P)
# shellcheck source=scripts/recovery-archive-aws.shlib
source "$root/recovery-archive-aws.shlib"
private() { [[ "$1" == /* && -d "$1" && ! -L "$1" && -O "$1" && $(stat -c '%a' -- "$1") == 700 ]]; }
regular() { [[ -f "$1" && ! -L "$1" && -O "$1" && -s "$1" ]]; }
hash() {
  local digest
  digest=$(sha256sum <"$1") || return
  printf '%s\n' "${digest%% *}"
}
private "$trust" && private "$candidate" && private "$media" && private "$volatile" && private "$output" &&
  [[ $(stat -f -c '%T' "$volatile") == tmpfs && $(stat -f -c '%T' "$output") != tmpfs &&
  $(stat -f -c '%T' "$output") != ramfs && "$output" != "$trust" &&
  ! "$output" -ef "$candidate" && ! "$output" -ef "$media" && ! "$output" -ef "$trust" ]] || fail
regular "$plan" && [[ $(stat -c '%s' -- "$plan") -le 4096 ]] || fail
if [[ -e "$output/archive.json" || -L "$output/archive.json" ]]; then regular "$output/archive.json" || fail; fi
exec {lock}<"$output"
flock -n "$lock" || fail
awk 'NR > 1 {exit 1} END {if (NR == 0) exit 1}' /proc/swaps || fail
IFS= read -r core_pattern </proc/sys/kernel/core_pattern || fail
[[ "$core_pattern" != '|'* ]] || fail
ulimit -c 0 || fail

work=$(mktemp -d "$volatile/.publish-archive.XXXXXXXX")
scratch=''
upload_id=''
upload_key=''
cleanup() {
  if [[ -n "$upload_id" ]]; then
    s3 abort-multipart-upload --key "$upload_key" --upload-id="$upload_id" >/dev/null || :
  fi
  if [[ -n "$scratch" ]]; then rm -rf -- "$scratch"; fi
  rm -rf -- "$work"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM
scratch=$(mktemp -d "$output/.archive-publish.XXXXXXXX")
cp -- "$plan" "$work/plan.json"
plan="$work/plan.json"
jq -es -L "$root" '
  include "recovery-archive";
  def utc: archive_matches("\\A[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}Z\\z") and (fromdateiso8601 | type=="number");
  length==1 and (.[0] | . as $plan |
    (del(.storage_key_arn)|keys)==["approval_expires_utc","bucket","bucket_owner","generation_sha256","max_total_bytes",
           "minimum_retention_utc","publisher_role_arn","reader_role_arn","region","schema"] and
    .schema==1 and (.bucket|archive_bucket) and (.bucket_owner|archive_owner) and (.region|archive_region) and
    ((has("storage_key_arn")|not) or (.storage_key_arn |
      archive_matches("\\Aarn:aws:kms:[a-z0-9-]+:[0-9]{12}:key/([a-f0-9]{8}(-[a-f0-9]{4}){3}-[a-f0-9]{12}|mrk-[a-f0-9]{32})\\z") and
      (split(":")[3:5]==[$plan.region,$plan.bucket_owner]))) and
    (.generation_sha256|archive_digest) and (.publisher_role_arn|archive_role) and (.reader_role_arn|archive_role) and
    .publisher_role_arn!=.reader_role_arn and (.approval_expires_utc|utc) and (.minimum_retention_utc|utc) and
    (.max_total_bytes|type=="number" and .==floor and .>0 and .<=5629499534213120))
' "$plan" >/dev/null || fail
generation=$(jq -er '.generation_sha256' "$plan")
storage_key=$(jq -er '.storage_key_arn // ""' "$plan")
if [[ -e "$output/archive.json" ]]; then
  [[ $(stat -c '%s' -- "$output/archive.json") -le 4194304 ]] || fail
  jq -es --slurpfile plan "$plan" '
    def destination: {schema,generation_sha256,region,bucket,bucket_owner,reader_role_arn};
    length==1 and (.[0]|destination)==($plan[0]|destination)
  ' "$output/archive.json" >/dev/null || fail
fi
expires=$(jq -er '.approval_expires_utc|fromdateiso8601' "$plan")
minimum_retention=$(jq -er '.minimum_retention_utc|fromdateiso8601' "$plan")
max_bytes=$(jq -er '.max_total_bytes|tostring' "$plan")
approved_now() { (($(date -u +%s) < expires)); }
approved_now || fail
((minimum_retention > expires)) || fail

stage=generation
bash "$root/recovery-capsule.sh" preflight "$trust" "$candidate" "$cutoff" "$generation" "$media" \
  </dev/null >/dev/null 3>&- || fail
[[ -z "$storage_key" || "$storage_key" != "$(jq -er '.kms_key_arn' "$trust/settings.json")" ]] || fail
local_artifact() {
  case "$1" in
    candidate/*) printf '%s/%s\n' "$candidate" "${1#candidate/}" ;;
    media/*) printf '%s/%s\n' "$media" "${1#media/}" ;;
    *) return 1 ;;
  esac
}
jq -ner -L "$root" --arg digest "$generation" --arg sig "$(hash "$candidate/generation.sig")" \
  --slurpfile m "$candidate/generation.json" --slurpfile a "$candidate/platform-artifacts.json" '
  include "recovery-archive";
  ([
    ["candidate/generation.json",$digest,16384], ["candidate/generation.sig",$sig,1024],
    ["candidate/platform-artifacts.json",$m[0].platform.artifact_closure_sha256,2097152]
  ] + archive_payloads($m[0];$a[0])) |
  select(length>=12 and length<=1024) | .[] | @tsv
' >"$work/paths" || fail
total=0
while IFS=$'\t' read -r path digest limit; do
  source=$(local_artifact "$path")
  regular "$source" || fail
  bytes=$(stat -c '%s' -- "$source")
  ((bytes <= limit && total + bytes <= max_bytes)) || fail
  total=$((total + bytes))
  printf '%s\t%s\t%s\n' "$path" "$digest" "$bytes" >>"$work/inventory"
done <"$work/paths"

stage=archive-configuration
bucket=$(jq -er '.bucket' "$plan")
owner=$(jq -er '.bucket_owner' "$plan")
region=$(jq -er '.region' "$plan")
role=$(jq -er '.publisher_role_arn' "$plan")
encryption=AES256
if [[ -n "$storage_key" ]]; then encryption=aws:kms; fi
encryption_args=(--server-side-encryption "$encryption")
if [[ -n "$storage_key" ]]; then encryption_args+=(--ssekms-key-id "$storage_key" --no-bucket-key-enabled); fi
recovery_archive_aws_init "$work" publisher "$region" "$role" "$generation" || fail
s3() {
  local action=$1
  shift
  if [[ "$action" == abort-multipart-upload ]]; then
    recovery_archive_aws_abort --bucket "$bucket" --expected-bucket-owner "$owner" "$@"
  else
    approved_now || return 1
    recovery_archive_aws "$action" --bucket "$bucket" --expected-bucket-owner "$owner" "$@"
  fi
}
days=$(s3 get-object-lock-configuration | jq -er '
  .ObjectLockConfiguration | select(.ObjectLockEnabled=="Enabled") |
  .Rule.DefaultRetention | select(.Mode=="COMPLIANCE") |
  .Days | select(type=="number" and .==floor and .>=1 and .<=36500)
') || fail
(($(date -u +%s) + days * 86400 >= minimum_retention)) || fail

current_version() {
  s3 list-object-versions --no-paginate --prefix "$1" | jq -er -L "$root" --arg key "$1" '
    include "recovery-archive";
    select(.Prefix==$key and (.IsTruncated|type=="boolean")) |
    ([.Versions[]? | select(.Key==$key)]) as $versions |
    if any(.DeleteMarkers[]?; .Key==$key) then error("delete marker")
    elif ($versions|length)==0 and .IsTruncated==false then ""
    else ($versions | map(select(.IsLatest==true)) |
      select(length==1) | .[0].VersionId | select(archive_version)) end
  '
}

upload_new() {
  local key=$1 bytes=$2 response part_size offset length number=0
  local -a condition=(--if-none-match '*')
  if ((bytes <= 64 * 1024 * 1024)); then
    response=$(s3 put-object --key "$key" --body "$scratch/source" "${condition[@]}" \
      "${encryption_args[@]}" --checksum-algorithm SHA256) || fail
  else
    # Keep one part on disk and stay below S3's 10,000-part limit.
    part_size=$((((bytes + 9999) / 10000 + 1048575) / 1048576 * 1048576))
    if ((part_size < 64 * 1024 * 1024)); then part_size=$((64 * 1024 * 1024)); fi
    upload_key=$key
    upload_id=$(s3 create-multipart-upload --key "$key" "${encryption_args[@]}" --checksum-algorithm SHA256 |
      jq -er '.UploadId | select(type=="string" and length>0 and length<=2048 and (explode|all(.>=33 and .<=126)))') || fail
    : >"$work/parts"
    for ((offset = 0; offset < bytes; offset += part_size)); do
      length=$((bytes - offset))
      if ((length > part_size)); then length=$part_size; fi
      number=$((number + 1))
      dd if="$scratch/source" of="$scratch/part" bs=1M iflag=skip_bytes,count_bytes skip="$offset" count="$length" status=none
      [[ $(stat -c '%s' -- "$scratch/part") == "$length" ]] || fail
      s3 upload-part --key "$key" --upload-id="$upload_id" --part-number "$number" --body "$scratch/part" \
        --checksum-algorithm SHA256 | jq -ec --argjson number "$number" '
          select((.ETag|type=="string" and length>0) and
            (.ChecksumSHA256|type=="string" and test("\\A[A-Za-z0-9+/]{43}=\\z"))) |
          {PartNumber:$number,ETag,ChecksumSHA256}
        ' >>"$work/parts" || fail
      rm -- "$scratch/part"
    done
    jq -s '{Parts:.}' "$work/parts" >"$work/complete.json"
    response=$(s3 complete-multipart-upload --key "$key" --upload-id="$upload_id" "${condition[@]}" \
      --multipart-upload "file://$work/complete.json") || fail
    upload_id=''
  fi
  version=$(jq -er -L "$root" 'include "recovery-archive"; .VersionId | select(archive_version)' <<<"$response") || fail
}

while IFS=$'\t' read -r path digest bytes; do
  key="generations/$generation/$path"
  stage='version-lookup'
  version=$(current_version "$key") || fail
  if [[ -z "$version" ]]; then
    stage=conditional-upload
    source=$(local_artifact "$path")
    regular "$source" || fail
    cp --reflink=auto -- "$source" "$scratch/source"
    [[ $(stat -c '%s' -- "$scratch/source") == "$bytes" && $(hash "$scratch/source") == "$digest" ]] || fail
    upload_new "$key" "$bytes"
    rm -- "$scratch/source"
  fi
  stage='version-validation'
  retain_until=$(s3 get-object-retention --key "$key" --version-id="$version" |
    jq -er '.Retention | select(.Mode=="COMPLIANCE") | .RetainUntilDate | select(type=="string")') || fail
  (($(date -u -d "$retain_until" +%s) >= minimum_retention)) || fail
  body="$scratch/readback"
  s3 get-object --key "$key" --version-id="$version" --range "bytes=0-$((bytes - 1))" "$body" |
    jq -e --arg version "$version" --argjson bytes "$bytes" --arg range "bytes 0-$((bytes - 1))/$bytes" \
      --arg encryption "$encryption" --arg key "$storage_key" '
      .VersionId==$version and .ContentLength==$bytes and .ContentRange==$range and .ServerSideEncryption==$encryption and
      (.SSEKMSKeyId // "")==$key and .BucketKeyEnabled!=true
    ' >/dev/null || fail
  regular "$body" && [[ $(stat -c '%s' -- "$body") == "$bytes" && $(hash "$body") == "$digest" ]] || fail
  rm -- "$body"
  jq -nc --arg path "$path" --arg sha "$digest" --arg version "$version" --argjson bytes "$bytes" \
    '{key:$path,value:{bytes:$bytes,sha256:$sha,version_id:$version}}' >>"$work/versions"
done <"$work/inventory"

stage=index
jq -cjS --slurpfile versions "$work/versions" '
  {schema,generation_sha256,region,bucket,bucket_owner,reader_role_arn,objects:($versions|from_entries)}
' "$plan" >"$scratch/archive.json"
[[ $(stat -c '%s' -- "$scratch/archive.json") -le 4194304 ]] || fail
if [[ -e "$output/archive.json" ]]; then
  cmp -s -- "$scratch/archive.json" "$output/archive.json" || fail
else
  sync -f -- "$scratch/archive.json"
  mv -nT -- "$scratch/archive.json" "$output/archive.json"
  [[ ! -e "$scratch/archive.json" ]] || fail
  sync -f -- "$output"
fi
printf '%s\n' RECOVERY_ARCHIVE_PUBLISH=AWAITING_SIGNATURE >&3
