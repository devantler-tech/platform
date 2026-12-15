#!/usr/bin/env bash
# Offline controls for scripts/change-openbao-keys.sh. A fake kubectl keeps the
# openbao-unseal Secret as the API server does (a replace applies only at the
# version read, and one that changes nothing keeps the version; a write can land
# late) and runs the script's own in-pod shell against a fake bao, which models
# OpenBao's unseal key, rotation with verification, keyring term and tokens, and
# requires a root token and an exact JSON body for every rotation and token call.
# A fake lock script records which pair the Secret held at each lock, and
# whether it was locked as pending. Every case checks what the run left behind,
# not only its result line.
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
export FAKE_OLD_KEY FAKE_NEW_KEY FAKE_PROBE_KEY FAKE_OLD_TOKEN FAKE_NEW_TOKEN FAKE_PREV_TOKEN
FAKE_OLD_KEY="$(printf '%s%s' 'AbCdEfGhIjKlMnOpQrStUvWxYz' '0123456789+/AbCdE=')"
FAKE_NEW_KEY="$(printf '%s%s' 'ZyXwVuTsRqPoNmLkJiHgFeDcBa' '9876543210+/ZyXwV=')"
FAKE_PROBE_KEY="$(printf '%s%s' 'PrObEkEyPrObEkEyPrObEkEyPr' '0011223344+/PrObE=')"
FAKE_OLD_TOKEN="$(printf '%s%s' 's.' 'OldRootTokenFixture01')"
FAKE_NEW_TOKEN="$(printf '%s%s%s' '0f1e2d3c4b5a6978' '8796a5b4c3d2e1f0' '0a1b2c3d4e5f6071')"
# The old token an earlier run left in the Secret to revoke.
FAKE_PREV_TOKEN="$(printf '%s%s' 's.' 'PrevRootTokenFixture1')"

export FAKE_DIR="$tmp/fake"
state="$FAKE_DIR/state"
bin="$tmp/bin"
mkdir -p "$FAKE_DIR/pod-bin" "$bin"

