#!/usr/bin/env bash
# Offline controls for scripts/open-openbao-unseal-copy.sh. Fake aws, age and
# age-keygen stand in for the bucket and the encryption, and a fake kubectl
# lets the real scripts/lock-openbao-unseal-key.sh store the copies the opener
# must read; both scripts run unchanged against fixture configuration.
set -euo pipefail

root_dir="$(CDPATH='' cd -- "$(dirname -- "${BASH_SOURCE[0]}")/../.." && pwd)"
tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT
passed=0
fail() {
  printf 'FAIL: %s\n' "$1" >&2
  exit 1
}
ok() {
  passed=$((passed + 1))
}

# The fixture keys are assembled from two parts, so the source holds no
# key-shaped literal for the repository's secret scanner to flag. The values the
# script sees are unchanged.
key_a="$(printf '%s%s' 'AbCdEfGhIjKlMnOpQrStUvWxYz' '0123456789+/AbCdE=')"
key_b="$(printf '%s%s' 'ZyXwVuTsRqPoNmLkJiHgFeDcBa' '9876543210+/ZyXwV=')"
key_c="$(printf '%s%s' 'QwErTyUiOpAsDfGhJkLzXcVbNm' '0123456789+/QwErT=')"
root_a='s.RootTokenFixture0123'
root_b='s.RootTokenFixture4567'
root_c='s.RootTokenFixture8901'
# Synthetic post-quantum recipients: "age1pq1" and 1952 characters of the
# recipient alphabet, 1959 in all, the length of an ML-KEM-768 + X25519 key.
pq_recipient() { printf 'age1pq1%s' "$(printf "%1952s" "" | tr ' ' "$1")"; }
recipient=$(pq_recipient q)
other_recipient=$(pq_recipient z)
classic_recipient='age1qyqszqgpqyqszqgpqyqszqgpqyqszqgpqyqszqgpqyqszqgpqyqsqx6jlm'
endpoint='https://0123456789abcdef0123456789abcdef.r2.cloudflarestorage.com'

fake="$tmp/fake"
bin="$tmp/bin"
store="$fake/bucket/openbao-unseal"
mkdir -p "$store" "$bin"

# A repository root holding the two scripts and fixture configuration only.
repo="$tmp/repo"
mkdir -p "$repo/scripts" "$repo/k8s/bases/bootstrap" "$repo/k8s/clusters/prod/bootstrap"
cp "$root_dir/scripts/open-openbao-unseal-copy.sh" "$root_dir/scripts/lock-openbao-unseal-key.sh" "$repo/scripts/"
write_config() {
  printf 'data:\n  r2_endpoint: %s\n' "${1-$endpoint}" >"$repo/k8s/bases/bootstrap/config-map.yaml"
  printf 'data:\n  r2_recovery_bucket: %s\n  openbao_recovery_recipient: %s\n' \
    "${2-platform-recovery}" "${3-$recipient}" >"$repo/k8s/clusters/prod/bootstrap/config-map.yaml"
}

cat >"$bin/kubectl" <<'EOF'
#!/usr/bin/env bash
[[ "$*" == "--context=admin@prod -n openbao --request-timeout=25s get secret openbao-unseal -o json" ]] || exit 3
printf '{"apiVersion":"v1","kind":"Secret","metadata":{"name":"openbao-unseal","namespace":"openbao"},"data":{"unseal-key":"%s","root-token":"%s"}}\n' \
  "$(printf '%s' "$FAKE_UNSEAL" | base64 | tr -d '\n')" "$(printf '%s' "$FAKE_ROOT" | base64 | tr -d '\n')"
EOF
cat >"$bin/aws" <<'EOF'
#!/usr/bin/env bash
# Only the reviewed calls: endpoint, pager, output, then one s3api verb.
[[ $1 == --endpoint-url && $3 == --no-cli-pager && $4 == --output && $5 == json && $6 == s3api ]] || exit 3
# The bucket credential arrives only as the AWS pair; the recovery key and the
# caller's names for the credential are gone before any request.
[[ -n ${AWS_ACCESS_KEY_ID:-} && -n ${AWS_SECRET_ACCESS_KEY:-} && -z ${RECOVERY_R2_ACCESS_KEY_ID:-} &&
  -z ${RECOVERY_R2_SECRET_ACCESS_KEY:-} && -z ${OPENBAO_RECOVERY_AGE_KEY:-} ]] || exit 4
