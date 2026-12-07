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
# Fake kubectl: `get` serves before.json until something is annotated, and for
# the first FAKE_LAG (default 2) gets after that, as External Secrets takes a
# while to sync; then after.json. `annotate` records its arguments.
set -euo pipefail
[[ "$1 $2" == "-n velero" ]] || { echo "unexpected namespace: $*" >&2; exit 9; }
case "$3" in
  get)
    [[ "$4 $5 $6" == "externalsecrets.external-secrets.io -o json" ]] || { echo "unexpected get: $*" >&2; exit 9; }
    [[ -e "$FAKE_DIR/get-fails" ]] && exit 1
    if [[ -e "$FAKE_DIR/annotated" ]]; then
      seen=$(($(cat "$FAKE_DIR/gets-after" 2>/dev/null || echo 0) + 1))
      echo "$seen" >"$FAKE_DIR/gets-after"
      if ((seen > ${FAKE_LAG:-2})); then cat "$FAKE_DIR/after.json"; else cat "$FAKE_DIR/before.json"; fi
    else
      cat "$FAKE_DIR/before.json"
    fi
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
# es <name> <refreshInterval|-> <refreshPolicy|-> <syncedResourceVersion> <force-sync|-> <Ready status> [store|extract|generator]
# The last argument says where its value comes from: a store key (data), a
# store extract (dataFrom) or a generator (dataFrom); none when omitted.
es() {
  jq -n --arg name "$1" --arg interval "$2" --arg policy "$3" --arg synced "$4" --arg annotation "$5" --arg ready "$6" \
    --arg source "${7:--}" '
    {metadata: ({name: $name, namespace: "velero"} +
       (if $annotation == "-" then {} else {annotations: {"force-sync": $annotation}} end)),
     spec: ((if $interval == "-" then {} else {refreshInterval: $interval} end) +
            (if $policy == "-" then {} else {refreshPolicy: $policy} end) +
            ({store: {data: [{secretKey: "value", remoteRef: {key: "some/key"}}]},
              extract: {dataFrom: [{extract: {key: "some/key"}}]},
              generator: {dataFrom: [{sourceRef: {generatorRef: {kind: "Password", name: "generated"}}}]}}[$source] // {})),
     status: {syncedResourceVersion: $synced, refreshTime: "2026-12-07T06:00:00Z",
              conditions: [{type: "Ready", status: $ready}]}}'
}
list() { jq -s '{apiVersion: "v1", kind: "List", items: .}'; }

# run <case> <script> -> sets status and output; RESYNC_* keep the wait short.
run() {
  local dir="$tmp/$1"
  output="$(cd "$dir" && FAKE_DIR="$dir" PATH="$tmp/bin:$PATH" RESYNC_ATTEMPTS=4 RESYNC_INTERVAL=0 \
    bash "$2" "$token" 2>&1)" && status=0 || status=$?
}
setup() {
  local dir="$tmp/$1"
  mkdir -p "$dir"
  rm -f "$dir/annotated" "$dir/annotate.log" "$dir/annotate-fails" "$dir/get-fails" "$dir/gets-after"
  printf '%s\n' "$2" | list >"$dir/before.json"
  printf '%s\n' "$3" | list >"$dir/after.json"
}

# The location's credential refreshes hourly; the generated password syncs
# once, and one more is CreatedOnce. Only the first is annotated and waited on.
before_ok="$(
  es velero-r2-credentials 1h - 1-aaa 2026-12-07T05:00:00Z True
  es generated-velero-repository 0 - 1-bbb 2026-12-07T05:00:00Z True generator
  es once - CreatedOnce 1-ccc - True
)"
after_ok="$(
  es velero-r2-credentials 1h - 1-ddd "$token" True
  es generated-velero-repository 0 - 1-bbb 2026-12-07T05:00:00Z True generator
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
  es generated-velero-repository 0 - 1-bbb - True generator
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
expect_failure vanished "$before_ok" "$(es generated-velero-repository 0 - 1-bbb - True generator)" 'it disappeared'
expect_failure only-one-shot "$one_shot" '' 'nothing in the namespace refreshes'
expect_failure empty '' '' 'the namespace has no ExternalSecret'
expect_failure annotate-error "$before_ok" "$after_ok" 'the annotation is refused' annotate-fails
expect_failure list-error "$before_ok" "$after_ok" 'the ExternalSecrets cannot be listed' get-fails
[[ ! -e "$tmp/only-one-shot/annotate.log" ]] || fail 'nothing may be annotated when nothing refreshes'
ok 'annotates nothing when nothing refreshes'
[[ "$output" == *"Could not list the ExternalSecrets in velero."* && ! -e "$tmp/list-error/annotate.log" ]] ||
  fail "a failed list must say so and annotate nothing: $output"
ok 'says a failed list is a failed list'

# External Secrets takes a while to sync: the passing case polled past the two
# gets that still showed the earlier state.
[[ "$(cat "$tmp/synced/gets-after")" == 3 ]] || fail 'the passing case must have polled until the sync showed'
ok 'keeps polling until External Secrets has synced'

# A one-shot ExternalSecret that already synced from a store (a key or an
# extract) keeps what it read, which can be the fresh vault's value, so the
# call fails before it annotates anything. A generator's value is its own.
stale_key="$(
  es velero-r2-credentials 1h - 1-aaa - True
  es copied-once - CreatedOnce 1-ggg - True store
)"
stale_extract="$(
  es velero-r2-credentials 1h - 1-aaa - True
  es extracted-once 0 - 1-ggg - True extract
)"
for case in stale-key:"$stale_key" stale-extract:"$stale_extract"; do
  setup "${case%%:*}" "${case#*:}" "${case#*:}"
  run "${case%%:*}" "$script"
  [[ $status != 0 && ! -e "$tmp/${case%%:*}/annotate.log" && "$output" == *"read a store but never sync again"* ]] ||
    fail "a one-shot ExternalSecret that synced from a store must fail the call before any annotation (${case%%:*}): $output"