repo="$tmp/repo"
mkdir -p "$repo/scripts"
cp "$root_dir/scripts/change-openbao-keys.sh" "$repo/scripts/"
cat >"$repo/scripts/lock-openbao-unseal-key.sh" <<'EOF'
#!/usr/bin/env bash
# Records which pair the Secret holds, with p: for a pending lock; the real
# lock script has its own test.
s=$FAKE_DIR/state
[[ -n ${RECOVERY_R2_ACCESS_KEY_ID:-} && -n ${RECOVERY_R2_SECRET_ACCESS_KEY:-} && -n ${OPENBAO_RECOVERY_AGE_KEY:-} ]] || exit 9
[[ $# == 1 || ($# == 2 && $2 == pending) ]] || exit 9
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
printf '%s%s/%s\n' "${2:+p:}" "$(name "$s/secret-unseal")" "$(name "$s/secret-root")" >>"$s/locks"
printf 'OPENBAO_UNSEAL_LOCK=VERIFIED object=openbao-unseal/%s20261208-1700%02d.age state=stored\n' "${2:+pending-}" "$n"
EOF

cat >"$bin/date" <<'EOF'
#!/usr/bin/env bash
[[ $* == "-u +%H%M" ]] || exit 3
n=$(($(<"$FAKE_DIR/state/date-calls") + 1))
echo "$n" >"$FAKE_DIR/state/date-calls"
# The second check, before the first change, can find a later time.
if ((n > 1)) && [[ -n ${FAKE_TIME_LATER:-} ]]; then
  printf '%s\n' "$FAKE_TIME_LATER"
else
  printf '%s\n' "${FAKE_TIME:-1200}"
fi
EOF

cat >"$bin/openssl" <<'EOF'
#!/usr/bin/env bash
[[ $* == "rand -hex 24" ]] || exit 3
printf '%s\n' "${FAKE_ID:-$FAKE_NEW_TOKEN}"
EOF

cat >"$bin/kubectl" <<'EOF'
#!/usr/bin/env bash
set -euo pipefail
s=$FAKE_DIR/state
printf '%s\n' "$*" >>"$FAKE_DIR/argv"
[[ $1 == --context=admin@prod && $2 == -n && $3 == openbao && $4 == --request-timeout=25s ]] || exit 3
shift 4
# Applies a replace as the API server does: only a replace of the version last
# read applies, and one that changes nothing keeps that version.
apply() {
  jq -e --arg rv "$(<"$s/rv")" '.metadata.resourceVersion == $rv and .metadata.name == "openbao-unseal" and
    .metadata.managedFields == null' "$1" >/dev/null || return 1
  jq -j '.data["unseal-key"] | @base64d' "$1" >"$s/next-unseal"
  jq -j '.data["root-token"] | @base64d' "$1" >"$s/next-root"
  jq -j '.data["previous-root-token"] // "" | @base64d' "$1" >"$s/next-previous"
  jq -S '.metadata.annotations // {}' "$1" >"$s/next-annotations"
  local part changes=0
  for part in unseal root previous annotations; do
    cmp -s "$s/next-$part" "$s/secret-$part" || changes=1
    mv "$s/next-$part" "$s/secret-$part"
  done
  ((changes == 0)) || echo "$(($(<"$s/rv") + 1))" >"$s/rv"
}
case "$1 ${2:-}" in
  "get statefulset")
    [[ $* == "get statefulset openbao -o json" ]] || exit 3
    # OpenBao updates OnDelete, so after its servers are replaced currentRevision
    # still names the revision they ran before, as on a real cluster.
    jq -n --argjson ready "${FAKE_READY:-3}" --argjson updated "${FAKE_UPDATED:-3}" \
      --argjson observed "${FAKE_OBSERVED_GENERATION:-4}" --arg u "${FAKE_UPDATE_REVISION-rev-2}" \
      '{metadata: {generation: 4}, spec: {replicas: 3, updateStrategy: {type: "OnDelete"}},
        status: {observedGeneration: $observed, readyReplicas: $ready, updatedReplicas: $updated,
          currentRevision: "rev-1", updateRevision: $u}}'
    ;;
  "get jobs")
    [[ $* == "get jobs -o json" ]] || exit 3
    jq -n --argjson a "${FAKE_ACTIVE_JOBS:-0}" '{items: [{status: {succeeded: 1}}, {status: {failed: 1, active: $a}}]}'
    ;;
  "get secret")
    [[ $* == "get secret openbao-unseal -o json" ]] || exit 3
    jq -n --rawfile u "$s/secret-unseal" --rawfile t "$s/secret-root" --rawfile p "$s/secret-previous" \
      --slurpfile a "$s/secret-annotations" --arg rv "$(<"$s/rv")" \
      '{apiVersion: "v1", kind: "Secret", metadata: {name: "openbao-unseal", namespace: "openbao",
        resourceVersion: $rv, annotations: $a[0], managedFields: [{}]},
        data: ({"unseal-key": ($u | @base64), "root-token": ($t | @base64)} +
          (if $p == "" then {} else {"previous-root-token": ($p | @base64)} end))}'
    # A write held in flight lands right after the first read that follows the
    # next write (or, with FAKE_LATE_AFTER=read, right after the next read), if
    # the version it read still holds then.
    if [[ -f $s/late-armed ]]; then
      rm -f "$s/late-armed"
      apply "$s/late.json" || true
      rm -f "$s/late.json"
    fi
    ;;
  "replace -f")
    [[ $# == 3 ]] || exit 3
    n=$(($(<"$s/replaces") + 1))
    echo "$n" >"$s/replaces"
    # The caller sees this write fail, but it is still in flight.
    if [[ ${FAKE_REPLACE_LATE_AT:-0} == "$n" ]]; then
      cp "$3" "$s/late.json"
      [[ ${FAKE_LATE_AFTER:-write} != read ]] || touch "$s/late-armed"
      exit 1
    fi
    [[ ! -f $s/late.json ]] || touch "$s/late-armed"
    # Writes fail from FAKE_REPLACE_FAIL_FROM on, through FAKE_REPLACE_FAIL_UNTIL when set.
    if [[ -n ${FAKE_REPLACE_FAIL_FROM:-} ]] && ((n >= FAKE_REPLACE_FAIL_FROM)) &&
      ((n <= ${FAKE_REPLACE_FAIL_UNTIL:-n})); then exit 1; fi
    [[ ${FAKE_REPLACE_FAIL_AT:-0} != "$n" ]] || exit 1
    apply "$3" || exit 1
    # The write lands, but its answer does not.
    [[ ${FAKE_REPLACE_LOST_AT:-0} != "$n" ]] || exit 1
    ;;
  "exec -i")
    [[ $# == 10 && $4 == -c && $5 == openbao && $6 == -- && $7 == sh && $8 == -ec ]] || exit 3
    # Each pod's kubelet copy of the Secret refreshes after FAKE_MOUNT_LAG of
    # that pod's mount checks (only openbao's named by FAKE_MOUNT_LAG_POD lags
    # when it is set), or never for a pod FAKE_MOUNT_STALE names.
    pod=$3
    if [[ ${10} == mounted ]]; then
      reads=$(($(<"$s/mount-reads-$pod") + 1))
      echo "$reads" >"$s/mount-reads-$pod"
      lag=${FAKE_MOUNT_LAG:-0}
      [[ -z ${FAKE_MOUNT_LAG_POD:-} || $FAKE_MOUNT_LAG_POD == "$pod" ]] || lag=0
      if [[ " ${FAKE_MOUNT_STALE:-} " != *" $pod "* ]] && ((reads > lag)); then
        cp "$s/secret-unseal" "$s/mount-$pod/unseal-key"
      fi
    fi
    # A stop signal arrives while this call runs; the call still completes.
    [[ ${10} != "${FAKE_SIGNAL_AT:-}" ]] || kill -TERM "$PPID"
    script=${9//\/openbao\/unseal\//$s/mount-$pod/}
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
refuse() {
  if [[ -n ${FAKE_REFUSAL_UNREADABLE:-} ]]; then
    printf 'Error: dial tcp 127.0.0.1:8200: connect: connection refused\n' >&2
  else
    printf 'Error: Code: 403. Errors:\n\n* permission denied\n' >&2
  fi
  exit 2
}
authorized() { [[ -n ${BAO_TOKEN:-} && -f $s/tokens/$BAO_TOKEN ]] || refuse; }
root_only() {
  authorized
  jq -e '.policies == ["root"]' "$s/tokens/$BAO_TOKEN" >/dev/null || refuse
}
# The request body on stdin must be exactly one JSON object with these keys.
body() {
  cat >"$s/body"
  jq -se --arg k "$1" 'length == 1 and (.[0] | type == "object" and (keys | join(",")) == $k)' "$s/body" >/dev/null || exit 4
}
field() { jq -jr --arg f "$1" '.[$f]' "$s/body"; }
commit() {
  cp "$s/rot-pending" "$s/active-key"
  rm -f "$s"/rot-*
}
# A verification still in flight commits before the next rotation call.
settle_late() { [[ ! -f $s/rot-late ]] || commit; }
case "$*" in
  "status -format=json")
    if [[ ${FAKE_STATUS_GARBLED:-} == "$FAKE_POD" ]]; then
      printf 'not json\n'
      exit 0
    fi
    sealed=false
    [[ ${FAKE_SEALED:-} != "$FAKE_POD" ]] || sealed=true
    self=false
    [[ $FAKE_POD != "${FAKE_ACTIVE:-openbao-1}" && $FAKE_POD != "${FAKE_ALSO_ACTIVE:-}" ]] || self=true
    jq -n --argjson s "$sealed" --argjson i "$self" '{initialized: true, sealed: $s, is_self: $i, ha_enabled: true}'
    [[ $sealed == false ]] || exit 2
    ;;
  "token lookup -format=json")
    authorized
    jq '{data: .}' "$s/tokens/$BAO_TOKEN"
    ;;
  "read -format=json sys/key-status")
    authorized
    jq -n --argjson t "$(<"$s/term")" '{data: {term: $t}}'
    ;;
  "read -format=json sys/rotate/root/init")
    root_only
    settle_late
    started=false
    [[ ! -f $s/rot-nonce ]] || started=true
    jq -n --argjson v "$started" '{data: {started: $v}}'
    ;;
  "write -format=json sys/rotate/root/init -")
    root_only
    body require_verification,secret_shares,secret_threshold
    jq -e '.secret_shares == 1 and .secret_threshold == 1 and .require_verification == true' "$s/body" >/dev/null || exit 4
    settle_late
    [[ ! -f $s/rot-nonce ]] || exit 2
    n=$(($(<"$s/rotations") + 1))
    echo "$n" >"$s/rotations"
    ! failing rotate-init || exit 1
    [[ -z ${FAKE_PROBE_FAILS:-} ]] || ((n == 1)) || exit 1
    nonce=$(printf 'nonce-%04d' "$n")
    printf '%s' "$nonce" >"$s/rot-nonce"
    echo "$nonce" >>"$s/issued"
    jq -n --arg n "$nonce" '{data: {nonce: $n, started: true, t: 1, n: 1, progress: 0, required: 1,
      verification_required: true}}'
    ;;
  "write -format=json sys/rotate/root/update -")
    root_only
    body key,nonce
    settle_late
    [[ -f $s/rot-nonce && $(field nonce) == "$(<"$s/rot-nonce")" ]] || exit 2
    if [[ $(field key) != "$(<"$s/active-key")" ]]; then
      printf 'Error: failed to recover root key: invalid key\n' >&2
      exit 2
    fi
    ! failing rotate-update || exit 1
    key=$FAKE_PROBE_KEY
    (($(<"$s/rotations") > 1)) || key=$FAKE_NEW_KEY
    printf '%s' "$key" >"$s/rot-pending"
    verify=$(printf 'verify-%04d' "$(<"$s/rotations")")
    printf '%s' "$verify" >"$s/rot-verify"
    echo "$verify" >>"$s/issued"
    jq -n --arg n "$(<"$s/rot-nonce")" --arg k "$key" --arg v "$verify" '{data: {nonce: $n, complete: true,
      keys_base64: [$k], verification_required: true, verification_nonce: $v}}'
    ;;
  "write -format=json sys/rotate/root/verify -")
    root_only
    body key,nonce
    settle_late
    [[ -f $s/rot-verify && $(field nonce) == "$(<"$s/rot-verify")" && $(field key) == "$(<"$s/rot-pending")" ]] || exit 2
    case ${FAKE_FAIL_OP:-} in
      rotate-verify) exit 1 ;;
      rotate-verify-lost)
        commit
        exit 1
        ;;
      rotate-verify-late)
        touch "$s/rot-late"
        exit 1
        ;;
    esac
    commit
    jq -n '{data: {complete: true}}'
    ;;
  "delete sys/rotate/root/init")
    root_only
    [[ -z ${FAKE_CANCEL_FAILS:-} ]] || exit 1
    settle_late
    rm -f "$s"/rot-nonce "$s"/rot-pending "$s"/rot-verify
    printf 'Success! Data deleted (if it existed) at: sys/rotate/root/init\n'
    ;;
  "operator rotate -format=json")
    root_only
    ! failing keyring || exit 1
    [[ -n ${FAKE_TERM_STUCK:-} ]] || echo "$(($(<"$s/term") + 1))" >"$s/term"
    jq -n --argjson t "$(<"$s/term")" '{term: $t}'
    ;;
  "write -format=json auth/token/create-orphan -")
    root_only
    body id,no_default_policy,policies
    jq -e '.policies == ["root"] and .no_default_policy == true and (.id | test("^[^.]{8,}$")) and
      (.id | startswith("s.") | not)' "$s/body" >/dev/null || exit 4
    ! failing create-root || exit 1
    id=$(field id)
    jq -n --argjson ttl "${FAKE_CREATE_TTL:-0}" '{policies: ["root"], accessor: "acc-new", orphan: true, ttl: $ttl}' \
      >"$s/tokens/$id"
    ! failing create-root-lost || exit 1
    jq -n --arg t "$id" '{auth: {client_token: $t, policies: ["root"]}}'
    ;;
  "write auth/token/revoke-orphan -")
    root_only
    body token
    ! failing revoke || exit 1
    [[ -f $s/tokens/$(field token) ]] || exit 2
    [[ -n ${FAKE_REVOKE_IGNORED:-} ]] || rm -f "$s/tokens/$(field token)"
    printf 'Success! Data written to: auth/token/revoke-orphan\n'
    ;;
  "token revoke -self")
    authorized
    [[ -z ${FAKE_REVOKE_SELF_FAILS:-} ]] || exit 1
    rm -f "$s/tokens/$BAO_TOKEN"
    ;;
  *) exit 3 ;;
