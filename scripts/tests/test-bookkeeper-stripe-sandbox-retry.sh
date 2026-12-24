#!/usr/bin/env bash
set -euo pipefail
umask 077

root=$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)
scratch=$(mktemp -d)
trap 'rm -rf -- "$scratch"' EXIT

mkdir "$scratch/bin"
export PATH="$scratch/bin:$PATH"
export XDG_STATE_HOME="$scratch/state"
export FIXTURE="$scratch"
export SOURCE_WORKFLOW="$root/.github/workflows/verify-bookkeeper-stripe-sandbox.yaml"
export PRIOR=50596448864
export JOB=156121478143
export VALIDATION=50602715368
export OLD=4df0e843ed362132386192cecbf03d9dffe49a21
export CURRENT=5d63e901c548d0abb9c55eac1d910ce74ba525cf
export NEW_RUN=50605000000
export SKIPPED_RUN=50605000001

cat >"$scratch/bin/gh" <<'MOCK'
#!/usr/bin/env bash
set -euo pipefail
repo=devantler-tech/platform
workflow="repos/$repo/actions/workflows/verify-bookkeeper-stripe-sandbox.yaml"
path=.github/workflows/verify-bookkeeper-stripe-sandbox.yaml
case $1 in
  run)
    [[ $2 == view && $3 == "$PRIOR" && $4 == --repo && $5 == "github.com/$repo" && $6 == --job && $7 == "$JOB" && $8 == --log ]]
    printf 'exercise / verify-bookkeeper-stripe-sandbox\tUNKNOWN STEP\t2026-12-20T08:37:20.3062262Z %s\n' \
      "${SOURCE_DIAGNOSTIC:-PROD_RECOVERY_SOURCE=STALE: restart recovery from current main and revalidate}"
    exit 0
    ;;
  api) [[ $2 == --hostname && $3 == github.com && $4 == -H ]] ;;
  *) exit 1 ;;
esac
shift 5
case $1 in
  "repos/$repo/actions/runs/$PRIOR")
    jq -cn --arg run "$PRIOR" --arg head "$OLD" --arg path "$path" --arg repo "$repo" '
      {id:($run|tonumber),repository:{full_name:$repo},head_repository:{full_name:$repo},head_sha:$head,
       workflow_id:452994535,path:$path,head_branch:"main",event:"workflow_dispatch",run_attempt:1,
       status:"completed",conclusion:"failure",actor:{id:26203420,login:"devantler",type:"User"}}'
    ;;
  "repos/$repo/actions/runs/$PRIOR/attempts/1/jobs?per_page=2")
    jq -cn --arg job "$JOB" --arg head "$OLD" --arg credential_step "${CREDENTIAL_STEP:-skipped}" '
      {total_count:1,jobs:[{id:($job|tonumber),head_sha:$head,status:"completed",conclusion:"failure",
        steps:[{name:"Require current main before credentials",conclusion:"failure"},
          {name:"Run the operation with the production credential",conclusion:$credential_step}]}]}'
    ;;
  "repos/$repo/git/ref/heads/main")
    if [[ ${ADVANCE_BEFORE_DISPATCH:-0} == 1 && -e $FIXTURE/operator ]]; then
      printf '%s\n' "$OLD"
    else
      printf '%s\n' "$CURRENT"
    fi
    ;;
  "repos/$repo/commits/$CURRENT") printf '%s\n' "${MAIN_SIGNATURE:-true}" ;;
  "repos/$repo/compare/$OLD...$CURRENT?per_page=1") printf '%s\n' '{"status":"ahead","behind_by":0}' ;;
  "$workflow/runs?branch=main&event=workflow_dispatch&head_sha=$CURRENT&per_page=100")
    jq -cn --arg reusable "$NEW_RUN" --arg skipped "$SKIPPED_RUN" --arg head "$CURRENT" --arg path "$path" \
      --arg existing "${EXISTING_RUN:-0}" --arg include_skipped "${INCLUDE_SKIPPED:-0}" '
      def run($id; $status):
        {id:($id|tonumber),head_sha:$head,workflow_id:452994535,path:$path,head_branch:"main",
         event:"workflow_dispatch",run_attempt:1,status:$status};
      [(if $include_skipped=="1" then run($skipped; "completed") else empty end),
       (if $existing=="1" then run($reusable; "pending") else empty end)] |
      {total_count:length,workflow_runs:.}'
    ;;
  "repos/$repo/actions/runs/$SKIPPED_RUN/attempts/1/jobs?per_page=2")
    jq -cn --arg head "$CURRENT" '
      {total_count:1,jobs:[{name:"exercise",head_sha:$head,status:"completed",conclusion:"skipped"}]}'
    ;;
  "repos/$repo/actions/runs/$NEW_RUN/attempts/1/jobs?per_page=2")
    if [[ ${JOB_PENDING_CREATION:-0} == 1 ]]; then
      printf '%s\n' '{"total_count":0,"jobs":[]}'
    else
      jq -cn --arg head "${EXISTING_JOB_HEAD:-$CURRENT}" '
        {total_count:1,jobs:[{name:"exercise / verify-bookkeeper-stripe-sandbox",head_sha:$head,
                              status:"pending",conclusion:null}]}'
    fi
    ;;
  "repos/$repo/actions/workflows/validate-main.yaml/runs?branch=main&event=push&head_sha=$CURRENT&per_page=5")
    jq -cn --arg run "$VALIDATION" --arg head "$CURRENT" --arg status "${VALIDATION_STATUS:-completed}" \
      --arg conclusion "${VALIDATION_RESULT:-success}" '
      {workflow_runs:[{id:($run|tonumber),head_sha:$head,path:".github/workflows/validate-main.yaml",
        head_branch:"main",event:"push",status:$status,conclusion:$conclusion}]}'
    ;;
  "repos/$repo/contents/$path?ref=$CURRENT")
    if [[ ${BOUND_WORKFLOW:-1} == 1 ]]; then
      cat "$SOURCE_WORKFLOW"
    else
      printf '%s\n' 'jobs: {exercise: {}}'
    fi
    ;;
  user)
    : >"$FIXTURE/operator"
    printf '%s\n' '{"login":"devantler","id":26203420,"type":"User"}'
    ;;
  "$workflow/runs?branch=main&status="*) printf '%s\n' "${ACTIVE_RUN:-0}" ;;
  --method)
    [[ $2 == POST && $3 == "$workflow/dispatches" && $4 == --input ]]
    jq -e --arg head "$CURRENT" '.ref=="main" and
      .inputs=={confirm:"verify-bookkeeper-stripe-sandbox",expected_head:$head}' "$5" >/dev/null
    printf 'dispatch\n' >>"$FIXTURE/submissions"
    [[ ${LOST_RESPONSE:-0} == 0 ]] || exit 1
    jq -cn --arg run "$NEW_RUN" '{workflow_run_id:($run|tonumber)}'
    ;;
  *) exit 1 ;;
