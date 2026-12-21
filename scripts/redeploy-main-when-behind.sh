#!/usr/bin/env bash
#
# Deploys main through the CD workflow after the convergence report reads BEHIND (#3869),
# or DIVERGED with an idle merge queue (restore-stranded-prod.yaml, #4186).
#
# The caller holds the prod-deploy lock, so no other observer can decide at the same
# time. Read the remote branch while holding that lock. An observer's checkout
# can be older than a CD run another observer already started for current main.
# After dispatching, wait for the returned run to appear in the same list that
# the next observer uses to decide whether to dispatch.
#
# A CD run for an older commit does not count: it would leave prod behind the tip.
#
#   exit 0  the dispatched CD run is listed, or a run for current main is already active
#   exit 1  the tip, the run list, the dispatch, or the returned run could not be confirmed

set -uo pipefail

repository="${REDEPLOY_REPOSITORY:?REDEPLOY_REPOSITORY is required}"
attempts="${REDEPLOY_POLL_ATTEMPTS:-30}"
interval="${REDEPLOY_POLL_INTERVAL:-2}"
reason="${REDEPLOY_REASON:-prod is behind}"

fail() {
  printf '::error title=Redeploy of main not confirmed::%s\n' "$1"
  exit 1
}

# Use the same listing for the decision and the receipt. An exact run may have
# finished before the first read, so include completed runs in the receipt.
listed_runs() {
  gh run list --repo "$repository" --workflow cd.yaml --branch main --event workflow_dispatch --limit 100 \
    --json databaseId,headSha,status \
    --jq '.[] | "\(.databaseId) \(.headSha) \(.status)"'
}

before="$(listed_runs)" || fail "could not list CD runs on main"
tip="$(gh api "repos/${repository}/git/ref/heads/main" \
  --jq 'select(.object.type == "commit") | .object.sha')" || fail "could not resolve remote main"
[[ "$tip" =~ ^[0-9a-f]{40}$ ]] || fail "remote main did not resolve to a commit"

if TIP="$tip" awk '$2 == ENVIRON["TIP"] && $3 != "completed" { found = 1 } END { exit !found }' <<<"$before"; then
  printf '::notice title=Redeploy already pending::a CD run for %s has not finished; not dispatching another\n' "$tip"
  exit 0
fi

run_id="$(gh api --method POST -H 'X-GitHub-Api-Version: 2026-03-10' \
  "repos/${repository}/actions/workflows/cd.yaml/dispatches" -f ref=main \
  --jq '.workflow_run_id')" || fail "could not dispatch cd.yaml on main"
[[ "$run_id" =~ ^[1-9][0-9]*$ ]] || fail "cd.yaml dispatch did not return a run ID"

# Main may have advanced during dispatch. Record the revision GitHub actually
# assigned and let CD's normal source guard decide whether it can publish.
for ((attempt = 1; attempt <= attempts; attempt++)); do
  if after="$(listed_runs)"; then
    dispatched_tip="$(RUN_ID="$run_id" awk '$1 == ENVIRON["RUN_ID"] { print $2; exit }' <<<"$after")"
    if [[ "$dispatched_tip" =~ ^[0-9a-f]{40}$ ]]; then
      printf '::notice title=Redeploying main::dispatched CD run %s on %s because %s\n' "$run_id" "$dispatched_tip" "$reason"
      exit 0
    fi
  fi
  sleep "$interval"
done

fail "dispatched cd.yaml on main, but CD run ${run_id} was not confirmed after ${attempts} checks"
