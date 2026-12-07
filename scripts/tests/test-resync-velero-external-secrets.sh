#!/usr/bin/env bash
# Offline controls for scripts/resync-velero-external-secrets.sh.
#
# The script runs unchanged against a fake kubectl that serves one list of
# ExternalSecrets before any annotation and another after it, and records every
# annotation. It must annotate only ExternalSecrets that refresh, succeed only
# when each of them carries this call's value, has a new synced hash and is
# Ready, and fail closed otherwise. Mutated copies of the script prove the
# checks are not vacuous.
set -euo pipefail

root_dir="$(CDPATH='' cd -- "$(dirname -- "${BASH_SOURCE[0]}")/../.." && pwd)"
readonly script="$root_dir/scripts/resync-velero-external-secrets.sh"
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
command -v jq >/dev/null 2>&1 || fail 'jq is required'

mkdir -p "$tmp/bin"
cat >"$tmp/bin/kubectl" <<'FAKE'
#!/usr/bin/env bash
# Fake kubectl: `get` serves before.json until something is annotated, then
# after.json; `annotate` records its arguments.
set -euo pipefail
[[ "$1 $2" == "-n velero" ]] || { echo "unexpected namespace: $*" >&2; exit 9; }
case "$3" in
  get)
    [[ "$4 $5 $6" == "externalsecrets.external-secrets.io -o json" ]] || { echo "unexpected get: $*" >&2; exit 9; }
    [[ -e "$FAKE_DIR/get-fails" ]] && exit 1
    if [[ -e "$FAKE_DIR/annotated" ]]; then cat "$FAKE_DIR/after.json"; else cat "$FAKE_DIR/before.json"; fi
    ;;
  annotate)
    [[ -e "$FAKE_DIR/annotate-fails" ]] && exit 1
    printf '%s\n' "${*:4}" >>"$FAKE_DIR/annotate.log"
    : >"$FAKE_DIR/annotated"
    ;;
  *) echo "unexpected kubectl call: $*" >&2; exit 9 ;;
esac
FAKE
chmod +x "$tmp/bin/kubectl"

readonly token='velero-restore-123-1'
# es <name> <refreshInterval|-> <refreshPolicy|-> <syncedResourceVersion> <force-sync|-> <Ready status>
es() {
  jq -n --arg name "$1" --arg interval "$2" --arg policy "$3" --arg synced "$4" --arg annotation "$5" --arg ready "$6" '
    {metadata: ({name: $name, namespace: "velero"} +
       (if $annotation == "-" then {} else {annotations: {"force-sync": $annotation}} end)),
     spec: ((if $interval == "-" then {} else {refreshInterval: $interval} end) +
            (if $policy == "-" then {} else {refreshPolicy: $policy} end)),
     status: {syncedResourceVersion: $synced, refreshTime: "2026-12-07T06:00:00Z",
              conditions: [{type: "Ready", status: $ready}]}}'
}
list() { jq -s '{apiVersion: "v1", kind: "List", items: .}'; }

# run <case> <script> -> sets status and output; RESYNC_* keep the wait short.
run() {
  local dir="$tmp/$1"
  output="$(cd "$dir" && FAKE_DIR="$dir" PATH="$tmp/bin:$PATH" RESYNC_ATTEMPTS=2 RESYNC_INTERVAL=0 \
    bash "$2" "$token" 2>&1)" && status=0 || status=$?
}
setup() {
  local dir="$tmp/$1"
  mkdir -p "$dir"
  rm -f "$dir/annotated" "$dir/annotate.log" "$dir/annotate-fails" "$dir/get-fails"
  printf '%s\n' "$2" | list >"$dir/before.json"
  printf '%s\n' "$3" | list >"$dir/after.json"
}

# The location's credential refreshes hourly; the generated password syncs
# once, and one more is CreatedOnce. Only the first is annotated and waited on.
before_ok="$(
  es velero-r2-credentials 1h - 1-aaa 2026-12-07T05:00:00Z True
  es generated-velero-repository 0 - 1-bbb 2026-12-07T05:00:00Z True
  es once - CreatedOnce 1-ccc - True
)"
after_ok="$(
  es velero-r2-credentials 1h - 1-ddd "$token" True
  es generated-velero-repository 0 - 1-bbb 2026-12-07T05:00:00Z True
  es once - CreatedOnce 1-ccc - True
)"

readonly annotation="externalsecrets.external-secrets.io velero-r2-credentials force-sync=$token --overwrite --field-manager=dr-resync"
setup synced "$before_ok" "$after_ok"
run synced "$script"
[[ $status == 0 ]] || fail "a resynced, Ready location credential must pass: $output"
[[ "$output" == *"RESYNCED namespace=velero externalsecrets=velero-r2-credentials"* ]] || fail "the result line must name what was resynced: $output"
[[ "$(cat "$tmp/synced/annotate.log")" == "$annotation" ]] ||
  fail 'only the ExternalSecret that refreshes may be annotated, with this call'"'"'s value and its own field manager'
ok 'annotates only what refreshes, under its own field manager, and passes once it synced again and is Ready'

# A default (unset) refresh interval refreshes too.
setup default-interval "$(es velero-repo-credentials - - 1-aaa - True)" "$(es velero-repo-credentials - - 1-eee "$token" True)"
run default-interval "$script"
[[ $status == 0 && -s "$tmp/default-interval/annotate.log" ]] || fail "an ExternalSecret with the default interval must be resynced: $output"
ok 'resyncs an ExternalSecret with the default refresh interval'

