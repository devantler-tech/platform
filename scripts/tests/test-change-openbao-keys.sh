#!/usr/bin/env bash
# Offline controls for scripts/change-openbao-keys.sh. A fake kubectl keeps the
# openbao-unseal Secret and runs the script's own in-pod shell against a fake
# bao, which models OpenBao's unseal key, rotation, keyring term and tokens. A
# fake lock script records which pair the Secret held at each lock. Every case
# checks what the run left behind, not only its result line.
set -euo pipefail

root_dir="$(CDPATH='' cd -- "$(dirname -- "${BASH_SOURCE[0]}")/../.." && pwd)"
tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT
fail() {
  printf 'FAIL: %s\n' "$1" >&2
  exit 1
}

# Fixture keys and tokens are assembled from parts, so the source holds no
# key-shaped literal for the repository's secret scanner to flag.
export FAKE_OLD_KEY FAKE_NEW_KEY FAKE_OLD_TOKEN FAKE_NEW_TOKEN
FAKE_OLD_KEY="$(printf '%s%s' 'AbCdEfGhIjKlMnOpQrStUvWxYz' '0123456789+/AbCdE=')"
FAKE_NEW_KEY="$(printf '%s%s' 'ZyXwVuTsRqPoNmLkJiHgFeDcBa' '9876543210+/ZyXwV=')"
FAKE_OLD_TOKEN="$(printf '%s%s' 's.' 'OldRootTokenFixture01')"
FAKE_NEW_TOKEN="$(printf '%s%s' 's.' 'NewRootTokenFixture02')"

export FAKE_DIR="$tmp/fake"
state="$FAKE_DIR/state"
bin="$tmp/bin"
mkdir -p "$FAKE_DIR/pod-bin" "$bin"

repo="$tmp/repo"
mkdir -p "$repo/scripts"
cp "$root_dir/scripts/change-openbao-keys.sh" "$repo/scripts/"
cat >"$repo/scripts/lock-openbao-unseal-key.sh" <<'EOF'
#!/usr/bin/env bash
# Records which pair the Secret holds; the real lock script has its own test.
s=$FAKE_DIR/state
[[ -n ${RECOVERY_R2_ACCESS_KEY_ID:-} && -n ${RECOVERY_R2_SECRET_ACCESS_KEY:-} && -n ${OPENBAO_RECOVERY_AGE_KEY:-} ]] || exit 9
n=$(($(<"$s/locks-count") + 1))
echo "$n" >"$s/locks-count"
if [[ ${FAKE_LOCK_FAIL_AT:-0} == "$n" ]]; then
  echo 'OPENBAO_UNSEAL_LOCK=UNVERIFIED stage=store' >&2
  exit 2
fi
name() {
  case "$(<"$1")" in
    "$FAKE_OLD_KEY" | "$FAKE_OLD_TOKEN") echo old ;;
    "$FAKE_NEW_KEY" | "$FAKE_NEW_TOKEN") echo new ;;
    *) echo other ;;
  esac
}
printf '%s/%s\n' "$(name "$s/secret-unseal")" "$(name "$s/secret-root")" >>"$s/locks"
printf 'OPENBAO_UNSEAL_LOCK=VERIFIED object=openbao-unseal/20261208-1700%02d.age state=stored\n' "$n"
EOF

cat >"$bin/date" <<'EOF'
#!/usr/bin/env bash
[[ $* == "-u +%H%M" ]] || exit 3
printf '%s\n' "${FAKE_TIME:-1200}"
EOF

