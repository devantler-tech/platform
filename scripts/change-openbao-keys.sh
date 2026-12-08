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
#  2. A rotation with verification returns the new unseal key without using it.
#     The key is stored in the openbao-unseal Secret and locked before OpenBao
#     is told to use it, so both keys have a locked copy while it changes.
#  3. Verifying the new key commits it. When that answer is unclear, the run
#     cancels whatever is open and asks OpenBao which key is current, by
#     starting and cancelling a rotation with each key; it never guesses.
#  4. The keyring term is rotated; a new orphan root token with an id this run
#     chose is created, stored and proven; the old token is revoked without its
#     children and must then be refused; the pair is locked a final time; every
#     pod must be unsealed and see the new key.
# Before the new key is in use, a failure or a stop signal cancels the rotation
# and puts the old pair back, including its locked copy.
#
# Usage: change-openbao-keys.sh <work dir>
#   The work dir is a private tmpfs directory the caller removes. It reads the
#   same inputs as lock-openbao-unseal-key.sh, which it runs three times.
# Prints one result line and never a key, token or nonce:
#   OPENBAO_KEYS=CHANGED term=<keyring term>
#   OPENBAO_KEYS=UNVERIFIED stage=<stage> changed=<what changed so far>, exit 2
set +x
set -Eeuo pipefail
umask 077
stage=input
changed=none
# What a stop must undo: plain (nothing), rotating (before verification),
# verifying (the verification's answer is not known yet), token (a new root
# token may exist that the Secret does not hold).
phase=plain
# A trap runs inside the redirections of the call it interrupted, so the
# result line goes to a saved copy of stderr.
exec 9>&2
fail() {
  trap - ERR
  printf 'OPENBAO_KEYS=UNVERIFIED stage=%s changed=%s\n' "$stage" "$changed" >&9
  exit 2
}
stop() {
  trap '' INT TERM HUP
  trap - ERR
  set +e
  case $phase in
    rotating) undo ;;
    verifying) settle && changed=unseal-key ;;
    token)
      if holds new old; then
        drop_new_token
      else
        changed=$changed,root-token-unconfirmed
      fi
      ;;
  esac
  fail
}
trap stop ERR
trap stop INT TERM HUP

root=$(CDPATH='' cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd)
work=${1:-}
[[ $# == 1 && -d $work && ! -L $work && ${KUBECONFIG:-} == "$work/kubeconfig" && -f $KUBECONFIG ]] || stop
for tool in kubectl jq base64 cmp date openssl; do command -v "$tool" >/dev/null 2>&1 || stop; done

# Never during the nightly backup and snapshot window.
stage=window
now=$(date -u +%H%M)
[[ $now =~ ^[0-9]{4}$ ]] || stop
((10#$now < 130 || 10#$now > 545)) || stop

k() { kubectl --context=admin@prod -n openbao --request-timeout=25s "$@"; }
# Each OpenBao call is one fixed operation, named by $0 of the pod's shell.
# Keys, tokens and nonces arrive on stdin only, never as arguments: the first
# line is the token (or, for mounted, the key), and a JSON request body follows.
# shellcheck disable=SC2016 # Expanded by the pod's shell.
ops='export BAO_ADDR=http://127.0.0.1:8200
unset BAO_TOKEN
if test "$0" = status; then
  bao status -format=json || test "$?" = 2
  exit
fi
IFS= read -r line || exit 65
if test "$0" = mounted; then
  printf "%s" "$line" | cmp -s - /openbao/unseal/unseal-key
  exit
fi
BAO_TOKEN=$line
export BAO_TOKEN
case "$0" in
  lookup) bao token lookup -format=json ;;
  key-status) bao read -format=json sys/key-status ;;
  rotation-status) bao read -format=json sys/rotate/root/init ;;
  rotate-init) bao write -format=json sys/rotate/root/init - ;;
  rotate-update) bao write -format=json sys/rotate/root/update - ;;
  rotate-verify) bao write -format=json sys/rotate/root/verify - ;;
  rotate-cancel) bao delete sys/rotate/root/init ;;
  keyring) bao operator rotate -format=json ;;
  create-root) bao write -format=json auth/token/create-orphan - ;;
  revoke-orphan) bao write auth/token/revoke-orphan - ;;
  revoke-self) bao token revoke -self ;;
  *) exit 64 ;;