done
ok 'fails before annotating when a one-shot ExternalSecret synced from a store key or extract'

# A one-shot ExternalSecret that never synced syncs once, from the restored
# vault, even one that reads a store: the call waits until it has synced and is
# Ready, and does not annotate it.
before_first="$(
  es velero-r2-credentials 1h - 1-aaa - True
  es first-sync 0 - '' - False store
)"
after_first="$(
  es velero-r2-credentials 1h - 1-ddd "$token" True
  es first-sync 0 - 1-hhh - True store
)"
not_ready_first="$(
  es velero-r2-credentials 1h - 1-ddd "$token" True
  es first-sync 0 - 1-hhh - False store
)"
unsynced_first="$(
  es velero-r2-credentials 1h - 1-ddd "$token" True
  es first-sync 0 - '' - True store
)"
setup first-sync "$before_first" "$after_first"
run first-sync "$script"
[[ $status == 0 && "$(cat "$tmp/first-sync/annotate.log")" == "$annotation" && "$output" == *"synced-once=first-sync"* ]] ||
  fail "a one-shot ExternalSecret that never synced must be waited for, not annotated: $output"
ok 'waits for a one-shot ExternalSecret that never synced, without annotating it'
expect_failure first-sync-not-ready "$before_first" "$not_ready_first" 'a one-shot ExternalSecret synced for the first time but is not Ready'
expect_failure first-sync-unsynced "$before_first" "$unsynced_first" 'a one-shot ExternalSecret that never synced reports Ready'

# Every ExternalSecret that refreshes must sync again, not just one of them.
before_two="$(
  es velero-r2-credentials 1h - 1-aaa - True
  es velero-repo-credentials 1h - 1-iii - True
)"
after_two="$(
  es velero-r2-credentials 1h - 1-ddd "$token" True
  es velero-repo-credentials 1h - 1-jjj "$token" True
)"
one_of_two="$(
  es velero-r2-credentials 1h - 1-ddd "$token" True
  es velero-repo-credentials 1h - 1-iii "$token" True
)"
setup two "$before_two" "$after_two"
run two "$script"
[[ $status == 0 && "$(wc -l <"$tmp/two/annotate.log" | tr -d ' ')" == 2 ]] ||
  fail "two ExternalSecrets that refresh must both be annotated and pass once both synced: $output"
ok 'annotates and waits for every ExternalSecret that refreshes'
expect_failure one-of-two "$before_two" "$one_of_two" 'only one of two ExternalSecrets that refresh synced again'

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
  setup "m-$1-stale" "$stale_key" "$stale_key"
  run "m-$1-stale" "$copy"
  [[ $status != 0 && ! -e "$tmp/m-$1-stale/annotate.log" ]] || survived=false
  setup "m-$1-first" "$before_first" "$after_first"
  run "m-$1-first" "$copy"
  [[ $status == 0 ]] || survived=false
  for case in first-not-ready:"$not_ready_first" first-unsynced:"$unsynced_first"; do
    setup "m-$1-${case%%:*}" "$before_first" "${case#*:}"
    run "m-$1-${case%%:*}" "$copy"
    [[ $status != 0 ]] || survived=false
  done
  setup "m-$1-one-of-two" "$before_two" "$one_of_two"
  run "m-$1-one-of-two" "$copy"
  [[ $status != 0 ]] || survived=false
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
  mutant no-retry 's/attempts="\$\{RESYNC_ATTEMPTS:-60\}"/attempts=1/'
  mutant stale-accepted 's/if \[\[ -n "\$stale" \]\]; then/if false; then/'
  mutant generator-is-store 's/; \.sourceRef\.generatorRef == null\)/; true)/'
  mutant first-sync-not-waited 's/--argjson pending "\$pending"/--argjson pending "[]"/'
  mutant any-resynced 's/\(\$before \| to_entries \| all\(/(\$before | to_entries | any(/'
  mutant first-sync-ready-dropped 's/(\(\$es != null\) and \(\(\$es\.status\.syncedResourceVersion \/\/ ""\) != ""\)) and any\(\$es\.status\.conditions\[\]\?; \.type == "Ready" and \.status == "True"\)/$1/'
  mutant first-sync-hash-dropped 's/\(\$es != null\) and \(\(\$es\.status\.syncedResourceVersion \/\/ ""\) != ""\) and any/(\$es != null) and any/'
  mutant never-synced-is-stale 's/  select\(\(\.status\.syncedResourceVersion \/\/ ""\) != ""\) \|\n//'
}

printf 'PASS: %d resync-velero-external-secrets checks\n' "$passed"