cat >"$bin/kubectl" <<'EOF'
#!/usr/bin/env bash
set -euo pipefail
s=$FAKE_DIR/state
printf '%s\n' "$*" >>"$FAKE_DIR/argv"
[[ $1 == --context=admin@prod && $2 == -n && $3 == openbao && $4 == --request-timeout=25s ]] || exit 3
shift 4
case "$1 ${2:-}" in
  "get statefulset")
    [[ $* == "get statefulset openbao -o json" ]] || exit 3
    jq -n --argjson ready "${FAKE_READY:-3}" --arg u "${FAKE_UPDATE_REVISION:-rev-1}" \
      '{spec: {replicas: 3}, status: {readyReplicas: $ready, currentRevision: "rev-1", updateRevision: $u}}'
    ;;
  "get jobs")
    [[ $* == "get jobs -o json" ]] || exit 3
    jq -n --argjson a "${FAKE_ACTIVE_JOBS:-0}" '{items: [{status: {succeeded: 1}}, {status: {failed: 1, active: $a}}]}'
    ;;
  "get secret")
    [[ $* == "get secret openbao-unseal -o json" ]] || exit 3
    jq -n --rawfile u "$s/secret-unseal" --rawfile t "$s/secret-root" --arg rv "$(<"$s/rv")" \
      '{apiVersion: "v1", kind: "Secret", metadata: {name: "openbao-unseal", namespace: "openbao",
        resourceVersion: $rv, managedFields: [{}]}, data: {"unseal-key": ($u | @base64), "root-token": ($t | @base64)}}'
    ;;
  "replace -f")
    [[ $# == 3 ]] || exit 3
    n=$(($(<"$s/replaces") + 1))
    echo "$n" >"$s/replaces"
    [[ -z ${FAKE_REPLACE_FAIL_FROM:-} ]] || ((n < FAKE_REPLACE_FAIL_FROM)) || exit 1
    # Optimistic concurrency: only a replace of the version last read applies.
    jq -e --arg rv "$(<"$s/rv")" '.metadata.resourceVersion == $rv and .metadata.name == "openbao-unseal" and
      .metadata.managedFields == null' "$3" >/dev/null || exit 1
    jq -j '.data["unseal-key"] | @base64d' "$3" >"$s/secret-unseal"
    jq -j '.data["root-token"] | @base64d' "$3" >"$s/secret-root"
    echo "$(($(<"$s/rv") + 1))" >"$s/rv"
    ;;
  "exec -i")
    [[ $# == 10 && $4 == -c && $5 == openbao && $6 == -- && $7 == sh && $8 == -ec ]] || exit 3
    # The kubelet's copy of the Secret refreshes after FAKE_MOUNT_LAG mount
    # checks, or never when the test holds it back.
    if [[ ${10} == mounted ]]; then
      echo "$(($(<"$s/mount-reads") + 1))" >"$s/mount-reads"
      if [[ -z ${FAKE_MOUNT_STALE:-} ]] && (($(<"$s/mount-reads") > ${FAKE_MOUNT_LAG:-0})); then
        cp "$s/secret-unseal" "$s/mount/unseal-key"
      fi
    fi
    script=${9//\/openbao\/unseal\//$s/mount/}
    FAKE_POD=$3 PATH="$FAKE_DIR/pod-bin:$PATH" exec sh -ec "$script" "${10}"
    ;;
  *) exit 3 ;;
esac
EOF

cat >"$FAKE_DIR/pod-bin/bao" <<'EOF'
#!/usr/bin/env bash
set -euo pipefail
s=$FAKE_DIR/state
[[ ${BAO_ADDR:-} == http://127.0.0.1:8200 ]] || exit 5
printf '%s %s\n' "$FAKE_POD" "$*" >>"$FAKE_DIR/argv"
failing() { [[ ${FAKE_FAIL_OP:-} == "$1" ]]; }
authorized() {
  [[ -n ${BAO_TOKEN:-} && -f $s/tokens/$BAO_TOKEN ]] && return 0
  if [[ -n ${FAKE_REFUSAL_UNREADABLE:-} ]]; then
    printf 'Error: dial tcp 127.0.0.1:8200: connect: connection refused\n' >&2
  else
    printf 'Error: Code: 403. Errors:\n\n* permission denied\n' >&2
  fi
  exit 2
}
case "$*" in
  "status -format=json")
    sealed=false
    [[ ${FAKE_SEALED:-} != "$FAKE_POD" ]] || sealed=true
    self=false
    [[ $FAKE_POD != "${FAKE_ACTIVE:-openbao-1}" && $FAKE_POD != "${FAKE_ALSO_ACTIVE:-}" ]] || self=true
    jq -n --argjson s "$sealed" --argjson i "$self" '{initialized: true, sealed: $s, is_self: $i, ha_enabled: true}'
    [[ $sealed == false ]] || exit 2
    ;;
  "operator rotate-keys -status -format=json")
    started=false
    [[ ! -f $s/rotation-nonce ]] || started=true
    jq -n --argjson v "$started" '{started: $v}'
    ;;
  "operator generate-root -status -format=json") jq -n --argjson v "${FAKE_ROOT_GENERATION:-false}" '{started: $v}' ;;
  "token lookup -format=json")
    authorized
    jq '{data: .}' "$s/tokens/$BAO_TOKEN"
    ;;
  "read -format=json sys/key-status")
    authorized
    jq -n --argjson t "$(<"$s/term")" '{data: {term: $t}}'
    ;;
  "operator rotate-keys -init -key-shares=1 -key-threshold=1 -verify -format=json")
    [[ ! -f $s/rotation-nonce ]] || exit 2
    ! failing rotate-init || exit 1
    printf 'nonce-0001' >"$s/rotation-nonce"
    jq -n '{nonce: "nonce-0001", started: true, t: 1, n: 1, progress: 0, required: 1, verification_required: true}'
    ;;
  "operator rotate-keys -nonce=nonce-0001 -format=json -")
    key=$(cat)
    [[ -f $s/rotation-nonce && $key == "$(<"$s/active-key")" ]] || exit 2
    ! failing rotate-update || exit 1
    printf 'verify-0001' >"$s/rotation-verify"
    jq -n --arg k "$FAKE_NEW_KEY" '{nonce: "nonce-0001", complete: true, keys_base64: [$k],
      verification_required: true, verification_nonce: "verify-0001"}'
    ;;
  "operator rotate-keys -verify -nonce=verify-0001 -format=json -")
    key=$(cat)
    [[ -f $s/rotation-verify && $key == "$FAKE_NEW_KEY" ]] || exit 2
    ! failing rotate-verify || exit 1
    printf '%s' "$key" >"$s/active-key"
    rm -f "$s/rotation-nonce" "$s/rotation-verify"
    ! failing rotate-verify-lost || exit 1
    jq -n '{nonce: "verify-0001", complete: true}'
    ;;
  "operator rotate-keys -cancel") rm -f "$s/rotation-nonce" "$s/rotation-verify" ;;
  "operator rotate -format=json")
    authorized
    ! failing keyring || exit 1
    [[ -n ${FAKE_TERM_STUCK:-} ]] || echo "$(($(<"$s/term") + 1))" >"$s/term"
    jq -n --argjson t "$(<"$s/term")" '{term: $t}'
    ;;
  "token create -orphan -policy=root -no-default-policy -format=json")
    authorized
    ! failing create-root || exit 1
    jq -n --argjson ttl "${FAKE_CREATE_TTL:-0}" '{policies: ["root"], accessor: "acc-new", orphan: true, ttl: $ttl}' \
      >"$s/tokens/$FAKE_NEW_TOKEN"
    jq -n --arg t "$FAKE_NEW_TOKEN" '{auth: {client_token: $t, policies: ["root"]}}'
    ;;
  "token revoke -self")
    authorized
    ! failing revoke || exit 1
    [[ -n ${FAKE_REVOKE_IGNORED:-} ]] || rm -f "$s/tokens/$BAO_TOKEN"
    ;;
  *) exit 3 ;;
