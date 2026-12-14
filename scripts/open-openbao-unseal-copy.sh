#!/usr/bin/env bash
# Open the locked copy of OpenBao's unseal key and root token that
# scripts/lock-openbao-unseal-key.sh keeps in the recovery bucket.
#
# A snapshot is restored with the keys that were current when it was taken.
# Each copy is named by the UTC second it was stored, and the lock reads the
# cluster's keys before it names the copy, so a copy's keys were already current
# at its own name. The copy that pairs with a snapshot is therefore the newest
# one named at or before the snapshot's time: the cutoff is that time, and a
# copy named in the same second as the snapshot is included. Pass the current
# time to open the newest copy.
#
# Usage: open-openbao-unseal-copy.sh <work dir> <cutoff UTC YYYYMMDD-HHMMSS>
#   The work dir is a private tmpfs directory the caller removes. It reads:
#   RECOVERY_R2_ACCESS_KEY_ID      recovery bucket credential
#   RECOVERY_R2_SECRET_ACCESS_KEY
#   OPENBAO_RECOVERY_AGE_KEY       the recovery key (age identity)
# It writes <work dir>/unseal-key and <work dir>/root-token, each holding only
# its value with no line break, and nothing else. Prints one result line and
# never a key: OPENBAO_UNSEAL_COPY=OPENED object=<name>, or
# OPENBAO_UNSEAL_COPY=UNVERIFIED stage=<stage> with exit 2.
set +x
set -euo pipefail
umask 077
stage=input
private=''
wrote_key=false
wrote_token=false
opened=false
fail() {
  printf 'OPENBAO_UNSEAL_COPY=UNVERIFIED stage=%s\n' "$stage" >&2
  exit 2
}
# Intermediate files, the recovery key among them, never outlive the run, and a
# run that does not finish leaves no half of the pair behind.
cleanup() {
  if [[ -n $private ]]; then rm -rf "$private"; fi
  if [[ $opened != true ]]; then
    if [[ $wrote_key == true ]]; then rm -f "$work/unseal-key"; fi
    if [[ $wrote_token == true ]]; then rm -f "$work/root-token"; fi
  fi
}
trap cleanup EXIT
trap 'fail' ERR

