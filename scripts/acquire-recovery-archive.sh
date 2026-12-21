#!/usr/bin/env bash
# Materialize one approved generation from immutable S3 versions. The runner
# serializes this operation. Only encrypted backups and signed media go to disk.
set +x
set -Eeuo pipefail
umask 077
export LC_ALL=C
exec 3>&1 2>/dev/null
fail() {
  printf '%s\n' RECOVERY_ARCHIVE=REFUSED >&3
  exit 1
}
storage_low() {
  printf '%s\n' RECOVERY_ARCHIVE=INSUFFICIENT_STORAGE >&3
  exit 1
}
trap fail ERR
[[ $# == 5 && ${RECOVERY_ARCHIVE_READ_APPROVED:-} == yes ]] || fail
trust=$1 cutoff=$2 runner=$3 volatile=$4 generation=$5
[[ "$generation" =~ ^[a-f0-9]{64}$ ]] || fail
root=$(CDPATH='' cd -- "${BASH_SOURCE[0]%/*}" && pwd -P)
# shellcheck source=scripts/recovery-archive-aws.shlib
source "$root/recovery-archive-aws.shlib"
private() { [[ "$1" == /* && -d "$1" && ! -L "$1" && -O "$1" && $(stat -c '%a' -- "$1") == 700 ]]; }
regular() { [[ -f "$1" && ! -L "$1" && -O "$1" && -s "$1" && $(stat -c '%s' -- "$1") -le "$2" ]]; }
digest() {
  local result
  result=$(sha256sum <"$1") || return
  printf '%s\n' "${result%% *}"
}
private "$trust" && private "$runner" && private "$volatile" &&
  [[ $(stat -f -c '%T' "$volatile") == tmpfs ]] || fail
case $(stat -f -c '%T' "$runner") in tmpfs | ramfs) fail ;; esac
if ! regular "$trust/checkpoint.json" 1024 || ! regular "$trust/signer.pem" 8192 ||
  ! regular "$trust/archive.json" 4194304 || ! regular "$trust/archive.sig" 1024; then fail; fi
signer=$(digest "$trust/signer.pem")
jq -es --arg digest "$generation" --arg signer "$signer" '
  length==1 and (.[0] | .manifest_sha256==$digest and .signer_sha256==$signer)
' "$trust/checkpoint.json" >/dev/null || fail
awk 'NR > 1 {exit 1} END {if (NR == 0) exit 1}' /proc/swaps || fail
IFS= read -r core_pattern </proc/sys/kernel/core_pattern || fail
[[ "$core_pattern" != '|'* ]] || fail
ulimit -c 0 || fail
work=$(mktemp -d "$volatile/.archive.XXXXXXXX")
incoming=''
cleanup() {
  if [[ -n "$incoming" ]]; then rm -f -- "$incoming"; fi
  rm -rf -- "$work"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM
index="$work/archive.json"
cp -- "$trust/archive.json" "$trust/archive.sig" "$trust/signer.pem" "$work/"
[[ $(digest "$work/signer.pem") == "$signer" ]] || fail
openssl dgst -sha256 -sigopt rsa_padding_mode:pss -sigopt rsa_mgf1_md:sha256 -sigopt rsa_pss_saltlen:32 \
  -verify "$work/signer.pem" -signature "$work/archive.sig" "$index" >/dev/null || fail
cmp -s "$index" <(jq -cjS -s 'select(length==1)|.[0]' "$index") || fail
jq -e -L "$root" --arg digest "$generation" '
  include "recovery-archive";
  def allowed_path:
    IN("candidate/generation.json","candidate/generation.sig","candidate/platform-artifacts.json",
       "candidate/capsule.kms","candidate/openbao.snap","candidate/openbao-lock.age","candidate/openbao-lock-list.json",
       "candidate/mail-backup.json","candidate/mail-volume.json","candidate/kopia-repository.tar","media/platform-source.tar")
    or archive_matches("\\Amedia/blobs/sha256/[a-f0-9]{64}\\z");
  keys==["bucket","bucket_owner","generation_sha256","objects","reader_role_arn","region","schema"] and
    .schema==1 and .generation_sha256==$digest and
    (.bucket|archive_bucket) and (.bucket_owner|archive_owner) and (.region|archive_region) and
    (.reader_role_arn|archive_role) and
    (.objects | type=="object" and (length>=12 and length<=1024) and
      .["candidate/generation.json"].sha256==$digest and
      all(to_entries[]; (.key|allowed_path) and
        (.value | keys==["bytes","sha256","version_id"] and
          (.bytes|archive_bytes) and (.sha256|archive_digest) and (.version_id|archive_version))))
' "$index" >/dev/null || fail

cache="$runner/archive"
partial="$cache/.partial-$generation"
published="$cache/$generation"
for dir in "$cache" "$partial" "$partial/candidate" "$partial/media" "$partial/media/blobs" "$partial/media/blobs/sha256"; do
  if [[ ! -e "$dir" && ! -L "$dir" ]]; then mkdir -- "$dir"; fi
  private "$dir" || fail
  if [[ "$dir" == "$cache" ]]; then cache_device=$(stat -c '%d' -- "$dir"); fi
  [[ $(stat -c '%d' -- "$dir") == "$cache_device" ]] || fail
done
[[ ! -e "$published" && ! -L "$published" ]] || fail
if [[ -e "$partial/.incoming" || -L "$partial/.incoming" ]]; then
  [[ -f "$partial/.incoming" && ! -L "$partial/.incoming" && -O "$partial/.incoming" ]] || fail
  rm -- "$partial/.incoming"
fi

require_space() {
  local required=$1 filesystem free_blocks block_size
  filesystem=$(stat -f -c '%a %S' -- "$partial") || fail
  read -r free_blocks block_size <<<"$filesystem" || fail
  ((free_blocks * block_size >= required)) || storage_low
}

# This is a lower bound. Credit allocated bytes already on this filesystem.
# The usual per-object version, range and digest checks still govern reuse.
entries=$(jq -er '.objects|to_entries[]|[.key,.value.bytes]|@tsv' "$index") || fail
minimum=0
while IFS=$'\t' read -r path bytes; do
  destination="$partial/$path"
  occupied=0
  if [[ -e "$destination" || -L "$destination" ]]; then
    [[ -f "$destination" && ! -L "$destination" && -O "$destination" ]] || fail
    allocation=$(stat -c '%d %h %b %B' -- "$destination") || fail
    read -r device links blocks block_bytes <<<"$allocation" || fail
    [[ "$device" == "$cache_device" && "$links" == 1 ]] || fail
    occupied=$((blocks * block_bytes))
  fi
  if ((occupied < bytes)); then minimum=$((minimum + bytes - occupied)); fi
done <<<"$entries"
require_space "$minimum"

bucket=$(jq -er '.bucket' "$index")
owner=$(jq -er '.bucket_owner' "$index")
region=$(jq -er '.region' "$index")
role=$(jq -er '.reader_role_arn' "$index")
recovery_archive_aws_init "$work" reader "$region" "$role" "$generation" || fail
body_matches() {
  regular "$1" "$2" && [[ $(stat -c '%s' "$1") == "$2" && $(digest "$1") == "$3" ]]
}
range_size=$((64 * 1024 * 1024))
get_range() {
  local path=$1 version=$2 start=$3 length=$4 total=$5 response
  local end=$((start + length - 1))
  local required=$length
  # A large range coexists with the bytes appended to its destination.
  if ((total > range_size)); then required=$((2 * length)); fi
  require_space "$required"
  incoming="$partial/.incoming"
  response=$(recovery_archive_aws get-object \
    --bucket "$bucket" --expected-bucket-owner "$owner" --key "generations/$generation/$path" --version-id="$version" \
    --range "bytes=$start-$end" "$incoming") || return 1
  jq -e --arg version "$version" --argjson length "$length" --arg range "bytes $start-$end/$total" '
    .VersionId==$version and .ContentLength==$length and .ContentRange==$range
  ' <<<"$response" >/dev/null && regular "$incoming" "$length" && [[ $(stat -c '%s' "$incoming") == "$length" ]]
}
fetch_large() {
  local path=$1 bytes=$2 sha=$3 version=$4 binding=$5
  local destination="$partial/$path" resume="$partial/$path.resume"
  local offset=0 length
  # A matching binding ties the partial bytes to the signed object version.
  # Round a torn append down to the last complete range before retrying it.
  if [[ -f "$destination" && -f "$resume" ]] && cmp -s -- "$resume" <(printf '%s\n' "$binding"); then
    offset=$(stat -c '%s' "$destination") || return 1
    if ((offset < bytes)); then offset=$((offset / range_size * range_size)); else offset=0; fi
  fi
  truncate -s "$offset" -- "$destination" || return 1
  if ((offset == 0)); then printf '%s\n' "$binding" >"$resume" || return 1; fi
  while ((offset < bytes)); do
    length=$((bytes - offset))
    if ((length > range_size)); then length=$range_size; fi
    get_range "$path" "$version" "$offset" "$length" "$bytes" || return 1
    cat -- "$incoming" >>"$destination" && sync -d -- "$destination" && rm -- "$incoming" || return 1
    incoming=''
    offset=$((offset + length))
  done
  if ! body_matches "$destination" "$bytes" "$sha"; then
    rm -- "$destination" "$resume"
    return 1
  fi
  rm -- "$resume"
}
fetch() {
  local path=$1 limit=$2 bytes sha version binding
  local destination="$partial/$path" resume="$partial/$path.resume"
  binding=$(jq -ecS --arg path "$path" '.objects[$path]' "$index") || return 1
  IFS=$'\t' read -r bytes sha < <(jq -er '[.bytes,.sha256] | @tsv' <<<"$binding") || return 1
  version=$(jq -er '.version_id' <<<"$binding") || return 1
  ((bytes <= limit)) || return 1
  if [[ -e "$resume" || -L "$resume" ]]; then
    [[ -f "$resume" && ! -L "$resume" && -O "$resume" && $(stat -c '%s' "$resume") -le 4096 ]] || return 1
  fi
  if body_matches "$destination" "$bytes" "$sha"; then
    rm -f -- "$resume"
    return
  fi
  if [[ -e "$destination" || -L "$destination" ]]; then
    [[ -f "$destination" && ! -L "$destination" && -O "$destination" ]] || return 1
  fi
  if ((bytes > range_size)); then
    fetch_large "$path" "$bytes" "$sha" "$version" "$binding"
    return
  fi
  get_range "$path" "$version" 0 "$bytes" "$bytes" && body_matches "$incoming" "$bytes" "$sha" || return 1
  mv -fT -- "$incoming" "$destination" || return 1
  incoming=''
  rm -f -- "$resume"
}
fetch candidate/generation.json 16384 || fail
fetch candidate/generation.sig 1024 || fail
fetch candidate/platform-artifacts.json 2097152 || fail
bash "$root/recovery-capsule.sh" verify-control "$trust" "$partial/candidate" "$generation" </dev/null >/dev/null 3>&- || fail

manifest="$partial/candidate/generation.json"
catalog="$partial/candidate/platform-artifacts.json"
transfer=$(jq -er -L "$root" --slurpfile m "$manifest" --slurpfile a "$catalog" '
  include "recovery-archive";
  archive_payloads($m[0];$a[0]) as $required |
  .objects as $objects |
  select(($objects|keys)==(($required|map(.[0]))+
    ["candidate/generation.json","candidate/generation.sig","candidate/platform-artifacts.json"]|sort)) |
  select(all($required[]; . as [$path,$hash,$limit] | $objects[$path].sha256==$hash and $objects[$path].bytes<=$limit)) |
  $required[] | [.[0],.[2]] | @tsv
' "$index") || fail
while IFS=$'\t' read -r path limit; do fetch "$path" "$limit" || fail; done <<<"$transfer"
bash "$root/recovery-capsule.sh" preflight "$trust" "$partial/candidate" "$cutoff" "$generation" "$partial/media" \
  </dev/null >/dev/null 3>&- || fail
sync -f -- "$partial"
mv -nT -- "$partial" "$published"
[[ ! -e "$partial" ]] || fail
sync -f -- "$cache"
printf '%s\n' RECOVERY_ARCHIVE=VERIFIED >&3
