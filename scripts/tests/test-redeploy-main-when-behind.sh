#!/usr/bin/env bash
#
# Tests scripts/redeploy-main-when-behind.sh against a stub GitHub API and a stale checkout.
#
# The stub run list answers from a sequence of snapshots: the first call is the list
# before any dispatch, later calls are the lists seen while waiting for the new run.

set -uo pipefail

repo_root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
script="$repo_root/scripts/redeploy-main-when-behind.sh"
scratch="$(mktemp -d)"
trap 'rm -rf "$scratch"' EXIT

failures=0
assertions=0

[ -x "$script" ] || {
  printf 'FAIL: %s is not executable\n' "$script"
  exit 1
}

tip="$(printf 'a%.0s' {1..40})"
older="$(printf 'b%.0s' {1..40})"
newer="$(printf 'c%.0s' {1..40})"

mkdir -p "$scratch/bin"
cat >"$scratch/bin/gh" <<'EOF'
#!/usr/bin/env bash
printf 'gh %s\n' "$*" >>"$STUB_LOG"
case "$1 $2" in
  "run list")
    [ "${STUB_LIST_RC:-0}" = 0 ] || exit "$STUB_LIST_RC"
    calls=$(( $(cat "$STUB_CALLS") + 1 )); printf '%s' "$calls" >"$STUB_CALLS"
    if [ "$calls" = 1 ]; then printf '%b' "$STUB_BEFORE"; else printf '%b' "$STUB_AFTER"; fi
    ;;
  "api repos/devantler-tech/platform/git/ref/heads/main")
    [ -n "$STUB_TIP" ] || exit 1
    printf '%s\n' "$STUB_TIP"
    ;;
  "api --method")
    [ "$*" = "api --method POST -H X-GitHub-Api-Version: 2026-03-10 repos/devantler-tech/platform/actions/workflows/cd.yaml/dispatches -f ref=main --jq .workflow_run_id" ] || exit 98
    [ "$STUB_DISPATCH_RC" = 0 ] || exit "$STUB_DISPATCH_RC"
    printf '%s\n' "$STUB_RUN_ID"
    ;;
  *) exit 99 ;;
esac
EOF
cat >"$scratch/bin/git" <<'EOF'
#!/usr/bin/env bash
printf 'git %s\n' "$*" >>"$STUB_LOG"
printf 'bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb\n'
EOF
chmod +x "$scratch/bin/gh" "$scratch/bin/git"

# <label> <expected-rc> <expected-text> <remote tip> <before> <after> <list-rc> <dispatch-rc> <dispatch-expected: yes|no> [run-id]
run_case() {
  local label="$1" want_rc="$2" want_annotation="$3" want_dispatch="$9" out rc dispatched=no
  : >"$scratch/log"
  printf '0' >"$scratch/calls"
  if out="$(PATH="$scratch/bin:$PATH" STUB_LOG="$scratch/log" STUB_CALLS="$scratch/calls" \
    STUB_TIP="$4" STUB_BEFORE="$5" STUB_AFTER="$6" STUB_LIST_RC="$7" STUB_DISPATCH_RC="$8" STUB_RUN_ID="${10:-101}" \
    REDEPLOY_REPOSITORY=devantler-tech/platform REDEPLOY_POLL_ATTEMPTS=3 REDEPLOY_POLL_INTERVAL=0 \
    "$script" 2>&1)"; then rc=0; else rc=$?; fi
  grep -Fq 'repos/devantler-tech/platform/actions/workflows/cd.yaml/dispatches -f ref=main' "$scratch/log" && dispatched=yes

  assertions=$((assertions + 1))
  if [ "$rc" = "$want_rc" ] && [[ "$out" == *"$want_annotation"* ]] && [ "$dispatched" = "$want_dispatch" ] &&
    ! grep -q '^git ' "$scratch/log"; then
    printf '  ok   %s (exit %s, dispatched=%s)\n' "$label" "$rc" "$dispatched"
  else
    printf '  FAIL %s: expected exit %s, %s, dispatched=%s; got exit %s, dispatched=%s:\n%s\n' \
      "$label" "$want_rc" "$want_annotation" "$want_dispatch" "$rc" "$dispatched" "$out"
    failures=$((failures + 1))
  fi
}

run_case "no pending run dispatches and waits for the exact run" 0 "dispatched CD run 101 on $tip" \
  "$tip" "" "101 $tip pending\n" 0 0 yes
run_case "an observer with a stale checkout skips an active run for remote main" 0 "::notice title=Redeploy already pending::" \
  "$tip" "100 $tip in_progress\n" "" 0 0 no
run_case "a pending run for an older commit does not count" 0 "::notice title=Redeploying main::" \
  "$tip" "100 $older pending\n" "100 $older pending\n101 $tip queued\n" 0 0 yes
run_case "a completed run for current main does not suppress recovery" 0 "dispatched CD run 101 on $tip" \
  "$tip" "100 $tip completed\n" "101 $tip queued\n100 $tip completed\n" 0 0 yes
run_case "the dispatched run's actual commit is reported if main advances" 0 "dispatched CD run 101 on $newer" \
  "$tip" "" "102 $tip pending\n101 $newer completed\n" 0 0 yes
run_case "an unrelated new run never confirms the exact dispatch" 1 "CD run 101 was not confirmed" \
  "$tip" "100 $older pending\n" "100 $older pending\n102 $tip pending\n" 0 0 yes
run_case "an invalid head on the exact run is not accepted" 1 "CD run 101 was not confirmed" \
  "$tip" "" "101 null pending\n" 0 0 yes
run_case "an unresolvable tip fails before dispatching" 1 "could not resolve remote main" \
  "" "" "" 0 0 no
run_case "a malformed remote main fails before dispatching" 1 "remote main did not resolve to a commit" \
  "null" "" "" 0 0 no
run_case "an unreadable run list fails closed without dispatching" 1 "could not list CD runs" \
  "$tip" "" "" 1 0 no
run_case "a refused dispatch fails" 1 "could not dispatch" \
  "$tip" "" "" 0 1 yes
run_case "an invalid dispatch receipt does not confirm success" 1 "did not return a run ID" \
  "$tip" "" "102 $tip pending\n" 0 0 yes null

printf '%s assertions, %s failures\n' "$assertions" "$failures"
[ "$failures" -eq 0 ]