root=$(CDPATH='' cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd)
work=${1:-}
cutoff=${2:-}
[[ $# == 2 && -d $work && ! -L $work && $cutoff =~ ^[0-9]{8}-[0-9]{6}$ ]] || fail
for name in unseal-key root-token; do
  [[ ! -e $work/$name && ! -L $work/$name ]] || fail
done
[[ -n ${RECOVERY_R2_ACCESS_KEY_ID:-} && -n ${RECOVERY_R2_SECRET_ACCESS_KEY:-} && -n ${OPENBAO_RECOVERY_AGE_KEY:-} ]] || fail
for tool in jq aws age age-keygen cmp; do command -v "$tool" >/dev/null 2>&1 || fail; done

stage=configuration
setting() { sed -n "s/^  $1: *//p" "$2"; }
endpoint=$(setting r2_endpoint "$root/k8s/bases/bootstrap/config-map.yaml")
bucket=$(setting r2_recovery_bucket "$root/k8s/clusters/prod/bootstrap/config-map.yaml")
recipient=$(setting openbao_recovery_recipient "$root/k8s/clusters/prod/bootstrap/config-map.yaml")
[[ $endpoint =~ ^https://[a-f0-9]{32}\.r2\.cloudflarestorage\.com$ ]] || fail
[[ $bucket =~ ^[a-z0-9][a-z0-9-]{1,61}[a-z0-9]$ && $bucket != platform-backups ]] || fail
# Only a post-quantum (ML-KEM-768 + X25519) recipient: age is retiring
# encryption to classic X25519 keys. Length and characters are checked apart,
# since some regex engines refuse a repeat count this large.
[[ ${#recipient} == 1959 && $recipient =~ ^age1pq1[02-9ac-hj-np-z]+$ ]] || fail

stage=workspace
private=$(mktemp -d "$work/.unseal-copy.XXXXXXXX")

# The GitHub-held key must include the one the repository locks to, or it
# cannot open a copy the lock stored. While the recovery key is replaced it also
# holds the previous key, one key per line, and every key given may open the
# copy, so a snapshot taken before the replacement still opens.
stage=recovery-key
identity="$private/recovery.keys"
: >"$identity"
matched=0
while IFS= read -r line || [[ -n $line ]]; do
  line=${line%$'\r'}
  case $line in
    '' | '#'*) continue ;;
    AGE-SECRET-KEY-*)
      printf '%s\n' "$line" >>"$identity"
      printf '%s\n' "$line" >"$private/candidate.key"
      ;;
    *) fail ;;
  esac
  # age-keygen's error for a malformed key can quote part of it, and this log
  # is public, so its stderr is dropped; the stage still fails.
  candidate=$(age-keygen -y "$private/candidate.key" 2>/dev/null) || fail
  if [[ $candidate == "$recipient" ]]; then matched=$((matched + 1)); fi
done <<<"$OPENBAO_RECOVERY_AGE_KEY"
unset OPENBAO_RECOVERY_AGE_KEY line
rm -f "$private/candidate.key"
[[ $matched == 1 ]] || fail

export AWS_ACCESS_KEY_ID=$RECOVERY_R2_ACCESS_KEY_ID AWS_SECRET_ACCESS_KEY=$RECOVERY_R2_SECRET_ACCESS_KEY
unset RECOVERY_R2_ACCESS_KEY_ID RECOVERY_R2_SECRET_ACCESS_KEY
export AWS_DEFAULT_REGION=auto AWS_EC2_METADATA_DISABLED=true AWS_CONFIG_FILE=/dev/null AWS_SHARED_CREDENTIALS_FILE=/dev/null
s3() { aws --endpoint-url "$endpoint" --no-cli-pager --output json s3api "$@"; }

# A partial listing could hide the copy that pairs with the snapshot.
stage=list
s3 list-objects-v2 --bucket "$bucket" --prefix openbao-unseal/ >"$private/list.json" 2>/dev/null || fail
jq -e '(.IsTruncated // false)==false and ((.Contents // []) | type)=="array"' "$private/list.json" >/dev/null 2>&1 || fail

stage=select
object=$(jq -r --arg cutoff "openbao-unseal/$cutoff.age" '
  [(.Contents // [])[].Key | select(type == "string" and test("^openbao-unseal/[0-9]{8}-[0-9]{6}\\.age$") and . <= $cutoff)] |
  sort | last // ""' "$private/list.json" 2>/dev/null)
[[ $object =~ ^openbao-unseal/[0-9]{8}-[0-9]{6}\.age$ ]] || fail

stage=download
s3 get-object --bucket "$bucket" --key "$object" "$private/copy.age" >/dev/null 2>&1 || fail
[[ -s $private/copy.age ]] || fail

stage=open
age --decrypt --identity "$identity" --output "$private/copy.json" "$private/copy.age" 2>/dev/null || fail
rm -f "$identity"

# Exactly what the lock stores: one compact object with sorted keys, the two
# values and nothing else, no line break, each value in the lock's own shape.
stage=shape
jq -e -s 'length == 1 and (.[0] | type == "object" and keys == ["root-token", "unseal-key"] and
    (.["unseal-key"] | type == "string" and test("\\A[A-Za-z0-9+/]{16,512}={0,2}\\z")) and
    (.["root-token"] | type == "string" and test("\\A[A-Za-z0-9._-]{8,256}\\z")))' \
  "$private/copy.json" >/dev/null 2>&1 || fail
jq -cjS -s '.[0]' "$private/copy.json" >"$private/canonical.json" 2>/dev/null || fail
cmp -s "$private/canonical.json" "$private/copy.json" || fail

# Each value is written whole beside the copy, then linked into place: a link
# never replaces an existing file, so the caller gets complete values or none.
stage=output
jq -j '.["unseal-key"]' "$private/copy.json" >"$private/unseal-key" 2>/dev/null || fail
jq -j '.["root-token"]' "$private/copy.json" >"$private/root-token" 2>/dev/null || fail
[[ -s $private/unseal-key && -s $private/root-token ]] || fail
ln "$private/unseal-key" "$work/unseal-key" 2>/dev/null || fail
wrote_key=true
ln "$private/root-token" "$work/root-token" 2>/dev/null || fail
wrote_token=true
opened=true
printf 'OPENBAO_UNSEAL_COPY=OPENED object=%s\n' "$object"