esac
EOF
chmod +x "$repo/scripts/lock-openbao-unseal-key.sh" "$bin/date" "$bin/openssl" "$bin/kubectl" "$FAKE_DIR/pod-bin/bao"

reset_state() {
  rm -rf "$state"
  mkdir -p "$state/tokens"
  local pod
  for pod in openbao-0 openbao-1 openbao-2; do
    mkdir -p "$state/mount-$pod"
    echo 0 >"$state/mount-reads-$pod"
    printf '%s' "$FAKE_OLD_KEY" >"$state/mount-$pod/unseal-key"
  done
  printf '%s' "$FAKE_OLD_KEY" >"$state/active-key"
  printf '%s' "$FAKE_OLD_KEY" >"$state/secret-unseal"
  printf '%s' "$FAKE_OLD_TOKEN" >"$state/secret-root"
  : >"$state/secret-previous"
  jq -nS '{}' >"$state/secret-annotations"
  echo 0 >"$state/date-calls"
  echo 7 >"$state/rv"
  echo 1 >"$state/term"
  echo 0 >"$state/rotations"
  echo 0 >"$state/replaces"
  echo 0 >"$state/locks-count"
  : >"$state/locks"
  : >"$state/issued"
  : >"$FAKE_DIR/argv"
  jq -n '{policies: ["root"], accessor: "acc-old", orphan: true, ttl: 0}' >"$state/tokens/$FAKE_OLD_TOKEN"
}

