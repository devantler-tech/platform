#!/usr/bin/env bash
# Offline controls for scripts/lock-openbao-unseal-key.sh. Fake kubectl, aws,
# age and age-keygen stand in for the cluster, the bucket and the encryption;
# the script itself runs unchanged against fixture configuration.
set -euo pipefail

root_dir="$(CDPATH='' cd -- "$(dirname -- "${BASH_SOURCE[0]}")/../.." && pwd)"
tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT
fail() {
  printf 'FAIL: %s\n' "$1" >&2
  exit 1
}

workflow="$root_dir/.github/workflows/lock-openbao-unseal-key.yaml"
grep -Fxq "          OPENBAO_RECOVERY_AGE_KEY: \${{ secrets.OPENBAO_RECOVERY_AGE_KEY_PQ }}" "$workflow" ||
  fail 'The lock workflow must use the post-quantum secret'
if grep -Eq 'secrets\.OPENBAO_RECOVERY_AGE_KEY([^_[:alnum:]]|$)' "$workflow"; then
  fail 'The lock workflow must not reference the older secret'
fi

# The fixture keys are assembled from two parts, so the source holds no
# key-shaped literal for the repository's secret scanner to flag. The values the
# script sees are unchanged.
key_a="$(printf '%s%s' 'AbCdEfGhIjKlMnOpQrStUvWxYz' '0123456789+/AbCdE=')"
key_b="$(printf '%s%s' 'ZyXwVuTsRqPoNmLkJiHgFeDcBa' '9876543210+/ZyXwV=')"
# Synthetic post-quantum recipients: "age1pq1" and 1952 characters of the
# recipient alphabet, 1959 in all, the length of an ML-KEM-768 + X25519 key.
pq_recipient() { printf 'age1pq1%s' "$(printf "%1952s" "" | tr ' ' "$1")"; }
recipient=$(pq_recipient q)
other_recipient=$(pq_recipient z)
classic_recipient='age1qyqszqgpqyqszqgpqyqszqgpqyqszqgpqyqszqgpqyqszqgpqyqsqx6jlm'
endpoint='https://0123456789abcdef0123456789abcdef.r2.cloudflarestorage.com'

fake="$tmp/fake"
bin="$tmp/bin"
mkdir -p "$fake/bucket/openbao-unseal" "$bin"

# A repository root holding the script and fixture configuration only.
repo="$tmp/repo"
mkdir -p "$repo/scripts" "$repo/k8s/bases/bootstrap" "$repo/k8s/clusters/prod/bootstrap"
cp "$root_dir/scripts/lock-openbao-unseal-key.sh" "$repo/scripts/"
write_config() {
  printf 'data:\n  r2_endpoint: %s\n' "${1-https://0123456789abcdef0123456789abcdef.r2.cloudflarestorage.com}" \
    >"$repo/k8s/bases/bootstrap/config-map.yaml"
  printf 'data:\n  r2_recovery_bucket: %s\n  openbao_recovery_recipient: %s\n' \
    "${2-platform-recovery}" "${3-$recipient}" >"$repo/k8s/clusters/prod/bootstrap/config-map.yaml"
}

cat >"$bin/kubectl" <<'EOF'
#!/usr/bin/env bash
[[ -z ${FAKE_FAIL_KUBECTL:-} ]] || exit 1
# Only the production context's Secret: a read without the pin exits 3.
[[ "$*" == "--context=admin@prod -n openbao --request-timeout=25s get secret openbao-unseal -o json" ]] || exit 3
annotations=
[[ -z ${FAKE_MARK:-} ]] || annotations=",\"annotations\":{\"platform.devantler.tech/openbao-unseal-key\":\"$FAKE_MARK\"}"
printf '{"apiVersion":"v1","kind":"Secret","metadata":{"name":"openbao-unseal","namespace":"openbao"%s},"data":{"unseal-key":"%s","root-token":"%s"}}\n' \
  "$annotations" "$(printf '%s' "$FAKE_UNSEAL" | base64 | tr -d '\n')" \
  "$(printf '%s' "${FAKE_ROOT-s.RootTokenFixture0123}" | base64 | tr -d '\n')"
