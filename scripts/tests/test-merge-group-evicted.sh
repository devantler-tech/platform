#!/usr/bin/env bash
#
# Pins scripts/merge-group-evicted.sh against a stub `gh` command that serves scripted
# queue states and check-run responses keyed by exact commit SHA.
#
# A state is "<PR state> <isInMergeQueue> <entry enqueuedAt|none> <queued entries> [<main tip SHA|none>]".

set -uo pipefail

repo_root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
script="$repo_root/scripts/merge-group-evicted.sh"
scratch="$(mktemp -d)"
trap 'rm -rf "$scratch"' EXIT

failures=0
assertions=0

[ -x "$script" ] || {
  printf 'FAIL: %s is not executable\n' "$script"
  exit 1
}
command -v jq >/dev/null || {
  printf 'FAIL: jq is required to exercise the check-run filter\n'
  exit 1
}

sha="$(printf 'c%.0s' {1..40})"
queue_ref="refs/heads/gh-readonly-queue/main/pr-3084-$sha"
evicted_sha="$(printf 'd%.0s' {1..40})"
main_sha="$(printf 'e%.0s' {1..40})"
unmerged_sha="$(printf 'f%.0s' {1..40})"
created="2026-09-25T10:00:00Z"
before="2026-09-25T09:59:00Z"
after="2026-09-25T10:05:00Z"

mkdir -p "$scratch/bin" "$scratch/checks"
cat >"$scratch/bin/gh" <<'EOF'
#!/usr/bin/env bash
printf 'gh %s\n' "$*" >>"$STUB_LOG"
if [ "$1 $2" = "api graphql" ]; then
  [ "${STUB_RC:-0}" = 0 ] || exit "$STUB_RC"
  calls=$(($(cat "$STUB_CALLS") + 1))
  printf '%s\n' "$calls" >"$STUB_CALLS"
  line="$(sed -n "${calls}p" "$STUB_STATES")"
  # Past the end of the script, keep repeating the last state.
  [ -n "$line" ] || line="$(tail -n 1 "$STUB_STATES")"
  printf '%s\n' "$line"
  exit 0
fi

if [ "$#" = 10 ] && [ "$1 $2 $3" = 'api --method GET' ] &&
  [[ "$4" =~ ^repos/devantler-tech/platform/commits/([0-9a-f]{40})/check-runs$ ]] &&
  [ "$5 $6" = '-f check_name=🚀 Deploy to Prod' ] && [ "$7 $8" = '-f filter=latest' ] && [ "$9" = --jq ]; then
  fixture="$STUB_CHECKS/${BASH_REMATCH[1]}.json"
  [ -f "$fixture" ] || exit 1
  exec jq -r "${10}" "$fixture"
fi

exit 99
EOF
chmod +x "$scratch/bin/gh"

write_check_run() {
  local commit="$1" started="$2" completed="$3"
  jq -nc --arg sha "$commit" --arg started "$started" --arg completed "$completed" '
    {total_count: 1, check_runs: [{head_sha: $sha, name: "🚀 Deploy to Prod", status: "completed",
      conclusion: "success", started_at: $started, completed_at: $completed, app: {slug: "github-actions"}}]}
  ' >"$scratch/checks/$commit.json"
}

