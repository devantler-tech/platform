#!/usr/bin/env bash
# Lock OpenBao's unseal key with the recovery recipient and keep the locked copy
# beside OpenBao's snapshots in the recovery bucket.
#
# A rebuild needs the unseal key that was current when its snapshot was taken,
# and it must get that key without a backup of the cluster's own Secrets. The
# recovery key's private half is held only in the GitHub prod environment, so
# only a workflow there can open the copy. Copies are written once and never
# replaced: an older snapshot still finds the key that seals it.
#
# The run proves its own result: it reads the stored copy back, opens it with
# the recovery key and compares it with the cluster's keys. A run that finds the
# newest stored copy already opens to the current keys stores nothing.
#
# Usage: lock-openbao-unseal-key.sh <work dir> [pending]
#   pending locks a key OpenBao does not use yet, under
#   openbao-unseal/pending-<time>.age. It is always stored, and neither a
#   rebuild nor a later lock takes it for the current key.
#   The work dir is a private tmpfs directory the caller removes. It reads:
#   KUBECONFIG                     kubeconfig inside the work dir
#   RECOVERY_R2_ACCESS_KEY_ID      recovery bucket credential
#   RECOVERY_R2_SECRET_ACCESS_KEY
#   OPENBAO_RECOVERY_AGE_KEY       the recovery key (age identity)
# Prints one result line and never a key: OPENBAO_UNSEAL_LOCK=VERIFIED, or
# OPENBAO_UNSEAL_LOCK=UNVERIFIED stage=<stage> with exit 2.
set +x
set -euo pipefail
umask 077
stage=input
fail() {
  printf 'OPENBAO_UNSEAL_LOCK=UNVERIFIED stage=%s\n' "$stage" >&2
  exit 2
}
trap 'fail' ERR

root=$(CDPATH='' cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd)
work=${1:-}
kind=${2:-}
[[ ($# == 1 || ($# == 2 && $kind == pending)) && -d $work && ! -L $work && ${KUBECONFIG:-} == "$work/kubeconfig" && -f $KUBECONFIG ]] || fail
[[ -n ${RECOVERY_R2_ACCESS_KEY_ID:-} && -n ${RECOVERY_R2_SECRET_ACCESS_KEY:-} && -n ${OPENBAO_RECOVERY_AGE_KEY:-} ]] || fail
for tool in kubectl jq aws age age-keygen base64 cmp; do command -v "$tool" >/dev/null 2>&1 || fail; done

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

# The GitHub-held key must include the one the repository locks to, or no copy
# this run stores could ever be opened by a rebuild. While the recovery key is
# replaced it also holds the previous key, one key per line, so snapshots taken
# before the replacement still open. Only the key the repository locks to judges
# the newest copy, so a copy locked to the previous key is replaced.
stage=recovery-key
identity="$work/recovery.key"
matched=0
while IFS= read -r line || [[ -n $line ]]; do
  line=${line%$'\r'}
  case $line in
    '' | '#'*) continue ;;
    AGE-SECRET-KEY-*) printf '%s\n' "$line" >"$work/candidate.key" ;;
    *) fail ;;
  esac
  # age-keygen's error for a malformed key can quote part of it, and this log
  # is public, so its stderr is dropped; the stage still fails.
  candidate=$(age-keygen -y "$work/candidate.key" 2>/dev/null) || fail
  if [[ $candidate == "$recipient" ]]; then
    mv "$work/candidate.key" "$identity"
    matched=$((matched + 1))
  fi
done <<<"$OPENBAO_RECOVERY_AGE_KEY"
unset OPENBAO_RECOVERY_AGE_KEY line
rm -f "$work/candidate.key"
[[ $matched == 1 ]] || fail

# The copy holds the unseal key and the root token together, exactly as the
# rebuild restores them. The root token adds nothing for whoever can open the
# copy: the unseal key alone can make a new root token.
stage=unseal-key
# Pin the production context: the kubeconfig's current context could name
# another cluster, whose key would then be locked as production's.
kubectl --context=admin@prod -n openbao --request-timeout=25s get secret openbao-unseal -o json \
  >"$work/secret.json" 2>/dev/null || fail