# run_case <name> <want exit> <want output> <active key> <Secret pair> <old token valid> <locks> [env...]
#   <Secret pair> and each lock are <unseal>/<token> as old or new, and a pair
#   adds +<token> when the Secret keeps an old token to revoke (prev: the one an
#   earlier run left); a pending lock reads p:<unseal>/<token>; locks are
#   space-separated.
#   FAKE_ROTATION_OPEN=1 among the env starts with someone else's rotation open.
#   FAKE_PREVIOUS=valid|revoked|same starts with an old token an earlier run
#   left in the Secret: one that still works, one already revoked, or the
#   current root token itself.
#   FAKE_MARKED=1 starts with the Secret marked unconfirmed. Every case checks
#   the mark: it must be there after unseal-key-unconfirmed (unless the run
#   says unmarked) or when the case started with it, and nowhere else.
cases=0
label() {
  case "$(<"$1")" in
    "$FAKE_OLD_KEY" | "$FAKE_OLD_TOKEN") echo old ;;
    "$FAKE_NEW_KEY" | "$FAKE_NEW_TOKEN") echo new ;;
    "$FAKE_PREV_TOKEN") echo prev ;;
    *) echo other ;;
  esac
}
run_case() {
  local name=$1 want=$2 pattern=$3 active=$4 pair=$5 old_valid=$6 locks=$7
  shift 7
  cases=$((cases + 1))
  reset_state
  case " $* " in
    *" FAKE_PREVIOUS=valid "*)
      printf '%s' "$FAKE_PREV_TOKEN" >"$state/secret-previous"
      jq -n '{policies: ["root"], accessor: "acc-prev", orphan: true, ttl: 0}' >"$state/tokens/$FAKE_PREV_TOKEN"
      ;;
    *" FAKE_PREVIOUS=revoked "*) printf '%s' "$FAKE_PREV_TOKEN" >"$state/secret-previous" ;;
    *" FAKE_PREVIOUS=same "*) printf '%s' "$FAKE_OLD_TOKEN" >"$state/secret-previous" ;;
  esac
  local marked_before=0
  if [[ " $* " == *" FAKE_MARKED=1 "* ]]; then
    marked_before=1
    jq -nS '{"platform.devantler.tech/openbao-unseal-key": "unconfirmed"}' >"$state/secret-annotations"
  fi
  local open_before=0
  if [[ " $* " == *" FAKE_ROTATION_OPEN=1 "* ]]; then
    open_before=1
    printf 'nonce-other' >"$state/rot-nonce"
  fi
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
  for value in "$FAKE_OLD_KEY" "$FAKE_NEW_KEY" "$FAKE_PROBE_KEY" "$FAKE_OLD_TOKEN" "$FAKE_NEW_TOKEN" "$FAKE_PREV_TOKEN" $(<"$state/issued"); do
    ! grep -qF -- "$value" "$out" || fail "$name: printed a key, token or nonce"
    ! grep -qF -- "$value" "$FAKE_DIR/argv" || fail "$name: passed a key, token or nonce as an argument"
  done
  local key unseal root held
  key=$(label "$state/active-key")
  unseal=$(label "$state/secret-unseal")
  root=$(label "$state/secret-root")
  held=$unseal/$root
  [[ ! -s $state/secret-previous ]] || held=$held+$(label "$state/secret-previous")
  [[ $key == "$active" ]] || fail "$name: OpenBao uses the $key key, want $active"
  [[ $held == "$pair" ]] || fail "$name: the Secret holds $held, want $pair"
  local marked=no want_marked=no
  ! jq -e '.["platform.devantler.tech/openbao-unseal-key"] == "unconfirmed"' "$state/secret-annotations" >/dev/null ||
    marked=yes
  if ((marked_before)) || [[ ($pattern == *unseal-key-unconfirmed* || $pattern == *secret-unconfirmed*) &&
    $pattern != *unmarked* ]]; then
    want_marked=yes
  fi
  [[ $marked == "$want_marked" ]] || fail "$name: the Secret marked unconfirmed is $marked, want $want_marked"
  [[ $([[ -f $state/tokens/$FAKE_OLD_TOKEN ]] && echo yes || echo no) == "$old_valid" ]] ||
    fail "$name: old token valid is not $old_valid"
  if [[ -f $state/rot-nonce ]] && ((open_before == 0)) && [[ $pattern != *rotation-open* ]]; then
    fail "$name: left a rotation open"
  fi
  if ((open_before)) && ! [[ -f $state/rot-nonce && $(<"$state/rot-nonce") == nonce-other ]]; then
    fail "$name: closed or replaced someone else's rotation"
  fi
  [[ $(paste -sd' ' "$state/locks") == "$locks" ]] || fail "$name: locks $(paste -sd' ' "$state/locks"), want $locks"
  # A run that cannot settle whether the Secret holds the new token keeps the
  # token, and says so.
  if [[ -f $state/tokens/$FAKE_NEW_TOKEN && $root != new && $pattern != *stray-token* &&
    $pattern != *root-token-unconfirmed* ]]; then
    fail "$name: left an unrecorded root token valid"
  fi
  return 0
}

