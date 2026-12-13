#!/usr/bin/env bash
# Offline controls for scripts/seed-openbao-recovery-credential.sh and its place
# in the rebuild workflow.
#
# The behaviour half runs the script unchanged against fake kubectl and curl
# (and a jq wrapper that records its arguments): it writes only the credential's
# own key, recovery/r2-credential, from the shared credential the vault holds
# when the effective setting names it and from the environment otherwise, reads
# it back, asks External Secrets to sync, fails closed at every stage, and never
# puts a value on a command line or in its output. The wiring half reads
# dr-rebuild.yaml: the seed step runs before the restore waits on
# vault-snapshot-r2, receives the credential only through its own step
# environment, and the fetch reads the recovery bucket. Mutated copies of the
# script and the workflow prove the checks are not vacuous.
set -euo pipefail

root_dir="$(CDPATH='' cd -- "$(dirname -- "${BASH_SOURCE[0]}")/../.." && pwd)"
readonly script="$root_dir/scripts/seed-openbao-recovery-credential.sh"
readonly workflow="$root_dir/.github/workflows/dr-rebuild.yaml"
tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT
fail() {
  printf 'FAIL: %s\n' "$1" >&2
  exit 1
}
passed=0
ok() {
  passed=$((passed + 1))
  printf 'ok - %s\n' "$1"
}
for tool in jq yq base64; do command -v "$tool" >/dev/null 2>&1 || fail "$tool is required"; done

readonly access='AKIDFIXTURE0123456789abcdefghijk'
readonly secret='SecretFixture0123456789abcdefghijklmnopqrstuvwxyzABCDEFGHIJ0123'
readonly token='s.RootTokenFixture0123'
# The shared credential the fake vault holds, distinct from the environment's.
readonly shared_access='AKIDSHAREDFIXTURE0123456789abcdef'
readonly shared_secret='SharedFixture9876543210zyxwvutsrqponmlkjihgfedcbaZYXWVU9876'
# The setting names where the vault-config Job copies the credential from; the
# script writes the credential's own key whatever separate path it names.
readonly recovery_path='infrastructure/backup/recovery-r2'
readonly shared_path='infrastructure/backup/r2'
readonly key='recovery/r2-credential'
real_jq="$(command -v jq)"
readonly real_jq

fake="$tmp/fake"
bin="$tmp/bin"
mkdir -p "$fake" "$bin"

# Records every call; values are compared against this trace afterwards.
cat >"$bin/jq" <<'EOF'
#!/usr/bin/env bash
printf 'jq %s\n' "$*" >>"$FAKE_DIR/trace"
exec "$REAL_JQ" "$@"
EOF

cat >"$bin/kubectl" <<'EOF'
#!/usr/bin/env bash
printf 'kubectl %s\n' "$*" >>"$FAKE_DIR/trace"
configmap() {
  [[ ${FAKE_FAIL_CONFIGMAP:-} != "$1" ]] || exit 1
  if [[ -z $2 ]]; then
    printf '{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":"%s","namespace":"flux-system"},"data":{"r2_bucket":"platform-backups"}}\n' "$1"
  else
    printf '{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":"%s","namespace":"flux-system"},"data":{"r2_recovery_credential":"%s"}}\n' "$1" "$2"
  fi
}
case "$*" in
  '-n flux-system --request-timeout=25s get configmap variables-cluster -o json')
    configmap variables-cluster "${FAKE_CLUSTER-}"
    ;;
  '-n flux-system --request-timeout=25s get configmap variables-base -o json')
    configmap variables-base "${FAKE_BASE-}"
    ;;
  '-n openbao --request-timeout=25s get secret openbao-unseal -o json')
    [[ -z ${FAKE_FAIL_TOKEN:-} ]] || exit 1
    encoded=$(printf '%s' "$FAKE_TOKEN" | base64 | tr -d '\n')
    # The unseal key is encoded here, so the source holds no key-shaped literal
    # for the repository's secret scanner to flag.
    unseal=$(printf '%s' unseal-fixture | base64 | tr -d '\n')
    printf '{"apiVersion":"v1","kind":"Secret","metadata":{"name":"openbao-unseal","namespace":"openbao"},"data":{"unseal-key":"%s","root-token":"%s"}}\n' "$unseal" "$encoded"
    ;;
  '-n openbao port-forward --address=127.0.0.1 service/openbao-active 38200:8200')
    # A forwarder that exits never listens, so the health probe never answers.
    [[ -z ${FAKE_FORWARD_EXITS:-} ]] || exit 1
    printf '%s\n' "$$" >"$FAKE_DIR/forward.pid"
    exec /bin/sleep 60
    ;;
  # Flux removes annotations written by a manager named kubectl*, so the
  # request must use its own.
  '-n openbao --request-timeout=25s annotate externalsecret vault-snapshot-r2 force-sync='*' --overwrite --field-manager=dr-resync')
    [[ $* =~ \ force-sync=[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}Z\  ]] || exit 3
    [[ -z ${FAKE_FAIL_ANNOTATE:-} ]] || exit 1
    : >"$FAKE_DIR/annotated"
    ;;
  *) exit 3 ;;