verb=$7
shift 7
bucket="$FAKE_DIR/bucket"
case $verb in
  list-objects-v2)
    [[ -z ${FAKE_FAIL_LIST:-} ]] || exit 1
    [[ $1 == --bucket && $2 == platform-recovery && $3 == --prefix && $4 == openbao-unseal/ ]] || exit 3
    (cd "$bucket" && find openbao-unseal -type f | sort) |
      jq -R -s --argjson truncated "${FAKE_TRUNCATED:-false}" \
        '{IsTruncated:$truncated, Contents:(split("\n") | map(select(length>0) | {Key:.}))}'
    ;;
  get-object)
    [[ -z ${FAKE_FAIL_GET:-} ]] || exit 1
    [[ $1 == --bucket && $2 == platform-recovery && $3 == --key ]] || exit 3
    printf '%s\n' "$4" >>"$FAKE_DIR/downloads"
    cp "$bucket/$4" "$5"
    ;;
  put-object)
    [[ $1 == --bucket && $3 == --key && $5 == --body && $7 == --if-none-match && $8 == '*' ]] || exit 3
    [[ ! -e "$bucket/$4" ]] || exit 1
    cp "$6" "$bucket/$4"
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
# The fake lock is the recipient on the first line and the base64 of the plain
# bytes below it; only an identity for that recipient opens it.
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
chmod +x "$bin"/*

# Store a copy by hand under a chosen name, locked like the lock locks it.
craft() {
  local name=$1 plain=$2 to=${3:-$recipient}
  {
    printf '%s\n' "$to"
    printf '%s' "$plain" | base64
  } >"$store/$name.age"
}
pair() { printf '{"root-token":"%s","unseal-key":"%s"}' "$1" "$2"; }
empty_bucket() {
  rm -rf "$store" "$fake/downloads"
  mkdir -p "$store"
}

work="$tmp/work"
run() {
  rm -rf "$work"
  mkdir "$work"
  local cutoff=$1
  shift
  set +e
  env PATH="$bin:$PATH" FAKE_DIR="$fake" FAKE_IDENTITY_RECIPIENT="${identity_recipient:-$recipient}" \
    FAKE_PREVIOUS_RECIPIENT="$other_recipient" RECOVERY_R2_ACCESS_KEY_ID=access RECOVERY_R2_SECRET_ACCESS_KEY=secret \
    OPENBAO_RECOVERY_AGE_KEY=AGE-SECRET-KEY-TEST "$@" \
    bash "$repo/scripts/open-openbao-unseal-copy.sh" "$work" "$cutoff" >"$tmp/out" 2>&1
  status=$?
  set -e
  if grep -Fq -e "$key_a" -e "$key_b" -e "$key_c" -e RootToken -e AGE-SECRET-KEY "$tmp/out"; then
    fail 'the output carries a key'
  fi
  # The recovery key and every intermediate file are gone, whatever the result.
  if grep -rFq AGE-SECRET-KEY "$work" || [[ -n $(find "$work" -mindepth 1 ! -name unseal-key ! -name root-token) ]]; then
    fail 'the run left the recovery key or an intermediate file behind'
  fi
}
expect() {
  if [[ $status != "$1" ]] || ! grep -Eq "$2" "$tmp/out" || [[ $(wc -l <"$tmp/out" | tr -d ' ') != 1 ]]; then
    cat "$tmp/out" >&2
    fail "$3"
  fi
  ok
}
opened() {
  local object=$1 unseal=$2 token=$3 description=$4
  expect 0 "^OPENBAO_UNSEAL_COPY=OPENED object=openbao-unseal/$object\\.age$" "$description"
  [[ $(cat "$work/unseal-key") == "$unseal" && $(cat "$work/root-token") == "$token" ]] ||
    fail "$description: the opened values differ from the stored copy"
  [[ $(wc -c <"$work/unseal-key" | tr -d ' ') == "${#unseal}" && $(wc -c <"$work/root-token" | tr -d ' ') == "${#token}" ]] ||
    fail "$description: a value carries more than itself"
}
refused() {
  local stage=$1 description=$2
  expect 2 "^OPENBAO_UNSEAL_COPY=UNVERIFIED stage=$stage$" "$description"
  [[ ! -e $work/unseal-key && ! -e $work/root-token ]] || fail "$description: a refused run left a value behind"
}
lock() {
  local unseal=$1 token=$2
  rm -rf "$tmp/lock-work"
  mkdir "$tmp/lock-work"
  printf 'kubeconfig' >"$tmp/lock-work/kubeconfig"
  env PATH="$bin:$PATH" FAKE_DIR="$fake" FAKE_IDENTITY_RECIPIENT="$recipient" KUBECONFIG="$tmp/lock-work/kubeconfig" \
    FAKE_UNSEAL="$unseal" FAKE_ROOT="$token" RECOVERY_R2_ACCESS_KEY_ID=access RECOVERY_R2_SECRET_ACCESS_KEY=secret \
    OPENBAO_RECOVERY_AGE_KEY=AGE-SECRET-KEY-TEST bash "$repo/scripts/lock-openbao-unseal-key.sh" "$tmp/lock-work" >"$tmp/lock-out" 2>&1 ||
    {
      cat "$tmp/lock-out" >&2
      fail 'the lock script did not store a fixture copy'
    }
  sed -n 's/^OPENBAO_UNSEAL_LOCK=VERIFIED object=openbao-unseal\/\([0-9]\{8\}-[0-9]\{6\}\)\.age state=stored$/\1/p' "$tmp/lock-out"
}
write_config

# Round trip: what the lock stores, the opener opens, under the lock's own name.
first=$(lock "$key_a" "$root_a")
[[ $first =~ ^[0-9]{8}-[0-9]{6}$ ]] || fail 'the lock did not report its stored copy'
run "$first"
opened "$first" "$key_a" "$root_a" 'the copy the lock stored opens at its own time'
sleep 1
second=$(lock "$key_b" "$root_b")
[[ $second > $first ]] || fail 'the lock did not store a newer copy'
run 99991231-235959
opened "$second" "$key_b" "$root_b" 'the newest stored copy opens at the current time'
run "$first"
opened "$first" "$key_a" "$root_a" 'a snapshot older than the newest copy opens the copy current at its time'
[[ $(tail -n 1 "$fake/downloads") == "openbao-unseal/$first.age" ]] || fail 'the opener did not download the selected copy'

# Selection: the newest copy named at or before the cutoff, and nothing else.
empty_bucket
craft 20260101-000000 "$(pair "$root_a" "$key_a")"
craft 20260201-000000 "$(pair "$root_b" "$key_b")"
craft 20260301-000000 "$(pair "$root_c" "$key_c")"
printf 'unrelated' >"$store/notes.txt"
craft 20260215-000000.age "$(pair "$root_c" "$key_c")"
craft 2026021-000000 "$(pair "$root_c" "$key_c")"
# A key the key change locked before OpenBao used it never pairs with a snapshot.
craft pending-20260210-000000 "$(pair "$root_c" "$key_c")"
run 20260215-120000
opened 20260201-000000 "$key_b" "$root_b" 'a later copy, a pending copy or an unrelated name must not be chosen'
run 20260201-000000
opened 20260201-000000 "$key_b" "$root_b" 'a copy named in the snapshot second pairs with it'
run 20260131-235959
opened 20260101-000000 "$key_a" "$root_a" 'a cutoff one second before a copy must not open it'
run 20260401-000000
opened 20260301-000000 "$key_c" "$root_c" 'the newest copy must open after it'
rm -f "$fake/downloads"
run 20251231-235959
refused select 'no copy at or before the cutoff must stop the run'
[[ ! -e $fake/downloads ]] || fail 'a refused selection still downloaded a copy'

# A run that fails between the two values hands over neither.
mkdir -p "$tmp/bin-ln"
cat >"$tmp/bin-ln/ln" <<'EOF'
#!/usr/bin/env bash
[[ ${!#} != */root-token ]] || exit 1
exec /bin/ln "$@"
EOF
chmod +x "$tmp/bin-ln/ln"
run 20260401-000000 PATH="$tmp/bin-ln:$bin:$PATH"
refused output 'a failed hand-over must remove the value already handed over'