changed='OPENBAO_KEYS=CHANGED term=2'
refused() { printf 'OPENBAO_KEYS=UNVERIFIED stage=%s changed=%s' "$1" "${2:-none}"; }
all='old/old p:new/old new/old new/new'
three='old/old p:new/old new/old'
# token_valid <token> <yes|no> <case>: whether OpenBao still takes a token.
token_valid() {
  [[ $([[ -f $state/tokens/$1 ]] && echo yes || echo no) == "$2" ]] || fail "$3: token valid is not $2"
}

run_case changes-all 0 "$changed" new new/new no "$all"
run_case backup-window 2 "$(refused window)" old old/old yes '' FAKE_TIME=0300
run_case margin-start 2 "$(refused window)" old old/old yes '' FAKE_TIME=0100
run_case window-edge 2 "$(refused window)" old old/old yes '' FAKE_TIME=0545
run_case before-margin 0 "$changed" new new/new no "$all" FAKE_TIME=0059
run_case after-window 0 "$changed" new new/new no "$all" FAKE_TIME=0546
run_case margin-reached 2 "$(refused window)" old old/old yes 'old/old' FAKE_TIME=0059 FAKE_TIME_LATER=0100
run_case not-ready 2 "$(refused preflight)" old old/old yes '' FAKE_READY=2
run_case rolling 2 "$(refused preflight)" old old/old yes '' FAKE_UPDATED=2
run_case template-unobserved 2 "$(refused preflight)" old old/old yes '' FAKE_OBSERVED_GENERATION=3
run_case no-update-revision 2 "$(refused preflight)" old old/old yes '' FAKE_UPDATE_REVISION=
run_case sealed 2 "$(refused preflight)" old old/old yes '' FAKE_SEALED=openbao-2
run_case two-active 2 "$(refused preflight)" old old/old yes '' FAKE_ALSO_ACTIVE=openbao-0
run_case none-active 2 "$(refused preflight)" old old/old yes '' FAKE_ACTIVE=openbao-9
run_case job-running 2 "$(refused preflight)" old old/old yes '' FAKE_ACTIVE_JOBS=1
# A garbled answer stops the run with its one line: no jq diagnostic, which can
# quote a value, is printed.
run_case status-garbled 2 "$(refused preflight)" old old/old yes '' FAKE_STATUS_GARBLED=openbao-1
run_case rotation-already-open 2 "$(refused current-keys)" old old/old yes '' FAKE_ROTATION_OPEN=1
run_case marked-unconfirmed 2 "$(refused current-keys)" old old/old yes '' FAKE_MARKED=1
run_case first-lock-fails 2 "$(refused lock-before)" old old/old yes '' FAKE_LOCK_FAIL_AT=1
# An earlier run stored its new token and stopped before the old one was
# revoked: this run revokes that one first.
run_case previous-revoked-first 0 "$changed" new new/new no "$all" FAKE_PREVIOUS=valid
token_valid "$FAKE_PREV_TOKEN" no previous-revoked-first
run_case previous-already-revoked 0 "$changed" new new/new no "$all" FAKE_PREVIOUS=revoked
run_case previous-still-works 2 "$(refused previous-token)" old old/old+prev yes 'old/old' FAKE_PREVIOUS=valid \
  FAKE_FAIL_OP=revoke