esac
EOF
chmod +x "$repo/scripts/lock-openbao-unseal-key.sh" "$bin/date" "$bin/kubectl" "$FAKE_DIR/pod-bin/bao"

reset_state() {
  rm -rf "$state"
  mkdir -p "$state/tokens" "$state/mount"
  printf '%s' "$FAKE_OLD_KEY" >"$state/active-key"
  printf '%s' "$FAKE_OLD_KEY" >"$state/secret-unseal"
  printf '%s' "$FAKE_OLD_TOKEN" >"$state/secret-root"
  echo 7 >"$state/rv"
  echo 1 >"$state/term"
  echo 0 >"$state/replaces"
  echo 0 >"$state/locks-count"
  echo 0 >"$state/mount-reads"
  printf '%s' "$FAKE_OLD_KEY" >"$state/mount/unseal-key"
  : >"$state/locks"
  : >"$FAKE_DIR/argv"
  jq -n '{policies: ["root"], accessor: "acc-old", orphan: true, ttl: 0}' >"$state/tokens/$FAKE_OLD_TOKEN"
}

# run_case <name> <want exit> <want output> <active key> <Secret pair> <old token valid> <locks> [env...]
#   <Secret pair> and each lock are <unseal>/<token> as old or new; locks are space-separated.
run_case() {
  local name=$1 want=$2 pattern=$3 active=$4 pair=$5 old_valid=$6 locks=$7
  shift 7
  reset_state
  local work="$tmp/work-$name" out="$tmp/out-$name" code=0
  mkdir -p "$work"
  : >"$work/kubeconfig"
  env PATH="$bin:$PATH" KUBECONFIG="$work/kubeconfig" RECOVERY_R2_ACCESS_KEY_ID=id RECOVERY_R2_SECRET_ACCESS_KEY=secret \
    OPENBAO_RECOVERY_AGE_KEY=identity OPENBAO_KEYS_MOUNT_WAIT_SECONDS=0 OPENBAO_KEYS_POLL_SECONDS=0 "$@" \
    bash "$repo/scripts/change-openbao-keys.sh" "$work" >"$out" 2>&1 || code=$?
  [[ $code == "$want" ]] || {
    cat "$out" >&2
    fail "$name: exit $code, want $want"
  }
  if ! (($(wc -l <"$out") == 1)) || ! grep -qxE -- "$pattern" "$out"; then
    cat "$out" >&2
    fail "$name: output is not one line matching $pattern"
  fi
  local value
  for value in "$FAKE_OLD_KEY" "$FAKE_NEW_KEY" "$FAKE_OLD_TOKEN" "$FAKE_NEW_TOKEN"; do
    ! grep -qF -- "$value" "$out" || fail "$name: printed a key or token"
    ! grep -qF -- "$value" "$FAKE_DIR/argv" || fail "$name: passed a key or token as an argument"
  done
  local key unseal root
  key=$([[ $(<"$state/active-key") == "$FAKE_OLD_KEY" ]] && echo old || echo new)
  unseal=$([[ $(<"$state/secret-unseal") == "$FAKE_OLD_KEY" ]] && echo old || echo new)
  root=$([[ $(<"$state/secret-root") == "$FAKE_OLD_TOKEN" ]] && echo old || echo new)
  [[ $key == "$active" ]] || fail "$name: OpenBao uses the $key key, want $active"
  [[ $unseal/$root == "$pair" ]] || fail "$name: the Secret holds $unseal/$root, want $pair"
  [[ $([[ -f $state/tokens/$FAKE_OLD_TOKEN ]] && echo yes || echo no) == "$old_valid" ]] ||
    fail "$name: old token valid is not $old_valid"
  [[ ! -f $state/rotation-nonce ]] || fail "$name: left a rotation open"
  [[ $(paste -sd' ' "$state/locks") == "$locks" ]] || fail "$name: locks $(paste -sd' ' "$state/locks"), want $locks"
  [[ -f $state/tokens/$FAKE_NEW_TOKEN && $root != new ]] && fail "$name: left an unrecorded root token valid"
  return 0
}