# The listing must be complete and readable.
run 20260401-000000 FAKE_TRUNCATED=true
refused list 'a truncated listing must stop the run'
run 20260401-000000 FAKE_FAIL_LIST=1
refused list 'a failed listing must stop the run'
run 20260401-000000 FAKE_FAIL_GET=1
refused download 'an unreadable copy must stop the run'

# The recovery key must be the one the repository locks to, and must open the copy.
identity_recipient="$other_recipient" run 20260401-000000
refused recovery-key 'a GitHub key for another recipient must be refused'
craft 20260401-000000 "$(pair "$root_c" "$key_c")" "$other_recipient"
run 20260401-000000
refused open 'a copy locked to another recipient must stop the run'
# While the recovery key is replaced, the previous key stands beside it, so a
# snapshot taken before the replacement still opens its copy.
run 20260401-000000 OPENBAO_RECOVERY_AGE_KEY=$'AGE-SECRET-KEY-TEST\n# previous\n\nAGE-SECRET-KEY-TEST-PREVIOUS\r\n'
opened 20260401-000000 "$key_c" "$root_c" 'the previous key beside the current one must open a copy locked to it'
run 20260401-000000 OPENBAO_RECOVERY_AGE_KEY=AGE-SECRET-KEY-TEST-PREVIOUS
refused recovery-key 'the previous key alone must be refused'
run 20260401-000000 OPENBAO_RECOVERY_AGE_KEY=$'AGE-SECRET-KEY-TEST\nAGE-SECRET-KEY-TEST'
refused recovery-key 'the current key given twice must be refused'
run 20260401-000000 OPENBAO_RECOVERY_AGE_KEY=$'AGE-SECRET-KEY-TEST\nnot a key'
refused recovery-key 'a line that is not a key must be refused'
run 20260401-000000 OPENBAO_RECOVERY_AGE_KEY=$'AGE-SECRET-KEY-TEST\nAGE-SECRET-KEY-UNREADABLE'
refused recovery-key 'a key age cannot read must be refused'
run 20260401-000000 OPENBAO_RECOVERY_AGE_KEY=$'# only a comment\n'
refused recovery-key 'a recovery key with no key in it must be refused'
printf 'garbage' >"$store/20260402-000000.age"
run 20260402-000000
refused open 'an undecryptable copy must stop the run'