token_valid "$FAKE_PREV_TOKEN" yes previous-still-works
run_case previous-is-current 2 "$(refused previous-token)" old old/old+old yes 'old/old' FAKE_PREVIOUS=same
run_case previous-not-forgotten 2 "$(refused previous-token)" old old/old+prev yes 'old/old' FAKE_PREVIOUS=valid \
  FAKE_REPLACE_FAIL_AT=1
token_valid "$FAKE_PREV_TOKEN" no previous-not-forgotten
run_case init-fails 2 "$(refused rotate-init)" old old/old yes 'old/old' FAKE_FAIL_OP=rotate-init
run_case update-fails 2 "$(refused rotate-update)" old old/old yes 'old/old' FAKE_FAIL_OP=rotate-update
run_case cancel-fails 2 "$(refused rotate-update rotation-open)" old old/old yes 'old/old' \
  FAKE_FAIL_OP=rotate-update FAKE_CANCEL_FAILS=1
run_case stopped-while-rotating 2 "$(refused rotate-update)" old old/old yes 'old/old' FAKE_SIGNAL_AT=rotate-update
run_case store-fails 2 "$(refused store-unseal-key)" old old/old yes 'old/old' FAKE_REPLACE_FAIL_AT=1
# Writes 1-4 are the store and the three restores; write 5 is the mark.
run_case store-and-restore-fail 2 "$(refused store-unseal-key secret-unconfirmed)" old old/old yes 'old/old' \
  FAKE_REPLACE_FAIL_FROM=1 FAKE_REPLACE_FAIL_UNTIL=4
