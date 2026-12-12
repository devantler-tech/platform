#!/usr/bin/env bash
set -euo pipefail

[[ "$GITHUB_REPOSITORY" == devantler-tech/platform && "$GITHUB_SHA" =~ ^[0-9a-f]{40}$ ]]

peer_event=merge_group
report_label='merge queue report'
case "$1" in
  webapp)
    workflow=ci.yaml
    job='🧩 Compile WebApp with pinned KRO'
    runtime='🧪 Exercise the real controller and restricted public application'
    retention='Retain the WebApp end-to-end results'
    artifact_prefix='testkube-webapp-e2e'
    ;;
  coroot)
    workflow=validate-coroot-security-progress.yaml
    job='Exercise released Coroot dashboards and capture browser evidence'
    runtime='Exercise the real binary, persisted dashboards and browser rendering'
    retention='Preserve synthetic native API and browser evidence'
    artifact_prefix='coroot-security-native'
    if [[ "${GITHUB_EVENT_NAME:-}" == merge_group ]]; then
      peer_event=push
      report_label='main report'
    fi
    ;;
  *) exit 2 ;;
esac

github_api() { timeout --kill-after=3s 10s gh api "$@"; }
if runs=$(github_api "repos/$GITHUB_REPOSITORY/actions/workflows/$workflow/runs?event=$peer_event&head_sha=$GITHUB_SHA&per_page=20"); then
  run_ids=$(jq -er --arg sha "$GITHUB_SHA" --arg event "$peer_event" '
    .workflow_runs |
    map(select(.event == $event and .head_sha == $sha
      and (if $event == "merge_group" then
        (.head_branch // "" | startswith("gh-readonly-queue/main/pr-"))
      else .head_branch == "main" end)))[:5] | .[].id
  ' <<<"$runs") || run_ids=
  for run_id in $run_ids; do
    [[ "$run_id" =~ ^[1-9][0-9]*$ ]] || continue
    if jobs=$(github_api --paginate --slurp "repos/$GITHUB_REPOSITORY/actions/runs/$run_id/jobs?filter=latest&per_page=100") &&
      proof=$(jq -er --arg sha "$GITHUB_SHA" --arg job "$job" --arg runtime "$runtime" --arg retention "$retention" '
        [.[] | .jobs[] | select(.head_sha == $sha and .name == $job
          and .conclusion == "success"
          and any(.steps[]; .name == $runtime and .conclusion == "success")
          and any(.steps[]; .name == $retention and .conclusion == "success"))] |
        if length == 1 then .[0] | [.id, .run_attempt] | @tsv else empty end
      ' <<<"$jobs") &&
      IFS=$'\t' read -r job_id attempt <<<"$proof" &&
      [[ "$job_id" =~ ^[1-9][0-9]*$ && "$attempt" =~ ^[1-9][0-9]*$ ]]; then
      artifact_name="$artifact_prefix-$attempt"
      if [[ "$1" == coroot ]]; then
        artifact_name="$artifact_prefix-$run_id-$attempt"
      fi
      artifacts=$(github_api "repos/$GITHUB_REPOSITORY/actions/runs/$run_id/artifacts?name=$artifact_name") || continue
      artifact_id=$(jq -er --arg name "$artifact_name" '
        [.artifacts[] | select(.name == $name and .expired == false and .size_in_bytes > 0)] |
        if length == 1 then .[0].id else empty end
      ' <<<"$artifacts") || continue
      [[ "$artifact_id" =~ ^[1-9][0-9]*$ ]] || continue
      printf 'reusable=true\n' >>"$GITHUB_OUTPUT"
      printf 'Testkube results for %s are available in the successful [%s](https://github.com/%s/actions/runs/%s/artifacts/%s).\n' \
        "$GITHUB_SHA" "$report_label" "$GITHUB_REPOSITORY" "$run_id" "$artifact_id" >>"$GITHUB_STEP_SUMMARY"
      exit 0
    fi
  done
fi

printf 'No reusable Testkube report for this revision.\n'