# <label> <expected-rc> <expected-output> <expected-reads|-> <head ref> <created at> <stub rc> <state>...
run_case() {
  local label="$1" want_rc="$2" want_output="$3" want_reads="$4" ref="$5" at="$6" stub_rc="$7"
  shift 7
  local out rc got_output reads
  : >"$scratch/log"
  : >"$scratch/output"
  printf '0\n' >"$scratch/calls"
  printf '%s\n' "$@" >"$scratch/states"
  if out="$(PATH="$scratch/bin:$PATH" STUB_LOG="$scratch/log" STUB_STATES="$scratch/states" \
    STUB_CALLS="$scratch/calls" STUB_CHECKS="$scratch/checks" STUB_RC="$stub_rc" EVICTED_POLL_SECONDS=0 EVICTED_MAX_POLLS=5 \
    EVICTED_REPOSITORY=devantler-tech/platform EVICTED_HEAD_REF="$ref" EVICTED_GROUP_CREATED_AT="$at" \
    EVICTED_GROUP_SHA="$evicted_sha" GITHUB_OUTPUT="$scratch/output" "$script" 2>&1)"; then rc=0; else rc=$?; fi
  printf "%s\n" "$out" >"$scratch/stdout"
  got_output="$(cat "$scratch/output")"
  reads="$(cat "$scratch/calls")"

  assertions=$((assertions + 1))
  if [ "$rc" = "$want_rc" ] && [ "$got_output" = "$want_output" ] &&
    { [ "$want_reads" = - ] || [ "$reads" = "$want_reads" ]; }; then
    printf '  ok   %s (exit %s, output=%s, reads=%s)\n' "$label" "$rc" "${got_output:-<none>}" "$reads"
  else
    printf '  FAIL %s: expected exit %s, output=%s, reads=%s; got exit %s, output=%s, reads=%s:\n%s\n' \
      "$label" "$want_rc" "${want_output:-<none>}" "$want_reads" "$rc" "${got_output:-<none>}" "$reads" "$out"
    failures=$((failures + 1))
  fi
}

# <label> <fixed string the gh call log must contain>
logged() {
  assertions=$((assertions + 1))
  if grep -Fq -- "$2" "$scratch/log"; then
    printf '  ok   %s\n' "$1"
  else
    printf '  FAIL %s: gh was not called with %s:\n%s\n' "$1" "$2" "$(cat "$scratch/log")"
    failures=$((failures + 1))
  fi
}

# <label> <fixed string that must be absent from the gh call log>
not_logged() {
  assertions=$((assertions + 1))
  if grep -Fq -- "$2" "$scratch/log"; then
    printf '  FAIL %s: unexpected gh call containing %s:\n%s\n' "$1" "$2" "$(cat "$scratch/log")"
    failures=$((failures + 1))
  else
    printf '  ok   %s\n' "$1"
  fi
}

# <label> <fixed string the last run must have printed>
said() {
  assertions=$((assertions + 1))
  if grep -Fq -- "$2" "$scratch/stdout"; then
    printf '  ok   %s\n' "$1"
  else
    printf '  FAIL %s: output did not contain %s:\n%s\n' "$1" "$2" "$(cat "$scratch/stdout")"
    failures=$((failures + 1))
  fi
}

echo "merge-group-evicted:"
run_case "already merged is not evicted" 0 "evicted=false" 1 "$queue_ref" "$created" 0 \
  "MERGED false none 0"
logged "reads the PR number from the ref" "-F number=3084"
logged "reads the queue of the ref's base branch" "-f base=main"

# Finding: a single read right after the deploy is a snapshot. The PR can still time out
# before the required checks settle, so the original entry is polled to a terminal state.
run_case "still queued is polled until it merges" 0 "evicted=false" 3 "$queue_ref" "$created" 0 \
  "OPEN true $before 1" "OPEN true $before 1" "MERGED false none 0"
run_case "still queued is polled until it leaves" 0 "evicted=true" 2 "$queue_ref" "$created" 0 \
  "OPEN true $before 1" "OPEN false none 0"
run_case "an entry enqueued at the group's creation is the original" 0 "evicted=false" 2 "$queue_ref" "$created" 0 \
  "OPEN true $created 1" "MERGED false none 0"
run_case "still queued past the bound writes nothing" 1 "" 5 "$queue_ref" "$created" 0 \
  "OPEN true $before 1"
# Finding (#5014): the bound ends in two different states, and the failure must say which.
said "still queued past the bound names its own entry" "own queue entry was still queued after 5 reads (last read: 1 entries queued)"

# Finding: after a dequeue and re-enqueue, isInMergeQueue is true for the REPLACEMENT entry.
# This group has left; the answer waits for the replacement's outcome.
run_case "a re-enqueued PR that then merges is not evicted" 0 "evicted=false" 2 "$queue_ref" "$created" 0 \
  "OPEN true $after 1" "MERGED false none 0"
run_case "a re-enqueued PR whose replacement also leaves is evicted" 0 "evicted=true" 2 "$queue_ref" "$created" 0 \
  "OPEN true $after 1" "OPEN false none 0"