changed='OPENBAO_KEYS=CHANGED term=2'
refused() { printf 'OPENBAO_KEYS=UNVERIFIED stage=%s changed=%s' "$1" "${2:-none}"; }

run_case changes-all 0 "$changed" new new/new no 'old/old new/old new/new'
run_case backup-window 2 "$(refused window)" old old/old yes '' FAKE_TIME=0300
run_case window-edge 2 "$(refused window)" old old/old yes '' FAKE_TIME=0545
run_case after-window 0 "$changed" new new/new no 'old/old new/old new/new' FAKE_TIME=0546
run_case not-ready 2 "$(refused preflight)" old old/old yes '' FAKE_READY=2
run_case rolling 2 "$(refused preflight)" old old/old yes '' FAKE_UPDATE_REVISION=rev-2
run_case sealed 2 "$(refused preflight)" old old/old yes '' FAKE_SEALED=openbao-2
run_case two-active 2 "$(refused preflight)" old old/old yes '' FAKE_ALSO_ACTIVE=openbao-0
run_case none-active 2 "$(refused preflight)" old old/old yes '' FAKE_ACTIVE=openbao-9
run_case job-running 2 "$(refused preflight)" old old/old yes '' FAKE_ACTIVE_JOBS=1
run_case root-generation-open 2 "$(refused preflight)" old old/old yes '' FAKE_ROOT_GENERATION=true
run_case first-lock-fails 2 "$(refused lock-before)" old old/old yes '' FAKE_LOCK_FAIL_AT=1
run_case init-fails 2 "$(refused rotate-init)" old old/old yes 'old/old' FAKE_FAIL_OP=rotate-init
run_case update-fails 2 "$(refused rotate-update)" old old/old yes 'old/old' FAKE_FAIL_OP=rotate-update
run_case store-fails 2 "$(refused store-unseal-key)" old old/old yes 'old/old' FAKE_REPLACE_FAIL_FROM=1
run_case verify-fails 2 "$(refused rotate-verify)" old old/old yes 'old/old' FAKE_FAIL_OP=rotate-verify
run_case verify-fails-restore-fails 2 "$(refused rotate-verify secret-unconfirmed)" old new/old yes 'old/old' \
  FAKE_FAIL_OP=rotate-verify FAKE_REPLACE_FAIL_FROM=2
