#!/usr/bin/env bash
# Change OpenBao's unseal key and root token, and start a new keyring term.
#
# A copy of the unseal key or root token can outlive the place it was meant to
# stay in. This run makes every earlier copy useless against the running
# OpenBao: the root key is split into a new unseal key, new writes use a new
# keyring term, and a new root token replaces the old one, which is revoked.
# Stored data stays readable and keeps its values; replacing values is a
# separate decision.
#
# The order keeps a working key safe at every step:
#  1. The current pair is locked into the recovery bucket
#     (lock-openbao-unseal-key.sh) before anything changes.
#  2. The new unseal key is written to the openbao-unseal Secret before OpenBao
#     starts using it (rotation with verification). A run that stops in between
#     leaves OpenBao on the old key, whose locked copy exists, and is cancelled
#     and put back when it can be.
#  3. Verifying the new key commits it, and the pair is locked again.
#  4. The keyring term is rotated; a new orphan root token is created, stored
#     and proven; the old token is revoked and must then be refused; the pair is
#     locked a final time; every pod must be unsealed and see the new key.
#
# Usage: change-openbao-keys.sh <work dir>
#   The work dir is a private tmpfs directory the caller removes. It reads the
#   same inputs as lock-openbao-unseal-key.sh, which it runs three times.
# Prints one result line and never a key or token:
#   OPENBAO_KEYS=CHANGED term=<keyring term>
#   OPENBAO_KEYS=UNVERIFIED stage=<stage> changed=<what changed so far>, exit 2
set +x
set -Eeuo pipefail
umask 077
stage=input
changed=none
fail() {
  trap - ERR
  printf 'OPENBAO_KEYS=UNVERIFIED stage=%s changed=%s\n' "$stage" "$changed" >&2
  exit 2
}
trap 'fail' ERR

root=$(CDPATH='' cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd)
work=${1:-}
[[ $# == 1 && -d $work && ! -L $work && ${KUBECONFIG:-} == "$work/kubeconfig" && -f $KUBECONFIG ]] || fail
for tool in kubectl jq base64 cmp date; do command -v "$tool" >/dev/null 2>&1 || fail; done

# Never during the nightly backup and snapshot window.
stage=window
now=$(date -u +%H%M)
[[ $now =~ ^[0-9]{4}$ ]] || fail
((10#$now < 130 || 10#$now > 545)) || fail

k() { kubectl --context=admin@prod -n openbao --request-timeout=25s "$@"; }
# Each OpenBao call is one fixed operation, named by $0 of the pod's shell.
# Keys, tokens and nonces arrive on stdin only, never as arguments.
# shellcheck disable=SC2016 # Expanded by the pod's shell.
ops='export BAO_ADDR=http://127.0.0.1:8200
unset BAO_TOKEN
token() { IFS= read -r BAO_TOKEN; export BAO_TOKEN; }
case "$0" in
  status) bao status -format=json || test "$?" = 2 ;;
  rotation-status) bao operator rotate-keys -status -format=json ;;
  root-status) bao operator generate-root -status -format=json ;;
  lookup) token; bao token lookup -format=json ;;
  key-status) token; bao read -format=json sys/key-status ;;
  rotate-init) bao operator rotate-keys -init -key-shares=1 -key-threshold=1 -verify -format=json ;;
  rotate-update) IFS= read -r nonce; bao operator rotate-keys -nonce="$nonce" -format=json - ;;
  rotate-verify) IFS= read -r nonce; bao operator rotate-keys -verify -nonce="$nonce" -format=json - ;;
  rotate-cancel) bao operator rotate-keys -cancel ;;
  keyring) token; bao operator rotate -format=json ;;
  create-root) token; bao token create -orphan -policy=root -no-default-policy -format=json ;;
  revoke-self) token; bao token revoke -self ;;
  mounted) IFS= read -r key; printf "%s" "$key" | cmp -s - /openbao/unseal/unseal-key ;;
  *) exit 64 ;;