# Finding: a later group's deploy can precede the heal in the prod-deploy queue, and
# restoring main would publish main without that group's change. Finding: deferring to any
# queued group is not safe either, because a docs-only group never deploys. So the answer
# waits until the queue drains, when main holds every group that merged.
run_case "left with other groups queued waits for the queue to drain" 0 "evicted=true" 3 "$queue_ref" "$created" 0 \
  "OPEN false none 2" "OPEN false none 1" "OPEN false none 0"
run_case "left with a queue that never drains writes nothing" 1 "" 5 "$queue_ref" "$created" 0 \
  "OPEN false none 1"
said "left with a queue that never drains names the drain wait" "left the merge queue (OPEN, no longer queued), but the queue had not drained after 5 reads (last read: 1 entries queued)"
said "left with a queue that never drains says main was not restored" "main was not restored"
run_case "re-enqueued with a queue that never drains writes nothing" 1 "" 5 "$queue_ref" "$created" 0 \
  "OPEN true $after 3" "OPEN true $after 2"
said "re-enqueued past the bound names the re-enqueue and last count" "left the merge queue (re-enqueued at $after, after this merge group was created at $created), but the queue had not drained after 5 reads (last read: 2 entries queued)"
run_case "left with nothing queued is evicted" 0 "evicted=true" 1 "$queue_ref" "$created" 0 \
  "OPEN false none 0"
run_case "closed with nothing queued is evicted" 0 "evicted=true" 1 "$queue_ref" "$created" 0 \
  "CLOSED false none 0"

run_case "failed read writes nothing" 1 "" 0 "$queue_ref" "$created" 1 "OPEN false none 0"
run_case "missing PR writes nothing" 1 "" 1 "$queue_ref" "$created" 0 "null null none none"
run_case "missing queue count writes nothing" 1 "" 1 "$queue_ref" "$created" 0 "OPEN false none none"
run_case "unknown state writes nothing" 1 "" 1 "$queue_ref" "$created" 0 "OPEN maybe none 0"
run_case "queued without an entry time writes nothing" 1 "" 1 "$queue_ref" "$created" 0 "OPEN true none 1"
run_case "non-queue ref writes nothing" 1 "" 0 "refs/heads/main" "$created" 0 "OPEN false none 0"
run_case "short head sha is refused" 1 "" 0 "refs/heads/gh-readonly-queue/main/pr-3084-abc123" "$created" 0 \
  "OPEN false none 0"
run_case "PR number zero is refused" 1 "" 0 "refs/heads/gh-readonly-queue/main/pr-0-$sha" "$created" 0 \
  "OPEN false none 0"
run_case "non-UTC group time is refused" 1 "" 0 "$queue_ref" "2026-09-25T12:00:00+02:00" 0 "OPEN false none 0"
run_case "+00:00 group time is read as UTC" 0 "evicted=true" 2 "$queue_ref" "2026-09-25T10:00:00+00:00" 0 \
  "OPEN true $after 1" "OPEN false none 0"
run_case "base branch with a slash" 0 "evicted=true" 1 "refs/heads/gh-readonly-queue/release/v1/pr-42-$sha" \
  "$created" 0 "OPEN false none 0"
logged "reads the queue of a slashed base branch" "-f base=release/v1"

evicted_completed="2026-09-25T10:02:00Z"
later_started="2026-09-25T10:03:00Z"
later_completed="2026-09-25T10:04:00Z"
write_check_run "$evicted_sha" "2026-09-25T10:01:00Z" "$evicted_completed"
write_check_run "$main_sha" "$later_started" "$later_completed"
cp "$scratch/checks/$main_sha.json" "$scratch/main-success.json"

run_case "main's exact SHA deployed later while other entries are queued" 0 "evicted=false" 1 "$queue_ref" "$created" 0 \
  "OPEN false none 2 $main_sha"
logged "reads the protected main ref from the queue snapshot" "-f ref=refs/heads/main"
logged "reads the exact merge-group commit's check" "/commits/$evicted_sha/check-runs"
logged "reads the exact protected main tip's check" "/commits/$main_sha/check-runs"
not_logged "does not look up the PR head embedded in the queue ref" "/commits/$sha/check-runs"