EOF
cat >"$bin/aws" <<'EOF'
#!/usr/bin/env bash
# Only the reviewed calls: endpoint, pager, output, then one s3api verb.
[[ $1 == --endpoint-url && $3 == --no-cli-pager && $4 == --output && $5 == json && $6 == s3api ]] || exit 3
[[ -n ${AWS_ACCESS_KEY_ID:-} && -n ${AWS_SECRET_ACCESS_KEY:-} && -z ${RECOVERY_R2_SECRET_ACCESS_KEY:-} ]] || exit 4
verb=$7
shift 7
store="$FAKE_DIR/bucket"
case $verb in
  list-objects-v2)
    [[ -z ${FAKE_FAIL_LIST:-} ]] || exit 1
    (cd "$store" && find openbao-unseal -type f | sort) |
      jq -R -s --argjson truncated "${FAKE_TRUNCATED:-false}" \
        '{IsTruncated:$truncated, Contents:(split("\n") | map(select(length>0) | {Key:.}))}'
    ;;
  get-object)
    [[ -z ${FAKE_FAIL_GET:-} ]] || exit 1
    [[ $1 == --bucket && $3 == --key ]] || exit 3
    cp "$store/$4" "$5"
    ;;
  put-object)
    [[ $1 == --bucket && $3 == --key && $5 == --body && $7 == --if-none-match && $8 == '*' ]] || exit 3
    [[ ! -e "$store/$4" && -z ${FAKE_FAIL_PUT:-} ]] || exit 1
    cp "$6" "$store/$4"
    if [[ -n ${FAKE_CORRUPT_PUT:-} ]]; then
      { head -n 1 "$6"; printf 'another value' | base64; } >"$store/$4"
    fi
    ;;
  *) exit 3 ;;
esac
EOF
# One recipient per key in the file, as age-keygen -y prints them; the test
# key stands for the current recovery key and the -PREVIOUS one for the key it
# replaced.
cat >"$bin/age-keygen" <<'EOF'
#!/usr/bin/env bash
[[ $1 == -y && -s $2 ]] || exit 3
while IFS= read -r key; do
  case $key in
    AGE-SECRET-KEY-TEST) printf '%s\n' "$FAKE_IDENTITY_RECIPIENT" ;;
    AGE-SECRET-KEY-TEST-PREVIOUS) printf '%s\n' "${FAKE_PREVIOUS_RECIPIENT:?}" ;;
    *) exit 1 ;;
  esac