esac'
bao_op() { k exec -i "$1" -c openbao -- sh -ec "$ops" "$2"; }
# Writes its arguments one per line; printf is a builtin, so no process lists them.
feed() { printf '%s\n' "$@"; }
held() { printf '%s' "$(<"$work/$1")"; }
# The stored shapes: a base64 unseal key and a token. Lengths are checked apart
# from the pattern because some regex engines cap a repetition at 255.
unseal_shaped() {
  local value
  value=$(held "$1")
  [[ $value =~ ^[A-Za-z0-9+/]+={0,2}$ ]] && ((${#value} >= 16 && ${#value} <= 514))
}
token_shaped() {
  local value
  value=$(held "$1")
  [[ $value =~ ^[A-Za-z0-9._-]+$ ]] && ((${#value} >= 8 && ${#value} <= 256))
}

# The cluster must be settled: every replica ready on one revision, unsealed,
# exactly one active, no Job running and no rotation or root generation open.
stage=preflight
k get statefulset openbao -o json >"$work/keys-sts.json" 2>/dev/null || fail
replicas=$(jq -er 'select(.spec.replicas >= 1 and .status.readyReplicas == .spec.replicas and
  .status.currentRevision == .status.updateRevision) | .spec.replicas' "$work/keys-sts.json") || fail
pods=()
active=
for ((i = 0; i < replicas; i++)); do
  pods+=("openbao-$i")
  bao_op "openbao-$i" status </dev/null >"$work/keys-status.json" 2>/dev/null || fail
  jq -e '.initialized == true and .sealed == false' "$work/keys-status.json" >/dev/null || fail
  if jq -e '.is_self == true' "$work/keys-status.json" >/dev/null; then
    [[ -z $active ]] || fail
    active=openbao-$i
  fi
done
[[ -n $active ]] || fail
k get jobs -o json >"$work/keys-jobs.json" 2>/dev/null || fail
jq -e '.items | type == "array" and all(.[]; (.status.active // 0) == 0)' "$work/keys-jobs.json" >/dev/null || fail
for check in rotation-status root-status; do
  bao_op "$active" "$check" </dev/null >"$work/keys-check.json" 2>/dev/null || fail
  jq -e '.started == false' "$work/keys-check.json" >/dev/null || fail
done

# Reads the Secret into keys-secret.json, and the pair into keys-<prefix>-unseal
# and keys-<prefix>-token.
read_secret() {
  k get secret openbao-unseal -o json >"$work/keys-secret.json" 2>/dev/null || return 1
  local field
  for field in unseal-key root-token; do
    jq -je --arg f "$field" 'select(.apiVersion == "v1" and .kind == "Secret" and
        .metadata.name == "openbao-unseal" and .metadata.namespace == "openbao" and .metadata.deletionTimestamp == null) |
      .data[$f] | @base64d' "$work/keys-secret.json" >"$work/keys-$1-${field%%-*}" 2>/dev/null || return 1
  done
  unseal_shaped "keys-$1-unseal" && token_shaped "keys-$1-root"
}
# Replaces the Secret last read with the given pair at its resourceVersion,
# then reads it back and requires exactly that pair.
put_secret() {
  jq --rawfile u "$work/keys-$1-unseal" --rawfile t "$work/keys-$2-root" \
    '.data["unseal-key"] = ($u | @base64) | .data["root-token"] = ($t | @base64) | del(.metadata.managedFields)' \
    "$work/keys-secret.json" >"$work/keys-put.json" || return 1
  k replace -f "$work/keys-put.json" >/dev/null 2>&1 || return 1
  read_secret check || return 1
  cmp -s "$work/keys-check-unseal" "$work/keys-$1-unseal" && cmp -s "$work/keys-check-root" "$work/keys-$2-root"
}
lock() {
  bash "$root/scripts/lock-openbao-unseal-key.sh" "$work" >"$work/keys-lock.out" 2>&1 || return 1
  grep -qE '^OPENBAO_UNSEAL_LOCK=VERIFIED object=openbao-unseal/[0-9]{8}-[0-9]{6}\.age state=(stored|unchanged)$' "$work/keys-lock.out"
}
term() {
  bao_op "$active" key-status < <(feed "$(held keys-old-root)") >"$work/keys-term.json" 2>/dev/null || return 1
  jq -er '.data.term | select(type == "number" and . >= 1)' "$work/keys-term.json"
}

stage=current-keys
read_secret old || fail
bao_op "$active" lookup < <(feed "$(held keys-old-root)") >"$work/keys-lookup.json" 2>/dev/null || fail
jq -e '.data.policies == ["root"]' "$work/keys-lookup.json" >/dev/null || fail
old_accessor=$(jq -er '.data.accessor | select(type == "string" and length > 0)' "$work/keys-lookup.json") || fail
term_before=$(term) || fail

stage=lock-before
lock || fail

# Anything that fails before the new key is committed cancels the rotation and
# puts the old pair back, so OpenBao and the Secret keep agreeing.
undo() {
  local left=()
  bao_op "$active" rotate-cancel </dev/null >/dev/null 2>&1 || true
  if ! bao_op "$active" rotation-status </dev/null >"$work/keys-check.json" 2>/dev/null ||
    ! jq -e '.started == false' "$work/keys-check.json" >/dev/null; then
    left+=(rotation-open)
  fi
  if read_secret check && cmp -s "$work/keys-check-unseal" "$work/keys-old-unseal" &&
    cmp -s "$work/keys-check-root" "$work/keys-old-root"; then
    :
  elif ! read_secret check || ! put_secret old old; then
    left+=(secret-unconfirmed)
  fi
  changed=$(
    IFS=,
    printf '%s' "${left[*]:-none}"
  )
  fail
}

stage=rotate-init
bao_op "$active" rotate-init </dev/null >"$work/keys-init.json" 2>/dev/null || undo
nonce=$(jq -er 'select(.started == true and .verification_required == true and .t == 1 and .n == 1) |
  .nonce | select(test("^[A-Za-z0-9-]{8,64}$"))' "$work/keys-init.json") || undo

stage=rotate-update
bao_op "$active" rotate-update < <(feed "$nonce" "$(held keys-old-unseal)") >"$work/keys-update.json" 2>/dev/null || undo
jq -je 'select(.complete == true and .verification_required == true and (.keys_base64 | length) == 1) |
  .keys_base64[0]' "$work/keys-update.json" >"$work/keys-new-unseal" 2>/dev/null || undo
verification=$(jq -er '.verification_nonce | select(test("^[A-Za-z0-9-]{8,64}$"))' "$work/keys-update.json") || undo
rm -f "$work/keys-update.json"
unseal_shaped keys-new-unseal || undo
! cmp -s "$work/keys-new-unseal" "$work/keys-old-unseal" || undo

stage=store-unseal-key
put_secret new old || undo

# A verification that commits ends the rotation. One that fails while the
# rotation is still open did not commit; any other outcome cannot be told
# apart, so the run stops with the new key stored and the old key locked.
stage=rotate-verify
if ! bao_op "$active" rotate-verify < <(feed "$verification" "$(held keys-new-unseal)") >/dev/null 2>&1; then
  if bao_op "$active" rotation-status </dev/null >"$work/keys-check.json" 2>/dev/null &&
    jq -e '.started == true' "$work/keys-check.json" >/dev/null; then
    undo
  fi
  changed=unseal-key-unconfirmed
  fail
fi
bao_op "$active" rotation-status </dev/null >"$work/keys-check.json" 2>/dev/null || {
  changed=unseal-key-unconfirmed
  fail
}
jq -e '.started == false' "$work/keys-check.json" >/dev/null || {
  changed=unseal-key-unconfirmed
  fail
}
changed=unseal-key

stage=lock-new-key
lock || fail

stage=keyring
bao_op "$active" keyring < <(feed "$(held keys-old-root)") >/dev/null 2>&1 || fail
term_after=$(term) || fail
((term_after > term_before)) || fail
changed=unseal-key,keyring

# A root token this run made but cannot use or record must not stay valid.
drop_new_token() {
  if ! cmp -s "$work/keys-new-root" "$work/keys-old-root"; then
    bao_op "$active" revoke-self < <(feed "$(held keys-new-root)") >/dev/null 2>&1 || changed=$changed,stray-token
  fi
  fail
}

stage=create-root
bao_op "$active" create-root < <(feed "$(held keys-old-root)") >"$work/keys-create.json" 2>/dev/null || fail
jq -je '.auth.client_token | select(type == "string" and length > 0)' "$work/keys-create.json" \
  >"$work/keys-new-root" 2>/dev/null || fail
rm -f "$work/keys-create.json"
if ! token_shaped keys-new-root || cmp -s "$work/keys-new-root" "$work/keys-old-root" ||
  ! bao_op "$active" lookup < <(feed "$(held keys-new-root)") >"$work/keys-lookup.json" 2>/dev/null ||
  ! jq -e --arg old "$old_accessor" '.data.policies == ["root"] and .data.orphan == true and
    .data.ttl == 0 and .data.accessor != $old' "$work/keys-lookup.json" >/dev/null; then
  drop_new_token
fi

# The new token is revoked again only when the Secret provably still holds the
# old one; otherwise the run cannot tell which token the Secret holds.
stage=store-root-token
if ! { read_secret check && put_secret new new; }; then
  if read_secret check && cmp -s "$work/keys-check-root" "$work/keys-old-root"; then
    drop_new_token
  fi
  changed=$changed,root-token-unconfirmed
  fail
fi

# The old token must be refused afterwards while the new one still works.
stage=revoke-old-token
bao_op "$active" revoke-self < <(feed "$(held keys-old-root)") >/dev/null 2>&1 || fail
changed=unseal-key,keyring,root-token
if bao_op "$active" lookup < <(feed "$(held keys-old-root)") >/dev/null 2>"$work/keys-refusal"; then
  fail
fi
grep -qiE 'permission denied|bad token' "$work/keys-refusal" || fail
bao_op "$active" lookup < <(feed "$(held keys-new-root)") >/dev/null 2>&1 || fail

stage=lock-final
lock || fail

# Every pod must be unsealed and, once the kubelet refreshes the mount, see the
# new key, so a restarted pod unseals itself.
stage=pods
deadline=$((SECONDS + ${OPENBAO_KEYS_MOUNT_WAIT_SECONDS:-300}))
while :; do
  waiting=0
  for pod in "${pods[@]}"; do
    bao_op "$pod" status </dev/null >"$work/keys-status.json" 2>/dev/null || fail
    jq -e '.initialized == true and .sealed == false' "$work/keys-status.json" >/dev/null || fail
    status=0
    bao_op "$pod" mounted < <(feed "$(held keys-new-unseal)") >/dev/null 2>&1 || status=$?
    case $status in
      0) ;;
      1) waiting=1 ;;
      *) fail ;;
    esac
  done
  ((waiting == 0)) && break
  ((SECONDS < deadline)) || fail
  sleep "${OPENBAO_KEYS_POLL_SECONDS:-15}"
done

trap - ERR
printf 'OPENBAO_KEYS=CHANGED term=%s\n' "$term_after"