# OnChange syncs on every change, even with a zero interval.
before_onchange="$(es velero-onchange 0 OnChange 1-aaa - True)"
after_onchange="$(es velero-onchange 0 OnChange 1-fff "$token" True)"
setup onchange "$before_onchange" "$after_onchange"
run onchange "$script"
[[ $status == 0 && -s "$tmp/onchange/annotate.log" ]] || fail "an OnChange ExternalSecret with a zero interval must be resynced: $output"
ok 'resyncs an OnChange ExternalSecret whatever its interval'

# Nothing here syncs again: zero intervals in several spellings, a negative one,
# and CreatedOnce whatever its interval.
one_shot="$(
  es generated-velero-repository 0 - 1-bbb - True
  es g2 0s - 1-x - True
  es g3 0m0s Periodic 1-y - True
  es g4 -1h - 1-z - True
  es g5 1h CreatedOnce 1-w - True
)"

expect_failure() { # <case> <before> <after> <message> [annotate-fails|get-fails]
  setup "$1" "$2" "$3"
  [[ -n "${5:-}" ]] && : >"$tmp/$1/$5"
  run "$1" "$script"
  [[ $status != 0 ]] || fail "$4 was accepted: $output"
  ok "fails when $4"
}
expect_failure not-synced "$before_ok" "$before_ok" 'the annotation never lands'
expect_failure annotated-not-synced "$before_ok" "$(es velero-r2-credentials 1h - 1-aaa "$token" True)" 'it carries the value but never synced again'
expect_failure not-ready "$before_ok" "$(es velero-r2-credentials 1h - 1-ddd "$token" False)" 'it synced but is not Ready'
expect_failure other-value "$before_ok" "$(es velero-r2-credentials 1h - 1-ddd other-value True)" 'it carries another call'"'"'s value'
expect_failure vanished "$before_ok" "$(es generated-velero-repository 0 - 1-bbb - True)" 'it disappeared'
expect_failure only-one-shot "$one_shot" '' 'nothing in the namespace refreshes'
expect_failure empty '' '' 'the namespace has no ExternalSecret'
expect_failure annotate-error "$before_ok" "$after_ok" 'the annotation is refused' annotate-fails
expect_failure list-error "$before_ok" "$after_ok" 'the ExternalSecrets cannot be listed' get-fails
[[ ! -e "$tmp/only-one-shot/annotate.log" ]] || fail 'nothing may be annotated when nothing refreshes'
ok 'annotates nothing when nothing refreshes'
[[ "$output" == *"Could not list the ExternalSecrets in velero."* && ! -e "$tmp/list-error/annotate.log" ]] ||
  fail "a failed list must say so and annotate nothing: $output"
ok 'says a failed list is a failed list'

# Mutations of the script must each fail a control above.
mutant() { # <name> <perl substitution>
  local copy="$tmp/mutant-$1.sh"
  perl -0pe "$2" "$script" >"$copy"
  cmp -s "$script" "$copy" && fail "mutation $1 did not change the script"
  local survived=true
  setup "m-$1-ok" "$before_ok" "$after_ok"
  run "m-$1-ok" "$copy"
  if [[ $status != 0 || "$(cat "$tmp/m-$1-ok/annotate.log" 2>/dev/null)" != "$annotation" ]]; then
    survived=false
  fi
  setup "m-$1-onchange" "$before_onchange" "$after_onchange"
  run "m-$1-onchange" "$copy"
  [[ $status == 0 ]] || survived=false
  for case in not-synced:"$before_ok" annotated-not-synced:"$(es velero-r2-credentials 1h - 1-aaa "$token" True)" \
    not-ready:"$(es velero-r2-credentials 1h - 1-ddd "$token" False)" \
    other-value:"$(es velero-r2-credentials 1h - 1-ddd other-value True)"; do
    setup "m-$1-${case%%:*}" "$before_ok" "${case#*:}"
    run "m-$1-${case%%:*}" "$copy"
    [[ $status != 0 ]] || survived=false
  done
  setup "m-$1-one-shot" "$one_shot" ''
  run "m-$1-one-shot" "$copy"
  [[ $status != 0 && ! -e "$tmp/m-$1-one-shot/annotate.log" ]] || survived=false
  [[ $survived == false ]] || fail "mutation $1 survived every control"
  ok "mutation $1 is caught"
}
# The perl programs are literal: nothing in them is for the shell to expand.
# shellcheck disable=SC2016
{
  mutant no-hash-check 's/\(\(\$es.status.syncedResourceVersion \/\/ ""\) != .value\) and\n//'
  mutant no-ready-check 's/ and\n\s*any\(\$es.status.conditions\[\]\?; .type == "Ready" and .status == "True"\)//'
  mutant no-token-check 's/\(\(\$es.metadata.annotations\["force-sync"\] \/\/ ""\) == \$token\) and\n//'
  mutant zero-interval-kept 's/\^0\$\|//'
  mutant negative-interval-kept 's/"\^-\|/"/'
  mutant compound-zero-kept 's/test\("[^"]*"\)/test("^[0.]+[a-z]*\$")/'
  mutant created-once-kept 's/\$policy != "CreatedOnce" and/true and/'
  mutant on-change-dropped 's/\$policy == "OnChange" or //'
  mutant kubectl-field-manager 's/ --field-manager=dr-resync//'
  mutant empty-accepted 's/select\(length > 0\) \| from_entries/from_entries/'
  mutant success-on-timeout 's/(echo "::error::Not every ExternalSecret.*\n)exit 1/${1}exit 0/'
}

printf 'PASS: %d resync-velero-external-secrets checks\n' "$passed"
