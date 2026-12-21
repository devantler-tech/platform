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
export RUN=50599805500
export HEAD_SHA=0523aa3bcc778e299e3e50c08d5b79c85192fa02
export PLATFORM_HEAD=5d63e901c548d0abb9c55eac1d910ce74ba525cf
export SOURCE=6baef22d7663da435de0de938ce8456feef5a203
export RESTORE_WORKFLOW="$root/.github/workflows/verify-paired-portal-restore-fixture.yaml"
export JOURNAL=aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa
export CONTROL=bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb

age-keygen -pq=false -o "$scratch/identity" >/dev/null 2>&1
age-keygen -pq=false -o "$scratch/wrong-identity" >/dev/null 2>&1
recipient=$(age-keygen -y "$scratch/identity" 2>/dev/null)
make_artifact() {
  jq -cn --arg run "$1" --arg head "$HEAD_SHA" --arg journal "$JOURNAL" --arg control "$CONTROL" '
    {schemaVersion:1,kind:"portal-rehearsal-scope-receipt",run:$run,head:$head,
      journalScopeSha256:$journal,controlScopeSha256:$control}' |
    age -r "$recipient" >"$scratch/portal-rehearsal-scopes.age" 2>/dev/null
  rm -f -- "$scratch/scopes.zip"
  (cd "$scratch" && zip -q scopes.zip portal-rehearsal-scopes.age)
}
make_artifact "$RUN"

cat >"$scratch/bin/gh" <<'MOCK'
#!/usr/bin/env bash
set -euo pipefail
[[ $1 == api && $2 == --hostname && $3 == github.com && $4 == -H ]]
shift 5
cloudflare=repos/devantler-tech/cloudflare
platform=repos/devantler-tech/platform
workflow="$platform/actions/workflows/verify-paired-portal-restore-fixture.yaml"
scope_workflow="$cloudflare/actions/workflows/verify-portal-rehearsal-scopes.yaml"
case $1 in
  "$cloudflare/actions/runs/$RUN")
    jq -cn --arg run "$RUN" --arg head "$HEAD_SHA" --arg status "${SCOPE_STATUS:-completed}" \
      --arg conclusion "${SCOPE_FAILURE:-success}" '
      {id:($run|tonumber),repository:{id:1367177154,full_name:"devantler-tech/cloudflare"},
        head_repository:{id:1367177154,full_name:"devantler-tech/cloudflare"},
        head_branch:"main",head_sha:$head,path:".github/workflows/verify-portal-rehearsal-scopes.yaml",
        event:"workflow_dispatch",actor:{login:"devantler",id:26203420,type:"User"},run_attempt:1,
        status:$status,conclusion:(if $status=="completed" then $conclusion else null end)}'
    ;;
  "$cloudflare/commits/$HEAD_SHA") printf 'true\n' ;;
  "$cloudflare/actions/runs/$RUN/artifacts?per_page=2&name=portal-rehearsal-scopes")
    hash=$(shasum -a 256 "$FIXTURE/scopes.zip")
    jq -cn --arg run "$RUN" --arg head "$HEAD_SHA" --arg digest "sha256:${BAD_DIGEST:-${hash%% *}}" '
      {total_count:1,artifacts:[{id:1234567,name:"portal-rehearsal-scopes",size_in_bytes:1024,
        expired:false,digest:$digest,workflow_run:{id:($run|tonumber),repository_id:1367177154,
          head_repository_id:1367177154,head_sha:$head}}]}'
    ;;
  "$cloudflare/actions/artifacts/1234567/zip") cat "$FIXTURE/scopes.zip" ;;
  repos/devantler-tech/business-site/releases/tags/v3.115.3)
    printf '%s\n' '{"tag_name":"v3.115.3","immutable":true,"draft":false}'
    ;;
  repos/devantler-tech/business-site/commits/v3.115.3)
    jq -cn --arg source "$SOURCE" '{sha:$source,commit:{verification:{verified:true}}}'
    ;;
  user) printf '%s\n' '{"login":"devantler","id":26203420,"type":"User"}' ;;
  "$workflow/runs?branch=main&status="* | "$scope_workflow/runs?branch=main&status="*)
    printf '%s\n' "${ACTIVE_RUN:-0}"
    ;;
  "$cloudflare/git/ref/heads/main") printf '%s\n' "$HEAD_SHA" ;;
  "$platform/git/ref/heads/main") printf '%s\n' "$PLATFORM_HEAD" ;;
  "$platform/commits/$PLATFORM_HEAD") printf '%s\n' "${PLATFORM_SIGNATURE:-true}" ;;
  "$platform/contents/.github/workflows/verify-paired-portal-restore-fixture.yaml?ref=$PLATFORM_HEAD")
    if [[ ${LEGACY_WORKFLOW:-0} == 1 ]]; then
      yq 'del(.on.workflow_dispatch.inputs.expected_head)' "$RESTORE_WORKFLOW"
    else
      cat "$RESTORE_WORKFLOW"
    fi
    ;;
  "$platform/actions/runs/50600000000")
    printf '%s\n' '{"id":50600000000,"repository":{"full_name":"devantler-tech/platform"},"path":".github/workflows/verify-paired-portal-restore-fixture.yaml","head_branch":"main","event":"workflow_dispatch","run_attempt":1}'
    ;;
  --method)
    [[ $2 == POST && $4 == --input ]]
    if [[ $3 == "$scope_workflow/dispatches" ]]; then
      recipient=$(jq -er --arg head "$HEAD_SHA" '
        select(.ref=="main" and .inputs.confirmation=="VERIFY_PORTAL_REHEARSAL_SCOPES" and
          .inputs.expected_head==$head) | .inputs.receipt_recipient | select(test("^age1[a-z0-9]{58}$"))
      ' "$5")
      jq -cn --arg run "$RUN" --arg head "$HEAD_SHA" --arg journal "$JOURNAL" --arg control "$CONTROL" '
        {schemaVersion:1,kind:"portal-rehearsal-scope-receipt",run:$run,head:$head,
         journalScopeSha256:$journal,controlScopeSha256:$control}' |
        age -r "$recipient" >"$FIXTURE/portal-rehearsal-scopes.age" 2>/dev/null
      rm -f -- "$FIXTURE/scopes.zip"
      (cd "$FIXTURE" && zip -q scopes.zip portal-rehearsal-scopes.age)
      printf 'scope\n' >>"$FIXTURE/scope-submissions"
      [[ ${LOST_SCOPE_RESPONSE:-0} == 0 ]] || exit 1
      jq -cn --arg run "$RUN" '{workflow_run_id:($run|tonumber)}'
      exit 0
    fi
    [[ $3 == "$workflow/dispatches" ]]
    jq -e --arg journal "$JOURNAL" --arg control "$CONTROL" --arg source "$SOURCE" --arg head "$PLATFORM_HEAD" '
      .ref=="main" and .inputs=={confirm:"verify-paired-portal-restore-fixture",release_version:"3.115.3",
        release_source:$source,issue_journal_sessions:"true",removal_journal_bucket_scope:$journal,
        removal_journal_control_scope:$control,expected_head:$head}
    ' "$5" >/dev/null
    printf 'dispatch\n' >>"$FIXTURE/submissions"
    [[ ${LOST_RESPONSE:-0} == 0 ]] || exit 1
    printf '%s\n' '{"workflow_run_id":50600000000}'
    ;;
  *) exit 1 ;;
