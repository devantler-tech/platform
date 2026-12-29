#!/usr/bin/env bash
# Summarize the Platform production lane from public Actions job metadata.
set -euo pipefail

unknown() {
  printf 'UNKNOWN %s\n' "$*" >&2
  exit 2
}

if [[ $# != 2 ]]; then
  unknown 'usage: production-queue-timing.sh FROM_UTC TO_UTC'
fi
from=$1
to=$2
jq -en --arg from "$from" --arg to "$to" '
  def utc: . as $value | fromdateiso8601 | (todateiso8601 == $value);
  ($from | utc) and ($to | utc) and $from < $to and ($to | fromdateiso8601) <= now
' >/dev/null 2>&1 || unknown 'use an elapsed UTC window, with timestamps such as 2026-12-21T06:00:00Z'

repository=devantler-tech/platform
# A filtered response can be capped even with pagination. Check totals and
# unique IDs before using a cohort, and check that all pages agree on its size.
# shellcheck disable=SC2016
complete_inventory='
  def inventory($key):
    if length == 0 then error("no inventory pages")
    else
      .[0].total_count as $total |
      if ($total | type) != "number"
         or any(.[]; .total_count != $total or (.[$key] | type) != "array")
      then error("inconsistent inventory pages")
      else
        [ .[] | .[$key][] ] |
        if length == $total and all(.[]; (.id | type) == "number") and
           (map(.id) | unique | length) == $total
        then . else error("incomplete inventory") end
      end
    end;
'

runs=$(gh api --paginate --slurp -X GET "repos/$repository/actions/workflows/ci.yaml/runs" \
  -f event=merge_group -f "created=$from..$to" -F per_page=100 |
  jq -c --arg from "$from" --arg to "$to" "$complete_inventory"'
    inventory("workflow_runs") |
    if any(.[]; (.head_branch | type) != "string" or
                (.created_at | fromdateiso8601 | type) != "number")
    then error("missing workflow run identity")
    else map(select((.head_branch | startswith("gh-readonly-queue/main/pr-")) and
                    .created_at >= $from and .created_at < $to)) end |
    if any(.[]; .status != "completed" or (.run_attempt | type) != "number" or
                .run_attempt < 1 or .run_attempt != (.run_attempt | floor))
    then error("unfinished run or missing attempt count")
    else map({id, attempts: .run_attempt}) end
  ') || unknown 'could not read every completed merge-group run in the window'

job_samples=$(mktemp)
trap 'rm -- "$job_samples"' EXIT

while IFS=$'\t' read -r run_id attempts; do
  for ((attempt = 1; attempt <= attempts; attempt++)); do
    gh api --paginate --slurp "repos/$repository/actions/runs/$run_id/attempts/$attempt/jobs?per_page=100" |
      jq -c --argjson attempt "$attempt" "$complete_inventory"'
        def timings:
          (.created_at | fromdateiso8601) as $created |
          (.started_at | fromdateiso8601) as $start |
          (.completed_at | fromdateiso8601) as $end |
          if $created <= $start and $start <= $end
          then {start: $start, end: $end, wait: ($start - $created)}
          else error("job timestamps out of order") end;
        inventory("jobs") |
        [ .[] | select(.name == "CI - Required Checks") ] as $checks |
        [ .[] | select(.name == "🚀 Deploy to Prod" or .name == "🚀 Nothing to deploy to Prod" or
                       (.conclusion == "skipped" and (.name | contains("Nothing to deploy to Prod")))) ] as $deploys |
        # A partial rerun only lists the jobs selected for that attempt.
        # The first attempt still establishes the complete job pair.
        if length == 0 or ($checks | length) > 1 or ($deploys | length) > 1 or
           ($attempt == 1 and (($checks | length) != 1 or ($deploys | length) != 1)) or
           any(($checks + $deploys)[]; .status != "completed" or (.conclusion | type) != "string")
        then error("required or deployment job could not be identified")
        else {
          check: (($checks[] | select(.conclusion == "success") | timings) // null),
          deploy: (($deploys[] | select(.name == "🚀 Deploy to Prod" and .conclusion == "success") | timings) // null),
          unsuccessful_deploy: any($deploys[]; .name == "🚀 Deploy to Prod" and
                                             .conclusion != "skipped" and .conclusion != "success")
        } end
      ' >>"$job_samples" || unknown "could not read timing for run $run_id attempt $attempt"
  done
done < <(jq -r '.[] | [.id, .attempts] | @tsv' <<<"$runs")

readout=$(jq -sr '
  def percentile($fraction): sort | .[((length * $fraction | ceil) - 1)];
  def metric($name):
    if length == 0 then "\($name) samples=0"
    else "\($name) samples=\(length) p50=\(percentile(0.5)) p90=\(percentile(0.9))" end;
  [ .[].check | select(. != null) ] as $checks |
  ([ .[].deploy | select(. != null) ] | sort_by(.start)) as $deploys |
  [ range(1; $deploys | length) as $i | $deploys[$i].start - $deploys[$i - 1].end ] as $gaps |
  if any($gaps[]; . < 0) then error("overlapping successful deployment jobs") else
    "merge_group_attempts=\(length) unsuccessful_deploy_jobs=\([.[]|select(.unsuccessful_deploy)]|length)",
    ($checks | map(.wait) | metric("required_check_runner_wait_seconds")),
    ($deploys | map(.wait) | metric("deploy_runner_wait_seconds")),
    ($deploys | map(.end - .start) | metric("deploy_duration_seconds")),
    ($gaps | metric("successful_deploy_gap_seconds")),
    (if ($gaps | length) == 0 or ($checks | length) == 0 then "UNKNOWN insufficient completed jobs"
     elif ($gaps | percentile(0.9)) >= 300 then "ABOVE_TARGET deploy_gap_p90_seconds>=300"
     else "WITHIN_TARGET deploy_gap_p90_seconds<300" end)
  end
' "$job_samples") || unknown 'could not interpret the job timestamps'
printf '%s\n' "$readout"
case "${readout##*$'\n'}" in
  WITHIN_TARGET*) exit 0 ;;
  ABOVE_TARGET*) exit 1 ;;
  *) exit 2 ;;
esac
