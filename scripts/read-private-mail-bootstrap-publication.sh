#!/usr/bin/env bash
# Read the protected publisher's verified 1.x image receipt for a merged PR.
# Usage: bash scripts/read-private-mail-bootstrap-publication.sh PR_NUMBER
# Exit 3 means the merge or publication is still pending. Exit 2 means unverified.
set -euo pipefail

readonly repository=devantler-tech/platform
readonly repository_id=494599576
readonly workflow=publish-private-mail-bootstrap.yaml
readonly workflow_id=395494183
readonly image=ghcr.io/devantler-tech/platform-private-mail-bootstrap-candidate

stop() {
  printf 'MAIL_BOOTSTRAP_PUBLICATION=%s stage=%s\n' "$1" "$2" >&2
  exit "$3"
}
refuse() { stop UNVERIFIED "$1" 2; }
wait_for() { stop WAITING "$1" 3; }
api() { gh api --hostname github.com "repos/$repository/$1" 2>/dev/null; }

[[ $# == 1 && $1 =~ ^[1-9][0-9]{0,8}$ ]] || refuse input
pr=$1
export LC_ALL=C GH_HOST=github.com

pull=$(api "pulls/$pr") || refuse pull-request
printf '%s' "$pull" | jq -e --argjson pr "$pr" --argjson repo "$repository_id" '
  .number==$pr and .base.repo.id==$repo and .base.ref=="main" and
  (.merged|type=="boolean")
' >/dev/null 2>&1 || refuse pull-request
if ! jq -e '.merged' <<<"$pull" >/dev/null 2>&1; then
  jq -e '.state=="open"' <<<"$pull" >/dev/null 2>&1 || refuse pull-request
  wait_for merge
fi
source=$(jq -er 'select(.state=="closed") | .merge_commit_sha | strings | select(test("\\A[a-f0-9]{40}\\z"))' <<<"$pull" 2>/dev/null) ||
  refuse merged-revision
api "commits/$source" | jq -e --arg sha "$source" '.sha==$sha and .commit.verification.verified==true' >/dev/null 2>&1 ||
  refuse signed-source

runs=$(api "actions/workflows/$workflow/runs?branch=main&event=push&head_sha=$source&per_page=2") || refuse publication-run
count=$(jq -er '
  select(.workflow_runs|type=="array") | select(.total_count==(.workflow_runs|length)) |
  .total_count | select(.==0 or .==1)
' <<<"$runs" 2>/dev/null) || refuse publication-run
[[ $count == 1 ]] || wait_for publication-run
run=$(jq -cer --arg sha "$source" --argjson repo "$repository_id" --argjson workflow "$workflow_id" '
  .workflow_runs[0] |
  select(.repository.id==$repo and .head_repository.id==$repo and .workflow_id==$workflow and
    .path==".github/workflows/publish-private-mail-bootstrap.yaml" and .head_sha==$sha and
    .event=="push" and .head_branch=="main" and .run_attempt==1 and
    (.id|type=="number" and .>0 and .<1e15 and floor==.))
' <<<"$runs" 2>/dev/null) || refuse publication-run
status=$(jq -er '.status | strings' <<<"$run" 2>/dev/null) || refuse publication-run
case $status in
queued | requested | pending | waiting | in_progress) wait_for publication-run ;;
completed) ;;
*) refuse publication-run ;;
esac
run_id=$(jq -er 'select(.conclusion=="success") | .id' <<<"$run" 2>/dev/null) || refuse publication-run

jobs=$(api "actions/runs/$run_id/attempts/1/jobs?per_page=20") || refuse publisher-job
job_and_interval=$(jq -er --arg sha "$source" --argjson run "$run_id" '
  def utc: type=="string" and test("\\A[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}Z\\z");
  select((.jobs|type)=="array" and .total_count==(.jobs|length)) |
  [.jobs[] | select(.name | strings | test("^Publish and sign immutable bootstrap \\(1\\.[0-9]+\\.[0-9]+, "))] |
  select(length==1) | first |
  select(.head_sha==$sha and .run_id==$run and .run_attempt==1 and
    .status=="completed" and .conclusion=="success" and
    (.id|type=="number" and .>0 and .<1e15 and floor==.)) |
  .id as $job |
  [.steps[] | select(.name=="Sign and verify published digest")] |
  select(length==1) | first |
  select(.status=="completed" and .conclusion=="success" and
    (.started_at|utc) and (.completed_at|utc) and .started_at<=.completed_at) |
  [$job,.started_at[0:19],.completed_at[0:19]] | @tsv
' <<<"$jobs" 2>/dev/null) || refuse publisher-job
IFS=$'\t' read -r job_id started completed <<<"$job_and_interval"

# GitHub CLI may label historical log lines UNKNOWN STEP. Bind the marker to
# the signing job and the verification step's server-reported time window.
digest=$(
  gh run view "$run_id" --repo "$repository" --job "$job_id" --log 2>/dev/null |
    awk -F '\t' -v start="$started" -v end="$completed" -v marker="Published signed image: $image@" '
      NF==3 && ($2=="Sign and verify published digest" || $2=="UNKNOWN STEP") {
        line=$3
        sub(/\r$/, "", line)
        time=substr(line, 1, 19)
        if (time<start || time>end || line !~ /^[0-9TZ:.-]+Z /) next
        sub(/^[^ ]+ /, "", line)
        if (index(line, marker)!=1) next
        candidate=substr(line, length(marker)+1)
        if (candidate !~ /^sha256:[0-9a-f]+$/ || length(candidate)!=71) exit 2
        digest=candidate
        count++
      }
      END { if (count!=1) exit 2; print digest }
    '
) || refuse signing-receipt

api "actions/runs/$run_id" | jq -e --arg sha "$source" --argjson run "$run_id" '
  .id==$run and .head_sha==$sha and .run_attempt==1 and .status=="completed" and .conclusion=="success"
' >/dev/null 2>&1 || refuse publication-run
jq -cn --arg revision "$source" --arg image "$image@$digest" --argjson run "$run_id" --argjson job "$job_id" \
  '{evidence:"publisher-verified",sourceRevision:$revision,image:$image,runId:$run,jobId:$job}'