esac
MOCK
chmod +x "$scratch/bin/gh"
helper="$root/scripts/dispatch-portal-removal-rehearsal.sh"
assert_refused() {
  local stage=$1
  shift
  if "$@" >"$scratch/output" 2>&1; then
    printf 'Expected refusal at %s\n' "$stage" >&2
    exit 1
  fi
  grep -Fxq "PORTAL_REMOVAL_REHEARSAL=UNVERIFIED stage=$stage" "$scratch/output"
  ! grep -Fq "$JOURNAL" "$scratch/output"
}
args=("$RUN" "$scratch/identity" 3.115.3 "$SOURCE")
[[ $(bash "$helper" --verify-only "${args[@]}") == "PORTAL_REMOVAL_REHEARSAL=INPUTS_VERIFIED scope_run=$RUN" ]]
[[ ! -e $scratch/submissions ]]
assert_refused scope-run env SCOPE_FAILURE=failure bash "$helper" "${args[@]}"
assert_refused artifact-digest env BAD_DIGEST="$CONTROL" bash "$helper" "${args[@]}"
assert_refused receipt-decrypt bash "$helper" "$RUN" "$scratch/wrong-identity" 3.115.3 "$SOURCE"
assert_refused release-version bash "$helper" "$RUN" "$scratch/identity" 3.103.1 "$SOURCE"
assert_refused release-source bash "$helper" "$RUN" "$scratch/identity" 3.115.3 "${JOURNAL:0:40}"
make_artifact 50599805501
assert_refused receipt-binding bash "$helper" "${args[@]}"
make_artifact "$RUN"
assert_refused active-run env ACTIVE_RUN=1 bash "$helper" "${args[@]}"
assert_refused platform-source env PLATFORM_SIGNATURE=false bash "$helper" "${args[@]}"
assert_refused platform-workflow env LEGACY_WORKFLOW=1 bash "$helper" "${args[@]}"
[[ ! -e $scratch/submissions ]]

