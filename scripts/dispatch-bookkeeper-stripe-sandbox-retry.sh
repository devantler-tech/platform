#!/usr/bin/env bash
# Retry the approved Stripe sandbox check after a stale-source refusal.
set +x
set -euo pipefail
umask 077

fail() {
  printf 'BOOKKEEPER_STRIPE_RETRY=UNVERIFIED stage=%s\n' "$1" >&2
  exit 2
}

verify_only=false
if [[ ${1:-} == --verify-only ]]; then
  verify_only=true
  shift
fi
if [[ $# != 1 || ! $1 =~ ^[1-9][0-9]{6,15}$ ]]; then
  printf 'Usage: %s [--verify-only] <stale-first-attempt-run-id>\n' "$0" >&2
  exit 2
fi
prior_run=$1
readonly repo=devantler-tech/platform
readonly workflow=verify-bookkeeper-stripe-sandbox.yaml
readonly workflow_id=452994535
readonly workflow_api="repos/$repo/actions/workflows/$workflow"
readonly stale_message='PROD_RECOVERY_SOURCE=STALE: restart recovery from current main and revalidate'
unset GH_DEBUG GH_HOST GH_ENTERPRISE_HOST GH_ENTERPRISE_TOKEN
export GH_PROMPT_DISABLED=1 GH_NO_UPDATE_NOTIFIER=1 GH_PAGER=cat

github() {
  gh api --hostname github.com -H 'X-GitHub-Api-Version: 2026-03-10' "$@" 2>/dev/null
}

scratch=$(mktemp -d "${TMPDIR:-/tmp}/bookkeeper-stripe-retry.XXXXXXXX") || fail workspace
trap 'rm -rf -- "$scratch"' EXIT

prior=$(github "repos/$repo/actions/runs/$prior_run") || fail previous-run
prior_head=$(jq -er --arg repo "$repo" --arg run "$prior_run" --arg path ".github/workflows/$workflow" \
  --argjson workflow "$workflow_id" '
  select((.id|tostring)==$run and .repository.full_name==$repo and .head_repository.full_name==$repo and
    .path==$path and .workflow_id==$workflow and .head_branch=="main" and .event=="workflow_dispatch" and
    .run_attempt==1 and .status=="completed" and .conclusion=="failure" and
    .actor.id==26203420 and .actor.login=="devantler" and .actor.type=="User") |
  .head_sha | select(test("\\A[a-f0-9]{40}\\z"))
' <<<"$prior" 2>/dev/null) || fail previous-run
prior_jobs=$(github "repos/$repo/actions/runs/$prior_run/attempts/1/jobs?per_page=2") || fail previous-jobs
job=$(jq -er --arg head "$prior_head" '
  select(.total_count==1 and (.jobs|length)==1) | .jobs[0] |
  select(.head_sha==$head and .status=="completed" and .conclusion=="failure" and
    ([.steps[]|select(.name=="Require current main before credentials")|.conclusion]==["failure"]) and
    ([.steps[]|select(.name=="Run the operation with the production credential")|.conclusion]==["skipped"])) |
  .id | tostring | select(test("\\A[1-9][0-9]{6,15}\\z"))
' <<<"$prior_jobs" 2>/dev/null) || fail previous-jobs
gh run view "$prior_run" --repo "github.com/$repo" --job "$job" --log 2>/dev/null |
  head -c 4194305 >"$scratch/previous-log" || fail previous-log
[[ $(wc -c <"$scratch/previous-log") -le 4194304 ]] || fail previous-log
grep -Eq "[[:space:]]$stale_message$" "$scratch/previous-log" ||
  fail previous-source-guard
rm -f -- "$scratch/previous-log"

current=$(github "repos/$repo/git/ref/heads/main" --jq .object.sha) || fail current-main
[[ $current =~ ^[a-f0-9]{40}$ && $current != "$prior_head" &&
  $(github "repos/$repo/commits/$current" --jq .commit.verification.verified) == true ]] || fail current-main
comparison=$(github "repos/$repo/compare/$prior_head...$current?per_page=1") || fail ancestry
jq -e '.status=="ahead" and .behind_by==0' <<<"$comparison" >/dev/null 2>&1 || fail ancestry

runs=$(github "$workflow_api/runs?branch=main&event=workflow_dispatch&head_sha=$current&per_page=100") || fail existing-runs
existing_runs=$(jq -er --arg head "$current" --arg path ".github/workflows/$workflow" --argjson workflow "$workflow_id" '
  select((.workflow_runs | type)=="array" and .total_count==(.workflow_runs | length)) |
  [.workflow_runs[] |
    if .head_sha==$head and .workflow_id==$workflow and .path==$path and .head_branch=="main" and
       .event=="workflow_dispatch" and .run_attempt==1 and
       (.id | tostring | test("\\A[1-9][0-9]{6,15}\\z")) and
       (.status | test("\\A(completed|queued|pending|requested|in_progress|waiting)\\z")) then
      [.id, .status] | @tsv
    else error("unexpected retry run") end] | join("\n")
' <<<"$runs" 2>/dev/null) || fail existing-runs
while IFS=$'\t' read -r existing run_status && [[ -n $existing ]]; do
  jobs=$(github "repos/$repo/actions/runs/$existing/attempts/1/jobs?per_page=2") || fail existing-jobs
  result=$(jq -er --arg head "$current" --arg status "$run_status" '
    if .total_count==0 and .jobs==[] and $status!="completed" then
      "waiting"
    else
      select(.total_count==1 and (.jobs|length)==1) | .jobs[0] | select(.head_sha==$head) |
      if (.name=="exercise" or .name=="exercise / verify-bookkeeper-stripe-sandbox") and
          .status=="completed" and .conclusion=="skipped" then
        "skip"
      elif .name=="exercise / verify-bookkeeper-stripe-sandbox" and
           (($status!="completed" and (.status | IN("queued","pending","requested","in_progress","waiting")) and
             .conclusion==null) or
            (.status=="completed" and (.conclusion | type)=="string" and .conclusion!="")) then
        "reuse"
      else error("unexpected retry job") end
    end
  ' <<<"$jobs" 2>/dev/null) || fail existing-jobs
  # Main can move during the dispatch itself. The wrapper skips that request on the new head.
  case $result in
    skip) continue ;;
    waiting)
      printf 'BOOKKEEPER_STRIPE_RETRY=WAITING_FOR_EXISTING_JOB run=https://github.com/%s/actions/runs/%s\n' "$repo" "$existing"
      exit 0
      ;;
  esac
  printf 'BOOKKEEPER_STRIPE_RETRY=EXISTING_RUN run=https://github.com/%s/actions/runs/%s\n' "$repo" "$existing"
  exit 0
done <<<"$existing_runs"

validations=$(github "repos/$repo/actions/workflows/validate-main.yaml/runs?branch=main&event=push&head_sha=$current&per_page=5") ||
  fail validation-run
validation=$(jq -er --arg head "$current" '
  .workflow_runs[0] | select(.head_sha==$head and .path==".github/workflows/validate-main.yaml" and
    .head_branch=="main" and .event=="push") |
  [(.id|tostring|select(test("\\A[1-9][0-9]{6,15}\\z"))),.status,(.conclusion // "-")] | @tsv
' <<<"$validations" 2>/dev/null) || fail validation-run
IFS=$'\t' read -r validation_id status conclusion <<<"$validation"
case $status in
  queued | pending | requested | in_progress | waiting)
    printf 'BOOKKEEPER_STRIPE_RETRY=WAITING_FOR_MAIN_VALIDATION run=https://github.com/%s/actions/runs/%s\n' "$repo" "$validation_id"
    exit 0
    ;;
  completed) [[ $conclusion == success ]] || fail validation-result ;;
  *) fail validation-result ;;
esac

workflow_source=$(github "repos/$repo/contents/.github/workflows/$workflow?ref=$current" --jq '.content | @base64d') ||
  fail workflow-source
command -v yq >/dev/null || fail workflow-parser
expected_guard="\${{ inputs.expected_head == '' || inputs.expected_head == github.sha }}"
if ! EXPECTED_STRIPE_GUARD="$expected_guard" yq -e '
  .on.workflow_dispatch.inputs.expected_head.type == "string" and .jobs.exercise.if == strenv(EXPECTED_STRIPE_GUARD)
' <<<"$workflow_source" >/dev/null 2>&1; then
  printf 'BOOKKEEPER_STRIPE_RETRY=WAITING_FOR_BOUND_WORKFLOW\n'
  exit 0
fi
if "$verify_only"; then
  printf 'BOOKKEEPER_STRIPE_RETRY=READY validation_run=%s\n' "$validation_id"
  exit 0
fi

operator=$(github user) || fail operator
jq -e '.login=="devantler" and .id==26203420 and .type=="User"' <<<"$operator" >/dev/null 2>&1 || fail operator
for status in queued pending requested in_progress waiting; do
  [[ $(github "$workflow_api/runs?branch=main&status=$status&per_page=1" --jq .total_count) == 0 ]] || fail active-run
done
[[ $(github "repos/$repo/git/ref/heads/main" --jq .object.sha) == "$current" ]] || fail current-main

# A missing response cannot prove that GitHub did not accept the request.
# Reuse GitHub's exact-head run when it appears and never retry the POST blindly.
state="${XDG_STATE_HOME:-$HOME/.local/state}/devantler-tech/bookkeeper-stripe-sandbox"
[[ $state == /* && ! -L $state ]] || fail state
mkdir -p -- "$state" || fail state
[[ -O $state ]] || fail state
mkdir -- "$state/$current" 2>/dev/null || fail already-submitted
jq -cn --arg head "$current" \
  '{ref:"main",inputs:{confirm:"verify-bookkeeper-stripe-sandbox",expected_head:$head}}' \
  >"$scratch/dispatch.json" || fail input
response=$(github --method POST "$workflow_api/dispatches" --input "$scratch/dispatch.json") || fail dispatch-uncertain
run=$(jq -er '.workflow_run_id | tostring | select(test("\\A[1-9][0-9]{6,15}\\z"))' \
  <<<"$response" 2>/dev/null) || fail dispatch-uncertain
printf '%s\n' "$run" >"$state/$current/run" || fail state
printf 'https://github.com/%s/actions/runs/%s\n' "$repo" "$run"