run_case store-restore-and-mark-fail 2 "$(refused store-unseal-key secret-unconfirmed,unmarked)" old old/old yes \
  'old/old' FAKE_REPLACE_FAIL_FROM=1
run_case store-answer-lost 2 "$(refused store-unseal-key)" old old/old yes 'old/old' FAKE_REPLACE_LOST_AT=1
run_case store-lands-late 2 "$(refused store-unseal-key)" old old/old yes 'old/old' FAKE_REPLACE_LATE_AT=1
# The late store lands between the restore's read and its write: the write
# meets it and is repeated.
run_case store-lands-before-restore 2 "$(refused store-unseal-key)" old old/old yes 'old/old' \
  FAKE_REPLACE_LATE_AT=1 FAKE_LATE_AFTER=read
run_case pending-lock-fails 2 "$(refused lock-pending)" old old/old yes 'old/old' FAKE_LOCK_FAIL_AT=2
run_case verify-fails 2 "$(refused rotate-verify)" old old/old yes 'old/old p:new/old' FAKE_FAIL_OP=rotate-verify
run_case verify-fails-restore-fails 2 "$(refused rotate-verify secret-unconfirmed)" old new/old yes 'old/old p:new/old' \
  FAKE_FAIL_OP=rotate-verify FAKE_REPLACE_FAIL_FROM=2 FAKE_REPLACE_FAIL_UNTIL=4
run_case verify-fails-restore-and-mark-fail 2 "$(refused rotate-verify secret-unconfirmed,unmarked)" old new/old yes \
  'old/old p:new/old' FAKE_FAIL_OP=rotate-verify FAKE_REPLACE_FAIL_FROM=2
run_case verify-answer-lost 0 "$changed" new new/new no "$all" FAKE_FAIL_OP=rotate-verify-lost
run_case verify-commits-late 0 "$changed" new new/new no "$all" FAKE_FAIL_OP=rotate-verify-late
run_case verify-unknown 2 "$(refused rotate-verify unseal-key-unconfirmed)" old new/old yes 'old/old p:new/old' \
  FAKE_FAIL_OP=rotate-verify FAKE_PROBE_FAILS=1
run_case verify-unknown-unmarked 2 "$(refused rotate-verify unseal-key-unconfirmed,unmarked)" old new/old yes \
  'old/old p:new/old' FAKE_FAIL_OP=rotate-verify FAKE_PROBE_FAILS=1 FAKE_REPLACE_FAIL_FROM=2
run_case stopped-unknown 2 "$(refused rotate-verify unseal-key-unconfirmed)" old new/old yes 'old/old p:new/old' \
  FAKE_SIGNAL_AT=rotate-verify FAKE_FAIL_OP=rotate-verify FAKE_PROBE_FAILS=1
run_case stopped-while-verifying 2 "$(refused rotate-verify unseal-key)" new new/old yes 'old/old p:new/old' \
  FAKE_SIGNAL_AT=rotate-verify
run_case committed-lock-fails 2 "$(refused lock-committed unseal-key)" new new/old yes 'old/old p:new/old' \
  FAKE_LOCK_FAIL_AT=3