[[ $(bash "$helper" "${args[@]}") == https://github.com/devantler-tech/platform/actions/runs/50600000000 ]]
assert_refused already-submitted bash "$helper" "${args[@]}"
[[ $(wc -l <"$scratch/submissions") -eq 1 ]]
export XDG_STATE_HOME="$scratch/uncertain-state"
assert_refused dispatch-uncertain env LOST_RESPONSE=1 bash "$helper" "${args[@]}"
assert_refused already-submitted bash "$helper" "${args[@]}"
[[ $(wc -l <"$scratch/submissions") -eq 2 ]]

export XDG_STATE_HOME="$scratch/managed-state"
managed=(--run trial-1 3.115.3 "$SOURCE")
request="$XDG_STATE_HOME/devantler-tech/portal-removal-rehearsal/requests/trial-1"
waiting="PORTAL_REMOVAL_REHEARSAL=WAITING_FOR_SCOPE request=trial-1 scope_run=$RUN"
assert_refused scope-request bash "$helper" --verify-only "${managed[@]}"
[[ ! -e $XDG_STATE_HOME ]]
assert_refused active-run env ACTIVE_RUN=1 bash "$helper" "${managed[@]}"
[[ ! -e $scratch/scope-submissions ]]
[[ $(bash "$helper" "${managed[@]}") == "$waiting" ]]
[[ -s $request/receipt-identity && ! -e $request/scope-dispatch.json ]]
[[ $(SCOPE_STATUS=queued bash "$helper" "${managed[@]}") == "$waiting" ]]
assert_refused request-release bash "$helper" --run trial-1 3.115.3 "${JOURNAL:0:40}"
[[ $(bash "$helper" --verify-only "${managed[@]}") == "PORTAL_REMOVAL_REHEARSAL=INPUTS_VERIFIED scope_run=$RUN" ]]
[[ -s $request/receipt-identity && $(wc -l <"$scratch/submissions") -eq 2 ]]
[[ $(bash "$helper" "${managed[@]}") == https://github.com/devantler-tech/platform/actions/runs/50600000000 ]]
[[ ! -e $request/receipt-identity ]]
[[ $(bash "$helper" "${managed[@]}") == https://github.com/devantler-tech/platform/actions/runs/50600000000 ]]
[[ $(wc -l <"$scratch/scope-submissions") -eq 1 && $(wc -l <"$scratch/submissions") -eq 3 ]]
assert_refused scope-dispatch-uncertain env LOST_SCOPE_RESPONSE=1 bash "$helper" --run trial-2 3.115.3 "$SOURCE"
assert_refused scope-dispatch-uncertain bash "$helper" --run trial-2 3.115.3 "$SOURCE"
[[ $(wc -l <"$scratch/scope-submissions") -eq 2 && $(wc -l <"$scratch/submissions") -eq 3 ]]

first_step=$(yq -er '.jobs.fixture.steps[0].run' "$RESTORE_WORKFLOW")
for expected_head in '' "$PLATFORM_HEAD"; do
  EXPECTED_HEAD=$expected_head GITHUB_SHA=$PLATFORM_HEAD GITHUB_RUN_ATTEMPT=1 \
    RELEASE_VERSION=3.115.3 RELEASE_SOURCE=$SOURCE JOURNAL_BUCKET_SCOPE=$JOURNAL \
    JOURNAL_CONTROL_SCOPE=$CONTROL ISSUE_JOURNAL_SESSIONS=true bash -c "$first_step"
done
if EXPECTED_HEAD=$PLATFORM_HEAD GITHUB_SHA=$HEAD_SHA GITHUB_RUN_ATTEMPT=1 \
  RELEASE_VERSION=3.115.3 RELEASE_SOURCE=$SOURCE JOURNAL_BUCKET_SCOPE=$JOURNAL \
  JOURNAL_CONTROL_SCOPE=$CONTROL ISSUE_JOURNAL_SESSIONS=true bash -c "$first_step" >"$scratch/output" 2>&1; then
  printf '%s\n' 'Expected the restore to refuse a different Platform revision' >&2
  exit 1
fi
grep -Fxq 'PORTAL_REMOVAL_REHEARSAL_SOURCE=STALE' "$scratch/output"
printf '%s\n' 'Portal removal rehearsal dispatch tests passed'