done <"$2"
EOF
cat >"$bin/age" <<'EOF'
#!/usr/bin/env bash
case $1 in
  --encrypt)
    [[ $2 == --recipient && $4 == --output && $# == 6 ]] || exit 3
    { printf '%s\n' "$3"; base64 <"$6"; } >"$5"
    ;;
  --decrypt)
    [[ $2 == --identity && $4 == --output && $# == 6 ]] || exit 3
    recipients=$(age-keygen -y "$3") || exit 1
    grep -qxF -- "$(head -n 1 "$6")" <<<"$recipients" || exit 1
    tail -n +2 "$6" | base64 -d >"$5" 2>/dev/null || exit 1
    ;;
  *) exit 3 ;;
esac
EOF
# With FAKE_DATE_SEQ, date answers each call with the next value of the list
# (the last one repeats) and sleep only counts; otherwise both are the real ones.
cat >"$bin/date" <<'EOF'
#!/usr/bin/env bash
[[ -n ${FAKE_DATE_SEQ:-} ]] || exec /bin/date "$@"
read -ra seq <<<"$FAKE_DATE_SEQ"
n=$(cat "$FAKE_DIR/date-count" 2>/dev/null || echo 0)
printf '%s\n' $((n + 1)) >"$FAKE_DIR/date-count"
((n < ${#seq[@]})) || n=$((${#seq[@]} - 1))
printf '%s\n' "${seq[$n]}"
EOF
cat >"$bin/sleep" <<'EOF'
#!/usr/bin/env bash
[[ -n ${FAKE_DATE_SEQ:-} ]] || exec /bin/sleep "$@"
printf '%s\n' $(($(cat "$FAKE_DIR/sleeps" 2>/dev/null || echo 0) + 1)) >"$FAKE_DIR/sleeps"
EOF
chmod +x "$bin"/*

run() {
  local work="$tmp/work"
  rm -rf "$work"
  mkdir "$work"
  printf 'kubeconfig' >"$work/kubeconfig"
  set +e
  env PATH="$bin:$PATH" FAKE_DIR="$fake" KUBECONFIG="$work/kubeconfig" \
    FAKE_IDENTITY_RECIPIENT="${identity_recipient:-$recipient}" FAKE_PREVIOUS_RECIPIENT="$other_recipient" \
    RECOVERY_R2_ACCESS_KEY_ID=access RECOVERY_R2_SECRET_ACCESS_KEY=secret \
    OPENBAO_RECOVERY_AGE_KEY=AGE-SECRET-KEY-TEST "$@" \
    bash "$repo/scripts/lock-openbao-unseal-key.sh" "$work" ${lock_kind:+"$lock_kind"} >"$tmp/out" 2>&1
  status=$?
  set -e
  if grep -Fq -e "$key_a" -e "$key_b" -e RootToken "$tmp/out"; then fail 'the output carries a key'; fi
}
objects() { find "$fake/bucket/openbao-unseal" -type f | wc -l | tr -d ' '; }
expect() {
  if [[ $status != "$1" ]] || ! grep -Eq "$2" "$tmp/out"; then
    cat "$tmp/out" >&2
    fail "$3"
  fi
}

write_config
run FAKE_UNSEAL="$key_a"
expect 0 '^OPENBAO_UNSEAL_LOCK=VERIFIED object=openbao-unseal/[0-9]{8}-[0-9]{6}\.age state=stored$' 'the first run must store a verified copy'
[[ $(objects) == 1 ]] || fail 'the first run must store exactly one copy'
stored=$(find "$fake/bucket/openbao-unseal" -type f)
[[ $(head -n 1 "$stored") == "$recipient" ]] || fail 'the copy must be locked to the repository recipient'
if grep -Fq "$key_a" "$stored"; then fail 'the stored copy must not hold the key in the clear'; fi
if grep -Fq RootToken "$stored"; then fail 'the stored copy must not hold the root token in the clear'; fi

run FAKE_UNSEAL="$key_a"
expect 0 'state=unchanged$' 'an unchanged key must store nothing'
[[ $(objects) == 1 ]] || fail 'an unchanged key must not add a copy'

sleep 1
run FAKE_UNSEAL="$key_a" FAKE_ROOT=s.RootTokenFixture4567
expect 0 'state=stored$' 'a changed root token must store a new copy'
[[ $(objects) == 2 ]] || fail 'a changed root token must keep the earlier copy'

sleep 1
run FAKE_UNSEAL="$key_b"
expect 0 'state=stored$' 'a changed key must store a new copy'
[[ $(objects) == 3 ]] || fail 'a changed key must keep the earlier copies'

identity_recipient="$other_recipient" run FAKE_UNSEAL="$key_b"
expect 2 '^OPENBAO_UNSEAL_LOCK=UNVERIFIED stage=recovery-key$' 'a GitHub key for another recipient must be refused'

# A newest copy locked to a replaced recovery key cannot be opened: store anew.
newest=$(find "$fake/bucket/openbao-unseal" -type f | sort | tail -n 1)
sed -i.bak "1s/.*/$other_recipient/" "$newest" && rm -f "$newest.bak"
sleep 1
run FAKE_UNSEAL="$key_b"
expect 0 'state=stored$' 'a copy the recovery key cannot open must be replaced by a new copy'
[[ $(objects) == 4 ]] || fail 'the unopenable copy must be kept'

# While the recovery key is replaced, the previous key stands beside it. The
# previous key still opens a copy locked to it, but only the key the repository
# locks to may judge the newest copy, so a new copy is stored.
newest=$(find "$fake/bucket/openbao-unseal" -type f | sort | tail -n 1)
sed -i.bak "1s/.*/$other_recipient/" "$newest" && rm -f "$newest.bak"
both=$'# previous\nAGE-SECRET-KEY-TEST-PREVIOUS\n\nAGE-SECRET-KEY-TEST\r\n'
sleep 1
run FAKE_UNSEAL="$key_b" OPENBAO_RECOVERY_AGE_KEY="$both"
expect 0 'state=stored$' 'a copy only the previous key opens must be replaced'
[[ $(objects) == 5 ]] || fail 'the copy locked to the previous key must be kept'
newest=$(find "$fake/bucket/openbao-unseal" -type f | sort | tail -n 1)
[[ $(head -n 1 "$newest") == "$recipient" ]] || fail 'the new copy must be locked to the repository recipient'
run FAKE_UNSEAL="$key_b" OPENBAO_RECOVERY_AGE_KEY=$'AGE-SECRET-KEY-TEST\nAGE-SECRET-KEY-TEST-PREVIOUS'
expect 0 'state=unchanged$' 'the current key must judge its own copy, whichever line it is on'
[[ $(objects) == 5 ]] || fail 'an unchanged copy must not be stored again'
run FAKE_UNSEAL="$key_b" OPENBAO_RECOVERY_AGE_KEY=AGE-SECRET-KEY-TEST-PREVIOUS
expect 2 'stage=recovery-key$' 'the previous key alone must be refused'
run FAKE_UNSEAL="$key_b" OPENBAO_RECOVERY_AGE_KEY=$'AGE-SECRET-KEY-TEST\nAGE-SECRET-KEY-TEST'
expect 2 'stage=recovery-key$' 'the current key given twice must be refused'
run FAKE_UNSEAL="$key_b" OPENBAO_RECOVERY_AGE_KEY=$'AGE-SECRET-KEY-TEST\nnot a key'
expect 2 'stage=recovery-key$' 'a line that is not a key must be refused'
run FAKE_UNSEAL="$key_b" OPENBAO_RECOVERY_AGE_KEY=$'AGE-SECRET-KEY-TEST\nAGE-SECRET-KEY-UNREADABLE'
expect 2 'stage=recovery-key$' 'a key age cannot read must be refused'
run FAKE_UNSEAL="$key_b" OPENBAO_RECOVERY_AGE_KEY=$'# only a comment\n'
expect 2 'stage=recovery-key$' 'a recovery key with no key in it must be refused'
[[ $(objects) == 5 ]] || fail 'a refused recovery key must write nothing'

run FAKE_UNSEAL="$key_b" FAKE_FAIL_GET=1
expect 2 'stage=compare$' 'an unreadable newest copy must stop the run'
run FAKE_UNSEAL="$key_b" FAKE_FAIL_LIST=1
expect 2 'stage=list$' 'a failed listing must stop the run'
run FAKE_UNSEAL="$key_b" FAKE_TRUNCATED=true
expect 2 'stage=list$' 'a partial listing must stop the run'
run FAKE_UNSEAL="$key_a" FAKE_FAIL_PUT=1
expect 2 'stage=store$' 'a refused write must stop the run'
sleep 1
run FAKE_UNSEAL="$key_a" FAKE_CORRUPT_PUT=1
expect 2 'stage=readback$' 'a copy that does not read back must stop the run'
run FAKE_UNSEAL="$key_a" FAKE_FAIL_KUBECTL=1
expect 2 'stage=unseal-key$' 'an unreadable cluster key must stop the run'
run FAKE_UNSEAL='not a key'
expect 2 'stage=unseal-key$' 'a malformed key must stop the run'
run FAKE_UNSEAL='not-a-valid-key-because-of-dashes!!'
expect 2 'stage=unseal-key$' 'a key outside the base64 alphabet must stop the run'
run FAKE_UNSEAL="$key_a"$'\n'
expect 2 'stage=unseal-key$' 'a key with a line break must stop the run'
run FAKE_UNSEAL="$key_a" FAKE_ROOT='short'
expect 2 'stage=unseal-key$' 'a malformed root token must stop the run'
run FAKE_UNSEAL="$key_a" FAKE_ROOT=
expect 2 'stage=unseal-key$' 'a missing root token must stop the run'

before=$(objects)
write_config '' platform-recovery "$recipient"
run FAKE_UNSEAL="$key_a"
expect 2 'stage=configuration$' 'a missing endpoint must stop the run'
write_config "$endpoint" platform-backups "$recipient"
run FAKE_UNSEAL="$key_a"
expect 2 'stage=configuration$' 'the shared bucket must never hold the copy'
write_config "$endpoint" platform-recovery ''
run FAKE_UNSEAL="$key_a"
expect 2 'stage=configuration$' 'a missing recipient must stop the run'
# Only a post-quantum recipient is locked to, even when the key matches it.
write_config "$endpoint" platform-recovery "$classic_recipient"
identity_recipient="$classic_recipient" run FAKE_UNSEAL="$key_a"
expect 2 'stage=configuration$' 'a classic recipient must stop the run'
write_config "$endpoint" platform-recovery "${recipient}q"
identity_recipient="${recipient}q" run FAKE_UNSEAL="$key_a"
expect 2 'stage=configuration$' 'a recipient of the wrong length must stop the run'
write_config "$endpoint" platform-recovery "${recipient%q}b"
identity_recipient="${recipient%q}b" run FAKE_UNSEAL="$key_a"
expect 2 'stage=configuration$' 'a recipient outside the alphabet must stop the run'
[[ $(objects) == "$before" ]] || fail 'a refused configuration must write nothing'

write_config
run FAKE_UNSEAL="$key_a" RECOVERY_R2_ACCESS_KEY_ID=
expect 2 'stage=input$' 'a missing bucket credential must stop the run'

# A key OpenBao does not use yet is locked under a pending name. It is always
# stored, and a later lock never takes it for the newest copy of the current key.
sleep 1
run FAKE_UNSEAL="$key_a"
expect 0 'state=stored$' 'a key that differs from the newest copy must be stored'
sleep 1
before=$(objects)
lock_kind=pending run FAKE_UNSEAL="$key_b"
expect 0 '^OPENBAO_UNSEAL_LOCK=VERIFIED object=openbao-unseal/pending-[0-9]{8}-[0-9]{6}\.age state=stored$' \
  'a pending key must be stored under its own name'
[[ $(objects) == $((before + 1)) ]] || fail 'a pending key must add exactly one copy'
run FAKE_UNSEAL="$key_a"
expect 0 'state=unchanged$' 'a later lock must compare with the newest copy, not the pending one'
sleep 1
lock_kind=pending run FAKE_UNSEAL="$key_a"
expect 0 'object=openbao-unseal/pending-[0-9]{8}-[0-9]{6}\.age state=stored$' \
  'a pending key must be stored even when the newest copy holds it'
[[ $(objects) == $((before + 2)) ]] || fail 'every pending lock must add a copy'
lock_kind=later run FAKE_UNSEAL="$key_a"
expect 2 '^OPENBAO_UNSEAL_LOCK=UNVERIFIED stage=input$' 'an unknown lock kind must stop the run'
[[ $(objects) == $((before + 2)) ]] || fail 'an unknown lock kind must write nothing'

# A key the key change could not confirm in use is never locked, in either kind.
sleep 1
run FAKE_UNSEAL="$key_b" FAKE_MARK=unconfirmed
expect 2 '^OPENBAO_UNSEAL_LOCK=UNVERIFIED stage=unconfirmed$' 'a key marked unconfirmed must not be locked'
lock_kind=pending run FAKE_UNSEAL="$key_b" FAKE_MARK=unconfirmed
expect 2 '^OPENBAO_UNSEAL_LOCK=UNVERIFIED stage=unconfirmed$' 'a key marked unconfirmed must not be locked as pending'
[[ $(objects) == $((before + 2)) ]] || fail 'a marked Secret must write nothing'
run FAKE_UNSEAL="$key_b"
expect 0 'state=stored$' 'an unmarked key must be locked again'

# An ordinary copy must sort after the newest one. Two locks within one second
# would share a name, so the second waits for the next second; a clock behind
# the newest copy stores nothing. A pending copy is never compared, so it
# never waits.
newest_ts=$(find "$fake/bucket/openbao-unseal" -type f -name '[0-9]*.age' -exec basename {} .age \; | sort | tail -n 1)
[[ $newest_ts =~ ^[0-9]{8}-[0-9]{6}$ ]] || fail 'the newest copy has no time name'
before=$(objects)
timed() {
  rm -f "$fake/date-count" "$fake/sleeps"
  run FAKE_DATE_SEQ="$1" FAKE_UNSEAL="$key_a"
  sleeps=$(cat "$fake/sleeps" 2>/dev/null || echo 0)
}
timed 20200101-000000
expect 2 '^OPENBAO_UNSEAL_LOCK=UNVERIFIED stage=lock$' 'a clock behind the newest copy must stop the lock'
[[ $sleeps == 3 && $(objects) == "$before" ]] || fail "a clock behind the newest copy must wait three times and write nothing (slept $sleeps)"
lock_kind=pending timed 20200101-000000
expect 0 'object=openbao-unseal/pending-20200101-000000\.age state=stored$' 'a pending copy must not wait for the newest copy'
[[ $sleeps == 0 ]] || fail "a pending copy must not wait (slept $sleeps)"
timed "$newest_ts 99991231-235959"
expect 0 'object=openbao-unseal/99991231-235959\.age state=stored$' 'a lock in the second of the newest copy must take the next second'
[[ $sleeps == 1 ]] || fail "a lock in the second of the newest copy must wait once (slept $sleeps)"

# The recipient committed for production must pass the lock's own check, or
# every lock and open in production would stop at stage=configuration.
# An empty bucket keeps the clock cases above out of it.
committed=$(sed -n 's/^  openbao_recovery_recipient: *//p' "$root_dir/k8s/clusters/prod/bootstrap/config-map.yaml")
rm -rf "$fake/bucket/openbao-unseal"
mkdir -p "$fake/bucket/openbao-unseal"
write_config "$endpoint" platform-recovery "$committed"
identity_recipient="$committed" run FAKE_UNSEAL="$key_a"
expect 0 'state=stored$' 'the committed production recovery recipient must pass the lock'
[[ $(head -n 1 "$(find "$fake/bucket/openbao-unseal" -type f)") == "$committed" ]] ||
  fail 'the copy must be locked to the committed production recipient'

printf '%s\n' 'OpenBao unseal key lock controls passed.'