run_case verify-answer-lost 2 "$(refused rotate-verify unseal-key-unconfirmed)" new new/old yes 'old/old' \
  FAKE_FAIL_OP=rotate-verify-lost
run_case second-lock-fails 2 "$(refused lock-new-key unseal-key)" new new/old yes 'old/old' FAKE_LOCK_FAIL_AT=2
run_case keyring-fails 2 "$(refused keyring unseal-key)" new new/old yes 'old/old new/old' FAKE_FAIL_OP=keyring
run_case term-unchanged 2 "$(refused keyring unseal-key)" new new/old yes 'old/old new/old' FAKE_TERM_STUCK=1
run_case create-fails 2 "$(refused create-root unseal-key,keyring)" new new/old yes 'old/old new/old' FAKE_FAIL_OP=create-root
run_case token-expires 2 "$(refused create-root unseal-key,keyring)" new new/old yes 'old/old new/old' FAKE_CREATE_TTL=3600
run_case token-store-fails 2 "$(refused store-root-token unseal-key,keyring)" new new/old yes 'old/old new/old' \
  FAKE_REPLACE_FAIL_FROM=2
run_case revoke-fails 2 "$(refused revoke-old-token unseal-key,keyring)" new new/new yes 'old/old new/old' FAKE_FAIL_OP=revoke
run_case old-token-still-works 2 "$(refused revoke-old-token unseal-key,keyring,root-token)" new new/new yes \
  'old/old new/old' FAKE_REVOKE_IGNORED=1
run_case refusal-unreadable 2 "$(refused revoke-old-token unseal-key,keyring,root-token)" new new/new no \
  'old/old new/old' FAKE_REFUSAL_UNREADABLE=1
run_case final-lock-fails 2 "$(refused lock-final unseal-key,keyring,root-token)" new new/new no 'old/old new/old' \
  FAKE_LOCK_FAIL_AT=3
run_case mount-stale 2 "$(refused pods unseal-key,keyring,root-token)" new new/new no 'old/old new/old new/new' \
  FAKE_MOUNT_STALE=1
run_case mount-refreshes-late 0 "$changed" new new/new no 'old/old new/old new/new' FAKE_MOUNT_LAG=4 \
  OPENBAO_KEYS_MOUNT_WAIT_SECONDS=60

printf 'change-openbao-keys: 30 cases passed\n'