esac
EOF

# OpenBao behind the port-forward: health, the shared credential (present or
# broken as FAKE_SHARED says), and the credential's own KV v2 key.
cat >"$bin/curl" <<'EOF'
#!/usr/bin/env bash
printf 'curl %s\n' "$*" >>"$FAKE_DIR/trace"
method=GET header='' body='' output='' url='' write_out=''
while (($#)); do
  case $1 in
    --header) header=${2#@} && shift 2 ;;
    --data-binary) body=${2#@} && shift 2 ;;
    --request) method=$2 && shift 2 ;;
    --output) output=$2 && shift 2 ;;
    --write-out) write_out=$2 && shift 2 ;;
    --connect-timeout | --max-time | --max-filesize | --noproxy) shift 2 ;;
    --disable | --silent | --show-error | --fail) shift ;;
    http://127.0.0.1:38200/*) url=$1 && shift ;;
    *) exit 3 ;;
  esac
done
case $url in
  http://127.0.0.1:38200/v1/sys/health)
    # Only a running forwarder listens.
    [[ -f $FAKE_DIR/forward.pid ]] && kill -0 "$(cat "$FAKE_DIR/forward.pid")" 2>/dev/null || exit 7
    [[ -z ${FAKE_UNHEALTHY:-} ]] || exit 22
    ;;
  http://127.0.0.1:38200/v1/secret/data/*)
    [[ $write_out == '%{http_code}' && -n $output && -f $header ]] || exit 3
    path=${url#http://127.0.0.1:38200/v1/secret/data/}
    printf '%s %s\n' "$method" "$path" >>"$FAKE_DIR/requests"
    if [[ $(cat "$header") != "X-Vault-Token: $FAKE_TOKEN"$'\n''Content-Type: application/json' ]]; then
      printf '{"errors":["permission denied"]}' >"$output"
      printf 403
      exit 0
    fi
    case $method:$path in
      POST:recovery/r2-credential)
        [[ -f $body ]] || exit 3
        cp "$body" "$FAKE_DIR/stored.json"
        printf '{"data":{"created_time":"2026-12-05T00:00:00Z","version":1}}' >"$output"
        printf '%s' "${FAKE_STORE_STATUS:-200}"
        ;;
      GET:recovery/r2-credential)
        if [[ -n ${FAKE_READBACK_DIFFERS:-} ]]; then
          printf '{"data":{"data":{"access_key_id":"other","secret_access_key":"other"},"metadata":{"version":1}}}' >"$output"
        else
          "$REAL_JQ" '{data: {data: .data, metadata: {version: 1}}}' "$FAKE_DIR/stored.json" >"$output"
        fi
        printf 200
        ;;
      GET:infrastructure/backup/r2)
        # The shared credential carries a field beyond the two the copy takes.
        case ${FAKE_SHARED:-present} in
          present | malformed | invalid)
            "$REAL_JQ" -n --arg broken "${FAKE_SHARED:-present}" '{data: {data: ({access_key_id: env.FAKE_SHARED_ACCESS,
                secret_access_key: env.FAKE_SHARED_SECRET, endpoint: "fixture"} |
              if $broken == "malformed" then del(.secret_access_key)
              elif $broken == "invalid" then .access_key_id = "short" else . end),
              metadata: {version: 3}}}' >"$output"
            printf 200
            ;;
          empty) printf '{"data":{"data":null,"metadata":{"version":3}}}' >"$output" && printf 200 ;;
          missing) printf '{"errors":[]}' >"$output" && printf 404 ;;
          forbidden) printf '{"errors":["permission denied"]}' >"$output" && printf 403 ;;
          *) exit 3 ;;
        esac
        ;;
      *) exit 3 ;;
    esac
    ;;
  *) exit 3 ;;