esac'
bao_op() { k exec -i "$1" -c openbao -- sh -ec "$ops" "$2"; }
held() { printf '%s' "$(<"$work/$1")"; }
# The stdin of one call: the named work file as the first line, then a JSON
# body when jq arguments follow. It runs in a process substitution, so it
# clears the error trap: a failure there leaves the call short of input, and
# the caller sees the call fail.
send() {
  trap - ERR
  printf '%s\n' "$(held "$1")"
  shift
  (($# == 0)) || jq -cn "$@"
}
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
# nonce_shaped <jq path> <response> <work file>: keeps a nonce from a response.
nonce_shaped() {
  jq -jer "$1"' | select(type == "string" and test("^[A-Za-z0-9-]{8,64}$"))' "$2" >"$work/$3" 2>/dev/null
}

# The cluster must be settled: every replica ready on one revision, unsealed,
# exactly one active and no Job running.
stage=preflight
k get statefulset openbao -o json >"$work/keys-sts.json" 2>/dev/null || stop
jq -er 'select(.spec.replicas >= 1 and .status.readyReplicas == .spec.replicas and
  .status.currentRevision == .status.updateRevision) | .spec.replicas' "$work/keys-sts.json" >"$work/keys-replicas" || stop
replicas=$(<"$work/keys-replicas")
pods=()
active=
for ((i = 0; i < replicas; i++)); do
  pods+=("openbao-$i")
  bao_op "openbao-$i" status </dev/null >"$work/keys-status.json" 2>/dev/null || stop
  jq -e '.initialized == true and .sealed == false' "$work/keys-status.json" >/dev/null || stop
  if jq -e '.is_self == true' "$work/keys-status.json" >/dev/null; then
    [[ -z $active ]] || stop
    active=openbao-$i
  fi
done
[[ -n $active ]] || stop
k get jobs -o json >"$work/keys-jobs.json" 2>/dev/null || stop
jq -e '.items | type == "array" and all(.[]; (.status.active // 0) == 0)' "$work/keys-jobs.json" >/dev/null || stop

# Reads the Secret into keys-secret.json, and the pair into keys-<prefix>-unseal
# and keys-<prefix>-root.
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
# Whether the Secret now holds the <unseal> key and the <root> token.
holds() {
  read_secret check && cmp -s "$work/keys-check-unseal" "$work/keys-$1-unseal" &&
    cmp -s "$work/keys-check-root" "$work/keys-$2-root"
}
# Replaces the Secret last read with the given pair at its resourceVersion,
# then reads it back and requires exactly that pair.
put_secret() {
  jq --rawfile u "$work/keys-$1-unseal" --rawfile t "$work/keys-$2-root" \
    '.data["unseal-key"] = ($u | @base64) | .data["root-token"] = ($t | @base64) | del(.metadata.managedFields)' \
    "$work/keys-secret.json" >"$work/keys-put.json" || return 1
  k replace -f "$work/keys-put.json" >/dev/null 2>&1 || return 1
  holds "$1" "$2"
}
lock() {
  bash "$root/scripts/lock-openbao-unseal-key.sh" "$work" >"$work/keys-lock.out" 2>&1 || return 1
  grep -qE '^OPENBAO_UNSEAL_LOCK=VERIFIED object=openbao-unseal/[0-9]{8}-[0-9]{6}\.age state=(stored|unchanged)$' "$work/keys-lock.out"
}
term() {
  bao_op "$active" key-status < <(send keys-old-root) >"$work/keys-term.json" 2>/dev/null || return 1
  jq -er '.data.term | select(type == "number" and . >= 1)' "$work/keys-term.json" >"$work/keys-$1-term" || return 1
}
# OpenBao must then refuse the token, with an answer that says so.
refused() {
  if bao_op "$active" lookup < <(send "$1") >/dev/null 2>"$work/keys-refusal"; then
    return 1
  fi
  grep -qiE 'permission denied|bad token' "$work/keys-refusal"
}

stage=current-keys
read_secret old || stop
bao_op "$active" lookup < <(send keys-old-root) >"$work/keys-lookup.json" 2>/dev/null || stop
jq -e '.data.policies == ["root"]' "$work/keys-lookup.json" >/dev/null || stop
jq -er '.data.accessor | select(type == "string" and length > 0)' "$work/keys-lookup.json" >"$work/keys-old-accessor" || stop
term before || stop

# Rotations are started, read and cancelled with the old token, which stays
# valid until the new one is stored.
rotation_idle() {
  bao_op "$active" rotation-status < <(send keys-old-root) >"$work/keys-rotation.json" 2>/dev/null || return 1
  jq -e '(.data // .) | .started == false' "$work/keys-rotation.json" >/dev/null
}
close_rotation() {
  bao_op "$active" rotate-cancel < <(send keys-old-root) >/dev/null 2>&1 || true
  rotation_idle
}
init_body='{secret_shares: 1, secret_threshold: 1, require_verification: true}'
share_body="{key: \$key, nonce: \$nonce}"
rotation_idle || stop

stage=lock-before
lock || stop

# Undoes a rotation that has not been verified: cancels it and puts the old
# pair back in the Secret and, when the new key may have been locked, in the
# newest locked copy as well.
stored_new=0
locked_new=0
undo() {
  local left=()
  close_rotation || left+=(rotation-open)
  if ((stored_new)) && ! holds old old && ! { read_secret check && put_secret old old; }; then
    left+=(secret-unconfirmed)
  elif ((locked_new)) && ! lock; then
    left+=(lock-unconfirmed)
  fi
  changed=$(
    IFS=,
    printf '%s' "${left[*]:-none}"
  )
}
# Whether OpenBao takes the candidate key: a rotation started and given the
# key, then cancelled, changes nothing. 0 it does, 1 it does not or no answer.
probe() {
  close_rotation || return 1
  bao_op "$active" rotate-init < <(send keys-old-root "$init_body") >"$work/keys-probe.json" 2>/dev/null || return 1
  if nonce_shaped '(.data // .) | select(.started == true) | .nonce' "$work/keys-probe.json" keys-probe-nonce &&
    bao_op "$active" rotate-update < <(send keys-old-root --rawfile key "$work/$1" \
      --rawfile nonce "$work/keys-probe-nonce" "$share_body") 2>/dev/null |
    jq -e '(.data // .) | .complete == true' >/dev/null 2>&1; then
    close_rotation
    return
  fi
  close_rotation || true
  return 1
}
# After a verification without a clear answer: 0 when the new key is in use.
# When the old one still is, the rotation is undone; when neither answers, the
# Secret keeps the new key and both keys keep their locked copies.
settle() {
  probe keys-new-unseal && return 0
  if probe keys-old-unseal; then
    undo
  else
    changed=unseal-key-unconfirmed
    close_rotation || changed=$changed,rotation-open
  fi
  return 1
}

stage=rotate-init
phase=rotating
bao_op "$active" rotate-init < <(send keys-old-root "$init_body") >"$work/keys-init.json" 2>/dev/null || stop
jq -e '(.data // .) | .started == true and .verification_required == true and .t == 1 and .n == 1' \
  "$work/keys-init.json" >/dev/null || stop
nonce_shaped '(.data // .).nonce' "$work/keys-init.json" keys-nonce || stop

stage=rotate-update
bao_op "$active" rotate-update < <(send keys-old-root --rawfile key "$work/keys-old-unseal" \
  --rawfile nonce "$work/keys-nonce" "$share_body") >"$work/keys-update.json" 2>/dev/null || stop
jq -je '(.data // .) | select(.complete == true and .verification_required == true and (.keys_base64 | length) == 1) |
  .keys_base64[0]' "$work/keys-update.json" >"$work/keys-new-unseal" 2>/dev/null || stop
nonce_shaped '(.data // .).verification_nonce' "$work/keys-update.json" keys-verification || stop
rm -f "$work/keys-update.json"
unseal_shaped keys-new-unseal || stop
! cmp -s "$work/keys-new-unseal" "$work/keys-old-unseal" || stop

stage=store-unseal-key
stored_new=1
put_secret new old || stop

stage=lock-pending
locked_new=1
lock || stop

stage=rotate-verify
phase=verifying
if ! { bao_op "$active" rotate-verify < <(send keys-old-root --rawfile key "$work/keys-new-unseal" \
  --rawfile nonce "$work/keys-verification" "$share_body") >"$work/keys-verify.json" 2>/dev/null &&
  jq -e '(.data // .) | .complete == true' "$work/keys-verify.json" >/dev/null && rotation_idle; }; then
  settle || {
    phase=plain
    stop
  }
fi
phase=plain
changed=unseal-key

stage=keyring
bao_op "$active" keyring < <(send keys-old-root) >/dev/null 2>&1 || stop
term after || stop
(($(<"$work/keys-after-term") > $(<"$work/keys-before-term"))) || stop
changed=unseal-key,keyring

# A root token this run made but cannot store must not stay valid. Revoking it
# with itself works whether or not OpenBao answered the create, because the
# run chose its id; OpenBao must then refuse it.
drop_new_token() {
  bao_op "$active" revoke-self < <(send keys-new-root) >/dev/null 2>&1 || true
  refused keys-new-root || changed=$changed,stray-token
}

stage=create-root
openssl rand -hex 24 | tr -d '\n' >"$work/keys-new-root" || stop
[[ $(held keys-new-root) =~ ^[0-9a-f]{48}$ ]] || stop
phase=token
bao_op "$active" create-root < <(send keys-old-root --rawfile id "$work/keys-new-root" \
  "{id: \$id, policies: [\"root\"], no_default_policy: true}") >"$work/keys-create.json" 2>/dev/null || stop
jq -e --rawfile id "$work/keys-new-root" '.auth.client_token == $id' "$work/keys-create.json" >/dev/null || stop
rm -f "$work/keys-create.json"
bao_op "$active" lookup < <(send keys-new-root) >"$work/keys-lookup.json" 2>/dev/null || stop
jq -e --rawfile old "$work/keys-old-accessor" '.data.policies == ["root"] and .data.orphan == true and
  .data.ttl == 0 and .data.accessor != $old' "$work/keys-lookup.json" >/dev/null || stop

stage=store-root-token
read_secret check || stop
put_secret new new || stop
phase=plain
changed=unseal-key,keyring,root-token

# The old token is revoked without its children, so tokens it once created keep
# working. It must be refused afterwards while the new one still works.
stage=revoke-old-token
bao_op "$active" revoke-orphan < <(send keys-new-root --rawfile token "$work/keys-old-root" \
  "{token: \$token}") >/dev/null 2>&1 || stop
refused keys-old-root || stop
bao_op "$active" lookup < <(send keys-new-root) >/dev/null 2>&1 || stop

stage=lock-final
lock || stop

# Every pod must be unsealed and, once the kubelet refreshes the mount, see the
# new key, so a restarted pod unseals itself.
stage=pods
deadline=$((SECONDS + ${OPENBAO_KEYS_MOUNT_WAIT_SECONDS:-300}))
while :; do
  waiting=0
  for pod in "${pods[@]}"; do
    bao_op "$pod" status </dev/null >"$work/keys-status.json" 2>/dev/null || stop
    jq -e '.initialized == true and .sealed == false' "$work/keys-status.json" >/dev/null || stop
    status=0
    bao_op "$pod" mounted < <(send keys-new-unseal) >/dev/null 2>&1 || status=$?
    case $status in
      0) ;;
      1) waiting=1 ;;
      *) stop ;;
    esac
  done
  ((waiting == 0)) && break
  ((SECONDS < deadline)) || stop
  sleep "${OPENBAO_KEYS_POLL_SECONDS:-15}"
done

trap - ERR INT TERM HUP
printf 'OPENBAO_KEYS=CHANGED term=%s\n' "$(<"$work/keys-after-term")"