run_case keyring-fails 2 "$(refused keyring unseal-key,keyring-unconfirmed)" new new/old yes "$three" FAKE_FAIL_OP=keyring
run_case term-unchanged 2 "$(refused keyring unseal-key,keyring-unconfirmed)" new new/old yes "$three" FAKE_TERM_STUCK=1
run_case bad-token-id 2 "$(refused create-root unseal-key,keyring)" new new/old yes "$three" FAKE_ID=short
run_case create-fails 2 "$(refused create-root unseal-key,keyring)" new new/old yes "$three" FAKE_FAIL_OP=create-root
run_case create-answer-lost 2 "$(refused create-root unseal-key,keyring)" new new/old yes "$three" \
  FAKE_FAIL_OP=create-root-lost
run_case stray-token 2 "$(refused create-root unseal-key,keyring,stray-token)" new new/old yes "$three" \
  FAKE_FAIL_OP=create-root-lost FAKE_REVOKE_SELF_FAILS=1
run_case token-expires 2 "$(refused create-root unseal-key,keyring)" new new/old yes "$three" FAKE_CREATE_TTL=3600
run_case stopped-after-create 2 "$(refused create-root unseal-key,keyring)" new new/old yes "$three" \
  FAKE_SIGNAL_AT=create-root
run_case token-store-fails 2 "$(refused store-root-token unseal-key,keyring)" new new/old yes "$three" \
  FAKE_REPLACE_FAIL_AT=2
token_valid "$FAKE_NEW_TOKEN" no token-store-fails
# Without a write that refuses a late store, the new token stays: dropping it
# could leave the Secret holding a revoked token.
run_case token-store-and-fence-fail 2 "$(refused store-root-token unseal-key,keyring,root-token-unconfirmed)" new \
  new/old yes "$three" FAKE_REPLACE_FAIL_FROM=2
token_valid "$FAKE_NEW_TOKEN" yes token-store-and-fence-fail
run_case token-store-answer-lost 2 "$(refused store-root-token unseal-key,keyring,root-token)" new new/new+old yes \
  "$three" FAKE_REPLACE_LOST_AT=2
token_valid "$FAKE_NEW_TOKEN" yes token-store-answer-lost
run_case token-store-lands-late 2 "$(refused store-root-token unseal-key,keyring)" new new/old yes "$three" \
  FAKE_REPLACE_LATE_AT=2
token_valid "$FAKE_NEW_TOKEN" no token-store-lands-late
run_case token-store-lands-before-fence 2 "$(refused store-root-token unseal-key,keyring,root-token)" new new/new+old \
  yes "$three" FAKE_REPLACE_LATE_AT=2 FAKE_LATE_AFTER=read
token_valid "$FAKE_NEW_TOKEN" yes token-store-lands-before-fence
run_case final-lock-fails 2 "$(refused lock-final unseal-key,keyring,root-token)" new new/new+old yes "$three" \
  FAKE_LOCK_FAIL_AT=4
token_valid "$FAKE_NEW_TOKEN" yes final-lock-fails
run_case revoke-fails 2 "$(refused revoke-old-token unseal-key,keyring,root-token)" new new/new+old yes "$all" \
  FAKE_FAIL_OP=revoke
run_case old-token-still-works 2 "$(refused revoke-old-token unseal-key,keyring,root-token)" new new/new+old yes \
  "$all" FAKE_REVOKE_IGNORED=1
run_case refusal-unreadable 2 "$(refused revoke-old-token unseal-key,keyring,root-token)" new new/new+old no \
  "$all" FAKE_REFUSAL_UNREADABLE=1
run_case forget-fails 2 "$(refused forget-old-token unseal-key,keyring,root-token)" new new/new+old no "$all" \
  FAKE_REPLACE_FAIL_AT=3
run_case mount-stale 2 "$(refused pods unseal-key,keyring,root-token)" new new/new no "$all" \
  FAKE_MOUNT_STALE='openbao-0 openbao-1 openbao-2'
run_case one-mount-stale 2 "$(refused pods unseal-key,keyring,root-token)" new new/new no "$all" \
  FAKE_MOUNT_STALE=openbao-2
run_case mount-refreshes-late 0 "$changed" new new/new no "$all" FAKE_MOUNT_LAG=4 OPENBAO_KEYS_MOUNT_WAIT_SECONDS=60
run_case one-mount-refreshes-late 0 "$changed" new new/new no "$all" FAKE_MOUNT_LAG=4 FAKE_MOUNT_LAG_POD=openbao-2 \
  OPENBAO_KEYS_MOUNT_WAIT_SECONDS=60

printf 'change-openbao-keys: %d cases passed\n' "$cases"