esac
EOF

# The script waits a second between health probes; the fixture waits a tenth.
printf '#!/usr/bin/env bash\nexec /bin/sleep 0.1\n' >"$bin/sleep"
chmod 0755 "$bin"/*

# run_case <name> <exit status> <output line> [--unset-secrets] [VAR=value ...]
# Runs $subject, the script unless a mutation control swaps it. Defaults: the
# cluster names the separate path and both secrets are set.
subject=$script
run_case() {
  local name=$1 want_status=$2 want_output=$3 status=0
  shift 3
  local environment=(PATH="$bin:$PATH" HOME="$tmp" FAKE_DIR="$fake" REAL_JQ="$real_jq" FAKE_TOKEN="$token"
    FAKE_SHARED_ACCESS="$shared_access" FAKE_SHARED_SECRET="$shared_secret"
    FAKE_CLUSTER="$recovery_path" FAKE_BASE="$shared_path")
  if [[ ${1:-} == --unset-secrets ]]; then
    shift
  else
    environment+=(RECOVERY_R2_ACCESS_KEY_ID="$access" RECOVERY_R2_SECRET_ACCESS_KEY="$secret")
  fi
  rm -rf "$fake" "$tmp/work"
  mkdir -p "$fake"
  mkdir -m 0700 "$tmp/work"
  : >"$fake/trace"
  env -i "${environment[@]}" "$@" bash "$subject" "$tmp/work" >"$tmp/out" 2>&1 || status=$?
  [[ $status == "$want_status" ]] || fail "$name: exit $status, want $want_status: $(cat "$tmp/out")"
  [[ $(cat "$tmp/out") == "$want_output" ]] || fail "$name: printed '$(cat "$tmp/out")', want '$want_output'"
  # No value reaches a command line, the output, or a file left in the work dir.
  local value
  for value in "$access" "$secret" "$token" "$shared_access" "$shared_secret"; do
    if grep -qF -- "$value" "$fake/trace" "$tmp/out"; then
      fail "$name: a value reached a command line or the output"
    fi
    if grep -rqF -- "$value" "$tmp/work"; then
      fail "$name: a value was left in the work dir"
    fi
  done
  # A started forwarder is always stopped.
  if [[ -f $fake/forward.pid ]] && kill -0 "$(cat "$fake/forward.pid")" 2>/dev/null; then
    fail "$name: the port-forward is still running"
  fi
  ok "$name"
}
requests() { cat "$fake/requests" 2>/dev/null || true; }
never_written() {
  [[ -z $(requests) && ! -e $fake/annotated ]] || fail "$1: wrote to OpenBao or asked for a sync"
}

seeded="OPENBAO_RECOVERY_CREDENTIAL=SEEDED path=$key source=environment"
run_case 'cluster setting seeds the credential at its own key' 0 "$seeded"
[[ $(requests) == "POST $key"$'\n'"GET $key" ]] || fail "unexpected requests: $(requests)"
jq -e --arg access "$access" --arg secret "$secret" \
  '. == {data: {access_key_id: $access, secret_access_key: $secret}}' "$fake/stored.json" >/dev/null ||
  fail 'the stored body is not exactly the credential'
[[ -e $fake/annotated ]] || fail 'External Secrets was not asked to sync'

run_case 'base setting applies when the cluster sets none' 0 "$seeded" FAKE_CLUSTER= FAKE_BASE="$recovery_path"
[[ $(requests) == "POST $key"$'\n'"GET $key" ]] || fail "unexpected requests: $(requests)"

run_case 'another separate setting still writes only the own key' 0 "$seeded" FAKE_CLUSTER=infrastructure/backup/other-r2
[[ $(requests) == "POST $key"$'\n'"GET $key" ]] || fail "unexpected requests: $(requests)"

# shared_copied <name> [--unset-secrets] [VAR=value ...]: with the shared
# setting, the own key receives exactly the two fields of the shared credential
# the vault holds, never the environment's values.
seeded_shared="OPENBAO_RECOVERY_CREDENTIAL=SEEDED path=$key source=shared"
shared_copied() {
  local name=$1
  shift
  run_case "$name" 0 "$seeded_shared" "$@"
  [[ $(requests) == "GET $shared_path"$'\n'"POST $key"$'\n'"GET $key" ]] || fail "$name: unexpected requests: $(requests)"
  jq -e --arg access "$shared_access" --arg secret "$shared_secret" \
    '. == {data: {access_key_id: $access, secret_access_key: $secret}}' "$fake/stored.json" >/dev/null 2>&1 ||
    fail "$name: the stored body is not exactly the shared credential"
  [[ -e $fake/annotated ]] || fail "$name: External Secrets was not asked to sync"
}
# shared_refused <name> <FAKE_SHARED>: a shared credential that cannot be read,
# or does not have the shape of an R2 key, stores nothing, even with the
# environment's values at hand.
unverified() { printf 'OPENBAO_RECOVERY_CREDENTIAL=UNVERIFIED stage=%s' "$1"; }
shared_refused() {
  run_case "$1" 2 "$(unverified source)" FAKE_CLUSTER= FAKE_SHARED="$2"
  [[ $(requests) == "GET $shared_path" && ! -e $fake/stored.json && ! -e $fake/annotated ]] ||
    fail "$1: wrote to OpenBao or asked for a sync"
}
shared_copied 'shared default copies the shared credential, with the environment set' FAKE_CLUSTER=
shared_copied 'shared default copies the shared credential without secrets' --unset-secrets FAKE_CLUSTER=
shared_copied 'shared default copies the shared credential with empty secrets' \
  FAKE_CLUSTER= RECOVERY_R2_ACCESS_KEY_ID= RECOVERY_R2_SECRET_ACCESS_KEY=
shared_copied 'cluster naming the shared path copies it' FAKE_CLUSTER="$shared_path"
shared_refused 'an absent shared credential fails closed' missing
shared_refused 'a refused shared read fails closed' forbidden
shared_refused 'a shared credential without data fails closed' empty
shared_refused 'a shared credential missing a field fails closed' malformed
shared_refused 'a shared credential of the wrong shape fails closed' invalid

run_case 'empty access key fails closed' 2 "$(unverified input)" RECOVERY_R2_ACCESS_KEY_ID=
never_written 'empty access key'
run_case 'empty secret key fails closed' 2 "$(unverified input)" RECOVERY_R2_SECRET_ACCESS_KEY=
never_written 'empty secret key'
run_case 'unset secrets fail closed' 2 "$(unverified input)" --unset-secrets
never_written 'unset secrets'
run_case 'unreadable cluster settings fail closed' 2 "$(unverified configuration)" FAKE_FAIL_CONFIGMAP=variables-cluster
run_case 'unreadable base settings fail closed' 2 "$(unverified configuration)" FAKE_CLUSTER= FAKE_FAIL_CONFIGMAP=variables-base
run_case 'no setting at all fails closed' 2 "$(unverified configuration)" FAKE_CLUSTER= FAKE_BASE=
run_case 'a path that leaves its mount fails closed' 2 "$(unverified configuration)" FAKE_CLUSTER=infrastructure/../sys/policy
never_written 'path traversal'
run_case 'unreadable root token fails closed' 2 "$(unverified root-token)" FAKE_FAIL_TOKEN=1
run_case 'malformed root token fails closed' 2 "$(unverified root-token)" FAKE_TOKEN='s.bad token'
never_written 'malformed root token'
run_case 'a forwarder that exits fails closed' 2 "$(unverified connection)" FAKE_FORWARD_EXITS=1
run_case 'an unhealthy vault fails closed' 2 "$(unverified connection)" FAKE_UNHEALTHY=1
never_written 'unhealthy vault'
run_case 'a refused write fails closed' 2 "$(unverified store)" FAKE_STORE_STATUS=403
[[ ! -e $fake/annotated ]] || fail 'a refused write still asked for a sync'
run_case 'a differing readback fails closed' 2 "$(unverified readback)" FAKE_READBACK_DIFFERS=1
[[ ! -e $fake/annotated ]] || fail 'a differing readback still asked for a sync'
run_case 'a refused sync request fails closed' 2 "$(unverified resync)" FAKE_FAIL_ANNOTATE=1
for arguments in '' "$tmp/work extra" "$tmp/missing"; do
  status=0
  # shellcheck disable=SC2086 # the cases are whitespace-separated arguments
  env -i PATH="$bin:$PATH" HOME="$tmp" FAKE_DIR="$fake" bash "$script" $arguments >"$tmp/out" 2>&1 || status=$?
  [[ $status == 2 && $(cat "$tmp/out") == "$(unverified input)" ]] || fail "arguments '$arguments' did not fail closed"
done
ok 'a missing, extra or absent work dir fails closed'

# The shared checks against mutated copies of the script. Each runs in a
# subshell, where a failed check ends only that subshell; an unmutated copy
# must pass the same checks, so a rejection comes from the mutation alone.
shared_checks() {
  shared_copied 'shared copy' FAKE_CLUSTER=
  shared_refused 'shared shape' invalid
}
cp "$script" "$tmp/subject.sh"
(subject="$tmp/subject.sh" && shared_checks) >/dev/null 2>&1 || fail 'the shared checks reject an unmutated copy'
script_mutation() {
  local name=$1 expression=$2
  sed "$expression" "$script" >"$tmp/subject.sh"
  if cmp -s "$script" "$tmp/subject.sh"; then
    fail "$name: the mutation changed nothing"
  fi
  if (subject="$tmp/subject.sh" && shared_checks) >/dev/null 2>&1; then
    fail "$name: the shared checks accepted a mutated script"
  fi
  ok "shared checks reject: $name"
}
script_mutation 'the sync request uses kubectl'\''s field manager' 's/ --field-manager=dr-resync//'
# shellcheck disable=SC2016 # literal script text, not shell expansions
script_mutation 'the shared setting stores the environment'\''s values' \
  '/^  rm -f "\$work\/body\.json"$/d; s/^if \[\[ \$source == shared \]\]; then$/if false; then/'
# shellcheck disable=SC2016 # literal script text, not shell expansions
script_mutation 'the shared credential is stored unchecked' \
  '/^  stage=source$/,/^fi$/s/^  valid_body || fail$/  true/'

# The wiring: a rebuild that restores seeds the fresh vault before the restore
# waits on the ExternalSecret, and writes the current credential into the
# restored vault before Velero restores anything. A rebuild without a restore
# keeps its new vault, which the snapshot mirror and Velero's backup location
# read, and seeds it last, after the credential refresh and the final lock, so
# a failed seed cannot stop either. It first waits until no snapshot pod is
# pending or running, since one may have taken its snapshot before the lock and
# would then mirror it as the newest. The summary, which runs in every rebuild,
# reads the outcomes of that seed and that lock by their step ids to say what
# is left to do. The credential reaches only those steps'
# environments, the restore's, which opens the locked copy of OpenBao's keys
# with it, and the final lock's, which runs in every rebuild after the
# restore, and the fetch reads the recovery bucket.
wiring() {
  local file=$1
  local recovery_keys
  IFS= read -r recovery_keys <<'EXPRESSION'
${{ format('{0}{1}{2}', secrets.OPENBAO_RECOVERY_AGE_KEY_PQ, fromJSON('"\n"'), secrets.OPENBAO_RECOVERY_AGE_KEY) }}
EXPRESSION
  yq -o=json '.jobs.rebuild.steps' "$file" | jq -e --arg recovery_keys "$recovery_keys" '
    def where(f): [to_entries[] | select(.value | f) | .key];
    where((.run // "") | contains("bash scripts/seed-openbao-recovery-credential.sh")) as $calls |
    where(.id == "seed_recovery_credential") as $seed |
    where(.id == "reseed_recovery_credential") as $reseed |
    where(.id == "seed_new_vault_recovery_credential") as $fresh |
    where((.run // "") | contains("kubectl -n openbao wait externalsecret/vault-snapshot-r2")) as $wait |
    where((.name // "") == "💾 Restore the newest completed full Velero backup") as $velero |
    where((.run // "") | contains("bash scripts/lock-openbao-unseal-key.sh")) as $lock |
    where((.name // "") | startswith("🔑 Refresh CI deploy credentials")) as $refresh |
    where((.name // "") == "📋 Post-rebuild summary") as $summary |
    ($seed | length) == 1 and ($reseed | length) == 1 and ($fresh | length) == 1 and
    $calls == $seed + $reseed + $fresh and
    ($wait | length) == 1 and ($velero | length) == 1 and
    $seed[0] < $wait[0] and $wait[0] < $reseed[0] and $reseed[0] < $velero[0] and
    (.[$seed[0]] | .if == "${{ inputs.restore }}") and (.[$reseed[0]] | .if == "${{ inputs.restore }}") and
    (.[$fresh[0]] | .if == "${{ !inputs.restore }}" and
      ((.run | index("get pods -l app=vault-snapshot -o json")) as $wait_pods |
        (.run | index("if ! bash scripts/seed-openbao-recovery-credential.sh")) as $seed_call |
        $wait_pods != null and $seed_call != null and $wait_pods < $seed_call and
        (.run | contains("select(.status.phase != \"Succeeded\" and .status.phase != \"Failed\")")) and
        (.run | contains("deadline=$((SECONDS + 600))")))) and
    all(.[$seed[0]], .[$reseed[0]], .[$fresh[0]];
      .env == {RECOVERY_R2_ACCESS_KEY_ID: "${{ secrets.RECOVERY_R2_ACCESS_KEY_ID }}",
        RECOVERY_R2_SECRET_ACCESS_KEY: "${{ secrets.RECOVERY_R2_SECRET_ACCESS_KEY }}"} and
      (.run | startswith("set +x\n")) and (.run | contains("${{") | not) and
      (.run | contains("if ! bash scripts/seed-openbao-recovery-credential.sh \"$work\"; then\n"))) and
    (.[$wait[0]] | .if == "${{ inputs.restore }}" and
      .env == {RECOVERY_R2_ACCESS_KEY_ID: "${{ secrets.RECOVERY_R2_ACCESS_KEY_ID }}",
        RECOVERY_R2_SECRET_ACCESS_KEY: "${{ secrets.RECOVERY_R2_SECRET_ACCESS_KEY }}",
        OPENBAO_RECOVERY_AGE_KEY: $recovery_keys} and
      (.run | startswith("set +x\n")) and (.run | contains("${{") | not) and
      ([.run | scan("\\{\\.data\\.r2_recovery_bucket\\}")] | length) == 2 and
      (.run | contains("r2_bucket") | not)) and
    ($lock | length) == 1 and ($refresh | length) == 1 and $lock[0] > $refresh[0] and $refresh[0] > $wait[0] and
    $fresh[0] > $lock[0] and $velero[0] > $lock[0] and
    ($summary | length) == 1 and $summary[0] > $fresh[0] and
    (.[$summary[0]] | .if == "always()" and .env.RESTORED == "${{ inputs.restore }}" and
      .env.KEYS_LOCKED == "${{ steps.lock_rebuilt_vault_keys.outcome }}" and
      .env.NEW_VAULT_SEEDED == "${{ steps.seed_new_vault_recovery_credential.outcome }}") and
    (.[$lock[0]] | .id == "lock_rebuilt_vault_keys" and (has("if") | not) and
      .env == {RECOVERY_R2_ACCESS_KEY_ID: "${{ secrets.RECOVERY_R2_ACCESS_KEY_ID }}",
        RECOVERY_R2_SECRET_ACCESS_KEY: "${{ secrets.RECOVERY_R2_SECRET_ACCESS_KEY }}",
        OPENBAO_RECOVERY_AGE_KEY: $recovery_keys} and
      (.run | startswith("set +x\n")) and (.run | contains("${{") | not))
  ' >/dev/null 2>&1 || return 1
  [[ $(grep -o 'secrets\.RECOVERY_R2_' "$file" | wc -l | tr -d ' ') == 10 ]]
}
wiring "$workflow" || fail 'dr-rebuild.yaml: the seed step is missing, misplaced or widened'
ok 'dr-rebuild.yaml seeds the credential before the ExternalSecret wait'

# Each mutation is compared with an unmutated round trip through yq, which
# the check must still accept, so a rejection comes from the mutation alone.
yq '.' "$workflow" >"$tmp/roundtrip.yaml" || fail 'yq could not round-trip dr-rebuild.yaml'
wiring "$tmp/roundtrip.yaml" || fail 'the wiring check rejects an unmutated round trip'
mutate() {
  local name=$1 expression=$2
  yq "$expression" "$workflow" >"$tmp/mutated.yaml" || fail "$name: the mutation did not apply"
  if cmp -s "$tmp/roundtrip.yaml" "$tmp/mutated.yaml"; then
    fail "$name: the mutation changed nothing"
  fi
  if wiring "$tmp/mutated.yaml"; then
    fail "$name: the wiring check accepted a mutated workflow"
  fi
  ok "wiring check rejects: $name"
}
seed='.jobs.rebuild.steps[] | select(.id == "seed_recovery_credential")'
restore='.jobs.rebuild.steps[] | select(.name == "🔐 Restore OpenBao from the R2 snapshot mirror")'
mutate 'seed after the wait' \
  '.jobs.rebuild.steps |= ([.[] | select(.id != "seed_recovery_credential")] + [.[] | select(.id == "seed_recovery_credential")])'
mutate 'seed removed' 'del(.jobs.rebuild.steps[] | select(.id == "seed_recovery_credential"))'
mutate 'seed in every rebuild' "del($seed | .if)"
mutate 'secret interpolated into the shell' "($seed | .run) |= \"echo \\\"\${{ secrets.RECOVERY_R2_ACCESS_KEY_ID }}\\\"\\n\" + ."
mutate 'tracing left on' "($seed | .run) |= sub(\"set \\\\+x\\n\"; \"\")"
# shellcheck disable=SC2016 # a literal GitHub expression, not a shell one
mutate 'secret widened to the job' '.jobs.rebuild.env.RECOVERY_R2_ACCESS_KEY_ID = "${{ secrets.RECOVERY_R2_ACCESS_KEY_ID }}"'
reseed='.jobs.rebuild.steps[] | select(.id == "reseed_recovery_credential")'
mutate 'reseed removed' "del($reseed)"
mutate 'reseed before the OpenBao restore' \
  '.jobs.rebuild.steps |= ([.[] | select(.id == "reseed_recovery_credential")] + [.[] | select(.id != "reseed_recovery_credential")])'
mutate 'reseed after the Velero restore' \
  '.jobs.rebuild.steps |= ([.[] | select(.id != "reseed_recovery_credential")] + [.[] | select(.id == "reseed_recovery_credential")])'
mutate 'reseed without the restore condition' "del($reseed | .if)"
mutate 'reseed tracing left on' "($reseed | .run) |= sub(\"set \\\\+x\\n\"; \"\")"
fresh='.jobs.rebuild.steps[] | select(.id == "seed_new_vault_recovery_credential")'
mutate 'new-vault seed removed' "del($fresh)"
mutate 'new-vault seed before the final lock' \
  '.jobs.rebuild.steps |= ([.[] | select(.id == "seed_new_vault_recovery_credential")] + [.[] | select(.id != "seed_new_vault_recovery_credential")])'
mutate 'new-vault seed in every rebuild' "del($fresh | .if)"
mutate 'new-vault seed tracing left on' "($fresh | .run) |= sub(\"set \\\\+x\\n\"; \"\")"
mutate 'new-vault seed waits for other pods' \
  "($fresh | .run) |= sub(\"-l app=vault-snapshot\"; \"-l app=none\")"
mutate 'new-vault seed ignores pods in phase Unknown' \
  "($fresh | .run) |= sub(\" and .status.phase != \\\"Failed\\\"\"; \" and .status.phase != \\\"Failed\\\" and .status.phase != \\\"Unknown\\\"\")"
mutate 'new-vault seed waits by attempts, not time' \
  "($fresh | .run) |= sub(\"SECONDS \\\\+ 600\"; \"SECONDS + 1500\")"
mutate 'new-vault seed before the snapshot pod wait' \
  "($fresh | .run) |= sub(\"deadline=\"; \"if ! bash scripts/seed-openbao-recovery-credential.sh \\\"\\\$work\\\"; then exit 1; fi\\ndeadline=\")"
mutate 'Velero restore before the final lock' \
  '.jobs.rebuild.steps |= ([.[] | select(.name | test("^💾 Restore the newest|^🔑 Refresh CI deploy|^🔒 Lock the rebuilt|^🔑 Give the new OpenBao|^📋 Post-rebuild") | not)] +
    [.[] | select(.name | test("^💾 Restore the newest"))] + [.[] | select(.name | test("^🔑 Refresh CI deploy"))] +
    [.[] | select(.name | test("^🔒 Lock the rebuilt"))] + [.[] | select(.name | test("^🔑 Give the new OpenBao"))] +
    [.[] | select(.name | test("^📋 Post-rebuild"))])'
mutate 'a seed call in another step' \
  "(.jobs.rebuild.steps[] | select(.name == \"💾 Restore the newest completed full Velero backup\") | .run) |= . + \"bash scripts/seed-openbao-recovery-credential.sh \\\"\$work\\\"\\n\""
mutate 'fetch reads the shared bucket' "($restore | .run) |= sub(\"r2_recovery_bucket\"; \"r2_bucket\")"
mutate 'restore without the recovery key' "del($restore | .env.OPENBAO_RECOVERY_AGE_KEY)"
mutate 'restore tracing left on' "($restore | .run) |= sub(\"set \\\\+x\\n\"; \"\")"
lock='.jobs.rebuild.steps[] | select(.name == "🔒 Lock the rebuilt vault'"'"'s keys")'
mutate 'final lock removed' "del($lock)"
mutate 'final lock only after a restore' "($lock | .if) = \"\${{ inputs.restore }}\""
mutate 'final lock before the credential refresh' \
  '.jobs.rebuild.steps |= ([.[] | select(.name | test("^🔒 Lock the rebuilt|^🔑 Refresh CI deploy|^📋 Post-rebuild") | not)] +
    [.[] | select(.name | test("^🔒 Lock the rebuilt"))] + [.[] | select(.name | test("^🔑 Refresh CI deploy"))] +
    [.[] | select(.name | test("^📋 Post-rebuild"))])'
summary='.jobs.rebuild.steps[] | select(.name == "📋 Post-rebuild summary")'
mutate 'final lock without the id the summary reads' "del($lock | .id)"
# shellcheck disable=SC2016 # a literal GitHub expression, not a shell one
mutate 'summary reads another seed step' \
  "($summary | .env.NEW_VAULT_SEEDED) = \"\${{ steps.seed_recovery_credential.outcome }}\""
mutate 'summary reads no lock outcome' "del($summary | .env.KEYS_LOCKED)"
mutate 'summary only after a success' "del($summary | .if)"

printf 'PASS: %d seed-openbao-recovery-credential checks\n' "$passed"