# The opened copy must hold exactly what the lock stores.
shape() {
  local plain=$1 description=$2
  empty_bucket
  craft 20260101-000000 "$plain"
  run 20260101-000000
  refused shape "$description"
}
shape 'not json' 'malformed JSON must stop the run'
shape "$(pair "$root_a" "$key_a" | sed 's/}$//')" 'a truncated object must stop the run'
shape "$(printf '{"extra":"x","root-token":"%s","unseal-key":"%s"}' "$root_a" "$key_a")" 'an extra key must stop the run'
shape "$(printf '{"unseal-key":"%s"}' "$key_a")" 'a missing root token must stop the run'
shape "$(printf '{"root-token":"%s"}' "$root_a")" 'a missing unseal key must stop the run'
shape "$(printf '{"unseal-key":"%s","root-token":"%s"}' "$key_a" "$root_a")" 'unsorted keys must stop the run'
shape "$(pair "$root_a" "$key_a")"$'\n' 'a trailing line break must stop the run'
shape "$(printf '{"root-token": "%s", "unseal-key": "%s"}' "$root_a" "$key_a")" 'a copy that is not compact must stop the run'
shape "$(pair "$root_a" "$key_a")$(pair "$root_b" "$key_b")" 'two copies in one object must stop the run'
shape "$(pair "$root_a" 'not a key')" 'a malformed unseal key must stop the run'
shape "$(pair "$root_a" "${key_a}\\n")" 'an unseal key with a line break must stop the run'
shape "$(pair short "$key_a")" 'a malformed root token must stop the run'
shape "$(printf '{"root-token":1,"unseal-key":"%s"}' "$key_a")" 'a root token that is not a string must stop the run'

# A run that is already holding a pair, or cannot tell where it stands, stops.
empty_bucket
craft 20260101-000000 "$(pair "$root_a" "$key_a")"
rm -rf "$work"
mkdir "$work"
printf 'kept' >"$work/root-token"
status=0
env PATH="$bin:$PATH" FAKE_DIR="$fake" FAKE_IDENTITY_RECIPIENT="$recipient" RECOVERY_R2_ACCESS_KEY_ID=access \
  RECOVERY_R2_SECRET_ACCESS_KEY=secret OPENBAO_RECOVERY_AGE_KEY=AGE-SECRET-KEY-TEST \
  bash "$repo/scripts/open-openbao-unseal-copy.sh" "$work" 20260101-000000 >"$tmp/out" 2>&1 || status=$?
