#!/usr/bin/env bash
set -euo pipefail

[[ "$GITHUB_REPOSITORY" == devantler-tech/platform && "$GITHUB_SHA" =~ ^[0-9a-f]{40}$ ]]

github_api() { timeout --kill-after=3s 10s gh api "$@"; }
if runs=$(github_api "repos/$GITHUB_REPOSITORY/actions/workflows/ci.yaml/runs?event=merge_group&head_sha=$GITHUB_SHA&per_page=20"); then
  run_ids=$(jq -er --arg sha "$GITHUB_SHA" '
    .workflow_runs |
    map(select(.event == "merge_group" and .head_sha == $sha
      and (.head_branch | startswith("gh-readonly-queue/main/pr-"))))[:5] | .[].id
  ' <<<"$runs") || run_ids=
  for run_id in $run_ids; do
    [[ "$run_id" =~ ^[1-9][0-9]*$ ]] || continue
    if jobs=$(github_api --paginate --slurp "repos/$GITHUB_REPOSITORY/actions/runs/$run_id/jobs?filter=latest&per_page=100") &&
      proof=$(jq -er --arg sha "$GITHUB_SHA" '
        [.[] | .jobs[] | select(.head_sha == $sha and .name == "🧩 Compile WebApp with pinned KRO"
          and .conclusion == "success"
          and any(.steps[]; .name == "🧪 Exercise the real controller and restricted public application" and .conclusion == "success")
          and any(.steps[]; .name == "Retain the WebApp end-to-end results" and .conclusion == "success"))] |
        if length == 1 then .[0] | [.id, .run_attempt] | @tsv else empty end
      ' <<<"$jobs") &&
      IFS=$'\t' read -r job_id attempt <<<"$proof" &&
      [[ "$job_id" =~ ^[1-9][0-9]*$ && "$attempt" =~ ^[1-9][0-9]*$ ]] &&
      artifacts=$(github_api "repos/$GITHUB_REPOSITORY/actions/runs/$run_id/artifacts?name=testkube-webapp-e2e-$attempt") &&
      artifact_id=$(jq -er --arg name "testkube-webapp-e2e-$attempt" '
        [.artifacts[] | select(.name == $name and .expired == false and .size_in_bytes > 0)] |
        if length == 1 then .[0].id else empty end
      ' <<<"$artifacts") &&
      [[ "$artifact_id" =~ ^[1-9][0-9]*$ ]]; then
      printf 'reusable=true\n' >>"$GITHUB_OUTPUT"
      printf 'WebApp Testkube results for %s are available in the successful [merge queue report](https://github.com/%s/actions/runs/%s/artifacts/%s).\n' \
        "$GITHUB_SHA" "$GITHUB_REPOSITORY" "$run_id" "$artifact_id" >>"$GITHUB_STEP_SUMMARY"
      exit 0
    fi
  done
fi

printf 'No reusable WebApp Testkube report for this revision.\n'