esac
MOCK
chmod +x "$scratch/bin/gh"
helper="$root/scripts/dispatch-bookkeeper-stripe-sandbox-retry.sh"

assert_refused() {
  local stage=$1
  shift
  if "$@" >"$scratch/output" 2>&1; then
    printf 'Expected refusal at %s\n' "$stage" >&2
    exit 1
  fi
  grep -Fxq "BOOKKEEPER_STRIPE_RETRY=UNVERIFIED stage=$stage" "$scratch/output"
}

assert_refused previous-jobs env CREDENTIAL_STEP=success bash "$helper" "$PRIOR"
assert_refused previous-source-guard env SOURCE_DIAGNOSTIC=PROD_RECOVERY_SOURCE=UNKNOWN bash "$helper" "$PRIOR"
assert_refused current-main env MAIN_SIGNATURE=false bash "$helper" "$PRIOR"
assert_refused validation-result env VALIDATION_RESULT=failure bash "$helper" "$PRIOR"
[[ $(VALIDATION_STATUS=queued bash "$helper" "$PRIOR") == "BOOKKEEPER_STRIPE_RETRY=WAITING_FOR_MAIN_VALIDATION run=https://github.com/devantler-tech/platform/actions/runs/$VALIDATION" ]]
[[ $(BOUND_WORKFLOW=0 bash "$helper" "$PRIOR") == BOOKKEEPER_STRIPE_RETRY=WAITING_FOR_BOUND_WORKFLOW ]]
[[ $(bash "$helper" --verify-only "$PRIOR") == "BOOKKEEPER_STRIPE_RETRY=READY validation_run=$VALIDATION" ]]
[[ $(INCLUDE_SKIPPED=1 bash "$helper" --verify-only "$PRIOR") == "BOOKKEEPER_STRIPE_RETRY=READY validation_run=$VALIDATION" ]]
[[ $(INCLUDE_SKIPPED=1 EXISTING_RUN=1 bash "$helper" "$PRIOR") == "BOOKKEEPER_STRIPE_RETRY=EXISTING_RUN run=https://github.com/devantler-tech/platform/actions/runs/$NEW_RUN" ]]
[[ $(EXISTING_RUN=1 JOB_PENDING_CREATION=1 bash "$helper" "$PRIOR") == "BOOKKEEPER_STRIPE_RETRY=WAITING_FOR_EXISTING_JOB run=https://github.com/devantler-tech/platform/actions/runs/$NEW_RUN" ]]
assert_refused existing-jobs env EXISTING_RUN=1 EXISTING_JOB_HEAD="$OLD" bash "$helper" "$PRIOR"
assert_refused active-run env ACTIVE_RUN=1 bash "$helper" "$PRIOR"
rm -f -- "$scratch/operator"
assert_refused current-main env ADVANCE_BEFORE_DISPATCH=1 bash "$helper" "$PRIOR"
[[ ! -e $scratch/submissions && ! -e $XDG_STATE_HOME ]]

[[ $(INCLUDE_SKIPPED=1 bash "$helper" "$PRIOR") == "https://github.com/devantler-tech/platform/actions/runs/$NEW_RUN" ]]
[[ $(EXISTING_RUN=1 bash "$helper" "$PRIOR") == "BOOKKEEPER_STRIPE_RETRY=EXISTING_RUN run=https://github.com/devantler-tech/platform/actions/runs/$NEW_RUN" ]]
assert_refused already-submitted bash "$helper" "$PRIOR"
[[ $(wc -l <"$scratch/submissions") -eq 1 ]]
export XDG_STATE_HOME="$scratch/uncertain-state"
assert_refused dispatch-uncertain env LOST_RESPONSE=1 bash "$helper" "$PRIOR"
assert_refused already-submitted bash "$helper" "$PRIOR"
[[ $(wc -l <"$scratch/submissions") -eq 2 ]]
printf '%s\n' 'Bookkeeper Stripe sandbox retry tests passed'