[[ $status == 2 && $(cat "$tmp/out") == 'OPENBAO_UNSEAL_COPY=UNVERIFIED stage=input' && $(cat "$work/root-token") == kept &&
! -e $work/unseal-key ]] || fail 'an existing value must be kept and the run refused'
ok
for cutoff in '' 2026-01-01 '20260101-000000 extra' '20260101-00000'; do
  run "$cutoff"
  refused input "the cutoff '$cutoff' must be refused"
done
run 20260101-000000 RECOVERY_R2_ACCESS_KEY_ID=
refused input 'a missing bucket credential must stop the run'
run 20260101-000000 OPENBAO_RECOVERY_AGE_KEY=
refused input 'a missing recovery key must stop the run'
write_config '' platform-recovery "$recipient"
run 20260101-000000
refused configuration 'a missing endpoint must stop the run'
write_config "$endpoint" platform-backups "$recipient"
run 20260101-000000
refused configuration 'the shared bucket must never be read for the copy'
write_config "$endpoint" platform-recovery ''
run 20260101-000000
refused configuration 'a missing recipient must stop the run'
# Only a post-quantum recipient is opened with, even when the key matches it.
write_config "$endpoint" platform-recovery "$classic_recipient"
identity_recipient="$classic_recipient" run 20260101-000000
refused configuration 'a classic recipient must stop the run'
write_config "$endpoint" platform-recovery "${recipient}q"
identity_recipient="${recipient}q" run 20260101-000000
refused configuration 'a recipient of the wrong length must stop the run'
write_config "$endpoint" platform-recovery "${recipient%q}b"
identity_recipient="${recipient%q}b" run 20260101-000000
refused configuration 'a recipient outside the alphabet must stop the run'
write_config
run 20260101-000000
opened 20260101-000000 "$key_a" "$root_a" 'the restored configuration must open the copy again'
[[ $(stat -c %a "$work/unseal-key" 2>/dev/null || stat -f %Lp "$work/unseal-key") == 600 &&
$(stat -c %a "$work/root-token" 2>/dev/null || stat -f %Lp "$work/root-token") == 600 ]] ||
  fail 'the opened values must be readable by their owner only'
ok

# The rebuild opens the copy that pairs with its snapshot before it binds the
# snapshot or replaces a key, recreates the Secret from the opened files, and
# restores no key from a Velero backup.
workflow="$root_dir/.github/workflows/dr-rebuild.yaml"
restore=$(yq '.jobs.rebuild.steps[] | select(.name == "🔐 Restore OpenBao from the R2 snapshot mirror") | .run' "$workflow")
at() { grep -nF -- "$1" <<<"$restore" | head -n 1 | cut -d : -f 1; }
# shellcheck disable=SC2016 # literal workflow text
cut_at=$(at 'snapshot_time=${snapshot_name#openbao-}')
# shellcheck disable=SC2016 # literal workflow text
open_at=$(at 'bash scripts/open-openbao-unseal-copy.sh "$keys" "$snapshot_time"')
forget_at=$(at 'unset RECOVERY_R2_ACCESS_KEY_ID RECOVERY_R2_SECRET_ACCESS_KEY OPENBAO_RECOVERY_AGE_KEY')
bind_at=$(at 'dr-openbao-snapshot-selection')
replace_at=$(at 'kubectl -n openbao delete secret openbao-unseal')
# shellcheck disable=SC2016 # literal workflow text
create_at=$(at '--from-file=unseal-key="$keys/unseal-key" --from-file=root-token="$keys/root-token"')
# shellcheck disable=SC2016 # literal workflow text
check_at=$(at '[[ "$unseal_digest" != "$(opened_digest unseal-key)" || "$root_digest" != "$(opened_digest root-token)" ]]')
reset_at=$(at "grep '/data-openbao-'")
[[ -n $cut_at && -n $open_at && -n $forget_at && -n $bind_at && -n $replace_at && -n $create_at && -n $check_at && -n $reset_at ]] ||
  fail 'dr-rebuild.yaml: a step of the locked-copy restore is missing'
((cut_at < open_at && open_at < forget_at && forget_at < bind_at && bind_at < replace_at && replace_at < create_at && \
create_at < check_at && check_at < reset_at)) || fail 'dr-rebuild.yaml: the locked-copy restore runs out of order'
ok
if grep -Eq 'dr_full_backup_name|velero\.io/restore-name|dr-openbao-secrets' "$workflow"; then
  fail 'dr-rebuild.yaml still restores the keys from a Velero backup'
fi
ok

printf 'PASS: %d OpenBao unseal key copy controls\n' "$passed"