run_case "the original entry must leave before a later deploy can settle the watch" 0 "evicted=false" 2 "$queue_ref" "$created" 0 \
  "OPEN true $before 2 $main_sha" "MERGED false none 1 $main_sha"
not_logged "does not look up receipts while the original entry is queued or merged" "/check-runs"
run_case "drained queue restores main without looking up receipts" 0 "evicted=true" 1 "$queue_ref" "$created" 0 \
  "OPEN false none 0 $main_sha"
not_logged "does not look up receipts when the queue drains" "/check-runs"

printf '%s\n' '{"total_count":0,"check_runs":[]}' >"$scratch/checks/$main_sha.json"
run_case "docs-only main tip still waits for the queue to drain" 0 "evicted=true" 2 "$queue_ref" "$created" 0 \
  "OPEN false none 1 $main_sha" "OPEN false none 0 $main_sha"

write_check_run "$unmerged_sha" "$later_started" "$later_completed"
run_case "a successful deploy cannot settle the watch before its exact SHA reaches main" \
  0 "evicted=false" 2 "$queue_ref" "$created" 0 "OPEN false none 2 $main_sha" "OPEN false none 1 $unmerged_sha"
run_case "with no main tip, the watch times out despite a speculative deployment" 1 "" 5 "$queue_ref" "$created" 0 \
  "OPEN false none 1 none"
not_logged "does not look up the speculative deployment without its commit on main" "/commits/$unmerged_sha/check-runs"

write_check_run "$main_sha" "2026-09-25T10:01:30Z" "$later_completed"
run_case "main's deploy started before the evicted deploy finished" 0 "evicted=true" 2 "$queue_ref" "$created" 0 \
  "OPEN false none 1 $main_sha" "OPEN false none 0 $main_sha"
write_check_run "$main_sha" "$evicted_completed" "$later_completed"
run_case "main's deploy must start strictly after the evicted deploy finished" 1 "" 5 "$queue_ref" "$created" 0 \
  "OPEN false none 1 $main_sha"

jq --arg sha "$unmerged_sha" '.check_runs[0].head_sha = $sha' "$scratch/main-success.json" >"$scratch/checks/$main_sha.json"
run_case "successful receipt for an unrelated SHA still waits for the queue to drain" \
  0 "evicted=true" 2 "$queue_ref" "$created" 0 "OPEN false none 1 $main_sha" "OPEN false none 0 $main_sha"
jq '.check_runs[0].conclusion = "failure"' "$scratch/main-success.json" >"$scratch/checks/$main_sha.json"
run_case "failed deploy for the exact main tip still waits for the queue to drain" \
  0 "evicted=true" 2 "$queue_ref" "$created" 0 "OPEN false none 1 $main_sha" "OPEN false none 0 $main_sha"
jq '.check_runs[0].app.slug = "some-other-app"' "$scratch/main-success.json" >"$scratch/checks/$main_sha.json"
run_case "a same-named check from another app still waits for the queue to drain" \
  0 "evicted=true" 2 "$queue_ref" "$created" 0 "OPEN false none 1 $main_sha" "OPEN false none 0 $main_sha"
jq '.total_count = 2 | .check_runs += .check_runs' "$scratch/main-success.json" >"$scratch/checks/$main_sha.json"
run_case "duplicate checks for the exact main tip still wait for the queue to drain" \
  0 "evicted=true" 2 "$queue_ref" "$created" 0 "OPEN false none 1 $main_sha" "OPEN false none 0 $main_sha"
rm "$scratch/checks/$main_sha.json"
run_case "unavailable check read leaves the existing timeout in place" 1 "" 5 "$queue_ref" "$created" 0 \
  "OPEN false none 1 $main_sha"
said "unavailable check read still reports the drain timeout" "the queue had not drained after 5 reads"
cp "$scratch/main-success.json" "$scratch/checks/$main_sha.json"
rm "$scratch/checks/$evicted_sha.json"
run_case "a successful main deploy cannot settle the watch without the evicted group's receipt" \
  0 "evicted=true" 2 "$queue_ref" "$created" 0 "OPEN false none 1 $main_sha" "OPEN false none 0 $main_sha"

echo "merge-group-evicted: $assertions assertions, $failures failed"
[ "$failures" = 0 ]