# A key the key change could not confirm in use is never locked: a snapshot
# would be paired with it (docs/dr/openbao.md, unseal-key-unconfirmed).
stage=unconfirmed
jq -e '.metadata.annotations["platform.devantler.tech/openbao-unseal-key"] == null' "$work/secret.json" >/dev/null 2>&1 || fail
stage=unseal-key
jq -cjS 'select(.apiVersion=="v1" and .kind=="Secret" and .metadata.name=="openbao-unseal" and
    .metadata.namespace=="openbao" and .metadata.deletionTimestamp==null) |
  .data | {"unseal-key": (.["unseal-key"] | @base64d), "root-token": (.["root-token"] | @base64d)} |
  select((.["unseal-key"] | test("\\A[A-Za-z0-9+/]{16,512}={0,2}\\z")) and
    (.["root-token"] | test("\\A[A-Za-z0-9._-]{8,256}\\z")))' "$work/secret.json" >"$work/unseal" 2>/dev/null || fail
rm -f "$work/secret.json"
[[ -s $work/unseal ]] || fail

export AWS_ACCESS_KEY_ID=$RECOVERY_R2_ACCESS_KEY_ID AWS_SECRET_ACCESS_KEY=$RECOVERY_R2_SECRET_ACCESS_KEY
unset RECOVERY_R2_ACCESS_KEY_ID RECOVERY_R2_SECRET_ACCESS_KEY
export AWS_DEFAULT_REGION=auto AWS_EC2_METADATA_DISABLED=true AWS_CONFIG_FILE=/dev/null AWS_SHARED_CREDENTIALS_FILE=/dev/null
s3() { aws --endpoint-url "$endpoint" --no-cli-pager --output json s3api "$@"; }

# Opens a stored copy and requires it to hold exactly the cluster's key: 0 it
# does, 1 it does not or cannot be opened with the recovery key (a copy locked
# to a replaced recovery key), 2 it could not be read.
matches() {
  local object=$1
  rm -f "$work/stored.age" "$work/stored"
  s3 get-object --bucket "$bucket" --key "$object" "$work/stored.age" >/dev/null 2>&1 || return 2
  age --decrypt --identity "$identity" --output "$work/stored" "$work/stored.age" 2>/dev/null || return 1
  cmp -s "$work/stored" "$work/unseal"
}

stage=list
s3 list-objects-v2 --bucket "$bucket" --prefix openbao-unseal/ >"$work/list.json" 2>/dev/null || fail
jq -e '(.IsTruncated // false)==false and ((.Contents // []) | type)=="array"' "$work/list.json" >/dev/null || fail
newest=$(jq -r '[(.Contents // [])[].Key | select(test("^openbao-unseal/[0-9]{8}-[0-9]{6}\\.age$"))] | sort | last // ""' "$work/list.json")
if [[ -n $newest && -z $kind ]]; then
  stage=compare
  status=0
  matches "$newest" || status=$?
  case $status in
    0)
      printf 'OPENBAO_UNSEAL_LOCK=VERIFIED object=%s state=unchanged\n' "$newest"
      exit 0
      ;;
    1) ;;
    *) fail ;;
  esac
fi

stage=lock
lock_name() { printf 'openbao-unseal/%s%s.age' "${kind:+pending-}" "$(date -u +%Y%m%d-%H%M%S)"; }
object=$(lock_name) || fail
# A snapshot pairs with the newest copy, and a copy is never replaced, so an
# ordinary copy must sort after the newest one. Two locks within one second
# would share a name: wait for the next second.
if [[ -z $kind && -n $newest ]]; then
  for _ in 1 2 3; do
    [[ $object > "$newest" ]] && break
    sleep 1
    object=$(lock_name) || fail
  done
  [[ $object > "$newest" ]] || fail
fi
age --encrypt --recipient "$recipient" --output "$work/unseal.age" "$work/unseal" 2>/dev/null || fail
stage=store
# Create-only: a copy that already exists is never replaced.
s3 put-object --bucket "$bucket" --key "$object" --body "$work/unseal.age" --if-none-match '*' >/dev/null 2>&1 || fail
stage=readback
matches "$object" || fail
printf 'OPENBAO_UNSEAL_LOCK=VERIFIED object=%s state=stored\n' "$object"
