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
trap fail ERR
[[ $# == 5 && ${RECOVERY_ARCHIVE_READ_APPROVED:-} == yes ]] || fail
trust=$1 cutoff=$2 runner=$3 volatile=$4 generation=$5
[[ "$generation" =~ ^[a-f0-9]{64}$ ]] || fail
root=$(CDPATH='' cd -- "${BASH_SOURCE[0]%/*}" && pwd -P)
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
  ! regular "$trust/archive.json" 524288 || ! regular "$trust/archive.sig" 1024; then fail; fi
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
jq -e --arg digest "$generation" '
  def matches($pattern): type=="string" and test($pattern);
  def allowed_path:
    IN("candidate/generation.json","candidate/generation.sig","candidate/platform-artifacts.json",
       "candidate/capsule.kms","candidate/openbao.snap","candidate/openbao-lock.age","candidate/openbao-lock-list.json",
       "candidate/mail-backup.json","candidate/mail-volume.json","candidate/kopia-repository.tar","media/platform-source.tar")
    or matches("\\Amedia/blobs/sha256/[a-f0-9]{64}\\z");
  keys==["bucket","bucket_owner","generation_sha256","objects","reader_role_arn","region","schema"] and
    .schema==1 and .generation_sha256==$digest and
    (.bucket|matches("\\A[a-z0-9][a-z0-9-]{1,61}[a-z0-9]\\z")) and
    (.bucket_owner|matches("\\A[0-9]{12}\\z")) and (.region|matches("\\A[a-z]{2}-[a-z0-9-]+-[0-9]+\\z")) and
    (.reader_role_arn|matches("\\Aarn:aws:iam::[0-9]{12}:role/[A-Za-z0-9_+=,.@/-]+\\z")) and
    (.objects | type=="object" and (length>=12 and length<=1024) and
      .["candidate/generation.json"].sha256==$digest and
      all(to_entries[]; (.key|allowed_path) and
        (.value | keys==["bytes","sha256","version_id"] and
          (.bytes | type=="number" and .==floor and .>0 and .<=5497558138880) and
          (.sha256|matches("\\A[a-f0-9]{64}\\z")) and
          (.version_id | type=="string" and (utf8bytelength>=1 and utf8bytelength<=1024) and .!="null" and
            (explode | all(.>=32 and .!=127))))))
' "$index" >/dev/null || fail

cache="$runner/archive"
partial="$cache/.partial-$generation"
published="$cache/$generation"
for dir in "$cache" "$partial" "$partial/candidate" "$partial/media" "$partial/media/blobs" "$partial/media/blobs/sha256"; do
  if [[ ! -e "$dir" && ! -L "$dir" ]]; then mkdir -- "$dir"; fi
  private "$dir" || fail
done
[[ ! -e "$published" && ! -L "$published" ]] || fail
if [[ -e "$partial/.incoming" || -L "$partial/.incoming" ]]; then
  [[ -f "$partial/.incoming" && ! -L "$partial/.incoming" && -O "$partial/.incoming" ]] || fail
  rm -- "$partial/.incoming"
fi

bucket=$(jq -er '.bucket' "$index")
owner=$(jq -er '.bucket_owner' "$index")
region=$(jq -er '.region' "$index")
role=$(jq -er '.reader_role_arn' "$index")
mkdir -- "$work/home"
printf '[profile recovery-archive]\nrole_arn = %s\ncredential_source = Ec2InstanceMetadata\nrole_session_name = dr-archive-%s\nregion = %s\n' \
  "$role" "${generation:0:32}" "$region" >"$work/aws.config"
aws_env=(env -i "PATH=$PATH" LC_ALL=C "HOME=$work/home" "TMPDIR=$work" "AWS_CONFIG_FILE=$work/aws.config"
  AWS_SHARED_CREDENTIALS_FILE=/dev/null AWS_EC2_METADATA_V1_DISABLED=true AWS_IGNORE_CONFIGURED_ENDPOINT_URLS=true
  AWS_MAX_ATTEMPTS=1 AWS_CLI_AUTO_PROMPT=off)
[[ $("${aws_env[@]}" aws --version) == aws-cli/2.* ]] || fail
body_matches() {
  regular "$1" "$2" && [[ $(stat -c '%s' "$1") == "$2" && $(digest "$1") == "$3" ]]
}
fetch() {
  local path=$1 limit=$2 bytes sha version response destination
  destination="$partial/$path"
  IFS=$'\t' read -r bytes sha < <(jq -er --arg path "$path" \
    '.objects[$path] | [.bytes,.sha256] | @tsv' "$index") || return 1
  version=$(jq -er --arg path "$path" '.objects[$path].version_id' "$index") || return 1
  ((bytes <= limit)) || return 1
  if body_matches "$destination" "$bytes" "$sha"; then return 0; fi
  if [[ -e "$destination" || -L "$destination" ]]; then
    [[ -f "$destination" && ! -L "$destination" && -O "$destination" ]] || return 1
  fi
  incoming="$partial/.incoming"
  response=$("${aws_env[@]}" aws --profile recovery-archive --region "$region" --no-cli-pager --no-cli-auto-prompt \
    --output json --cli-connect-timeout 8 --cli-read-timeout 30 s3api get-object \
    --bucket "$bucket" --expected-bucket-owner "$owner" --key "generations/$generation/$path" --version-id="$version" \
    --range "bytes=0-$((bytes - 1))" "$incoming" 3>&-) || return 1
  jq -e --arg version "$version" --argjson bytes "$bytes" --arg range "bytes 0-$((bytes - 1))/$bytes" '
    .VersionId==$version and .ContentLength==$bytes and .ContentRange==$range
  ' <<<"$response" >/dev/null && body_matches "$incoming" "$bytes" "$sha" || return 1
  mv -fT -- "$incoming" "$destination" || return 1
  incoming=''
}
fetch candidate/generation.json 16384 || fail
fetch candidate/generation.sig 1024 || fail
fetch candidate/platform-artifacts.json 2097152 || fail
bash "$root/recovery-capsule.sh" verify-control "$trust" "$partial/candidate" "$generation" </dev/null >/dev/null 3>&- || fail

manifest="$partial/candidate/generation.json"
catalog="$partial/candidate/platform-artifacts.json"
transfer=$(jq -er --slurpfile m "$manifest" --slurpfile a "$catalog" '
  ([
    ["candidate/capsule.kms",$m[0].package.sha256,8192],
    ["candidate/openbao.snap",$m[0].snapshot.sha256,5497558138880],
    ["candidate/openbao-lock.age",$m[0].lock.sha256,1048576],
    ["candidate/openbao-lock-list.json",$m[0].lock.inventory_sha256,10485760],
    ["candidate/mail-backup.json",$m[0].mail.backup_sha256,2097152],
    ["candidate/mail-volume.json",$m[0].mail.receipt_sha256,2097152],
    ["candidate/kopia-repository.tar",$m[0].mail.archive_sha256,5497558138880],
    ["media/platform-source.tar",$a[0].source_bundle_sha256,5497558138880]
  ] + ($a[0].artifacts | map(.sha256) | unique | map(["media/blobs/sha256/"+.,.,5497558138880]))) as $required |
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
