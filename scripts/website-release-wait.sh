#!/usr/bin/env bash
# Read the website scheduler's current production turn.
# WAIT and CLEAR exit 0. UNKNOWN exits 2.
set -euo pipefail
export GH_PROMPT_DISABLED=1

readonly repository=devantler-tech/business-site
readonly lifetime_seconds=1200

clear() {
  verify_main
  printf 'CLEAR %s\n' "$1"
  exit 0
}

unknown() {
  printf 'UNKNOWN %s\n' "$1"
  exit 2
}

api() {
  gh api "repos/$repository/$1"
}

main_head() {
  api git/ref/heads/main | jq -ser '
    select(length == 1) | .[0] | select(.ref == "refs/heads/main" and .object.type == "commit")
    | .object.sha | select(type == "string" and test("^[0-9a-f]{40}$"))'
}

verify_main() {
  local tip
  tip="$(main_head)" || unknown 'website main could not be rechecked'
  [[ "$tip" == "$source" ]] || unknown 'website main moved during the check'
}

latest_run() {
  local workflow="$1" event="$2" wanted_status="${3:-}"
  api "actions/workflows/$workflow/runs?branch=main&event=$event&head_sha=$source&per_page=1${wanted_status:+&status=$wanted_status}" |
    jq -sec --arg sha "$source" --arg repo "$repository" --arg event "$event" \
      --arg path ".github/workflows/$workflow" --arg wanted_status "$wanted_status" '
      def count: type == "number" and . >= 0 and floor == .;
      select(length == 1) | .[0]
      | select((.total_count | count) and (.workflow_runs | type) == "array"
          and (.workflow_runs | length) == ([.total_count, 1] | min))
      | .workflow_runs | select(all(.[];
          (.id | count and . > 0) and (.run_attempt | count and . > 0)
          and .head_branch == "main" and .head_sha == $sha and .event == $event
          and .path == $path and .head_repository.full_name == $repo
          and (.status | IN("completed", "in_progress", "queued", "requested", "waiting", "pending"))
          and ($wanted_status == "" or .status == $wanted_status)
          and (.status != "completed" or (.conclusion | type) == "string")))'
}

completed_wait_epoch() {
  local attempt
  attempt="$(jq -er '.[0].run_attempt | tostring | select(test("^[1-9][0-9]{0,5}$"))' <<<"$schedule")" ||
    return 1
  api "actions/runs/$run_id/attempts/$attempt/jobs?per_page=100" |
    jq -ser --arg sha "$source" --argjson id "$run_id" --argjson attempt "$attempt" '
    select(length == 1) | .[0]
    | select((.jobs | type) == "array" and .total_count == (.jobs | length)
        and .total_count <= 100 and all(.jobs[]; (.name | type) == "string"))
    | [.jobs[] | select(.name == "select")] | select(length == 1) | .[0]
    | select(.head_sha == $sha and .run_id == $id and .run_attempt == $attempt
        and .status == "completed" and (.conclusion | type) == "string")
    | if .conclusion != "success" then "" else
        select((.steps | type) == "array" and all(.steps[]; (.name | type) == "string"))
        | [.steps[] | select(.name == "Website release waiting for Platform")]
        | if length == 0 then "" else select(length == 1) | .[0]
          | select(.status == "completed" and (.conclusion | type) == "string")
          | if .conclusion == "success" then
              .completed_at as $raw | ($raw | fromdateiso8601) as $epoch
              | select(($epoch | todateiso8601) == $raw) | $epoch
            else "" end
          end
      end'
}

source="$(main_head)" || unknown 'website main is unreadable'
# A newer scheduled run can be queued behind the release that is waiting for CI.
schedule="$(latest_run auto-release-runtime.yaml schedule in_progress)" ||
  unknown 'running scheduled release is unreadable'
if [[ "$schedule" == '[]' ]]; then
  schedule="$(latest_run auto-release-runtime.yaml schedule)" || unknown 'scheduled release run is unreadable'
fi
schedule_state="$(jq -er '.[0].status // "absent"' <<<"$schedule")" ||
  unknown 'scheduled release status is unreadable'
case "$schedule_state" in
  in_progress) ;;
  completed)
    jq -e '.[0].conclusion == "success"' <<<"$schedule" >/dev/null ||
      clear 'the scheduled release did not succeed'
    ;;
  *) clear 'no running or successful scheduled release at the current website source' ;;
esac
run_id="$(jq -er '.[0].id | tostring | select(test("^[1-9][0-9]{0,14}$"))' <<<"$schedule")" ||
  unknown 'scheduled release run has an invalid ID'

if [[ "$schedule_state" == in_progress ]]; then
  # Reserve a bounded turn while the scheduler waits for main CI, before it can announce a wait.
  observed="$(jq -er '.[0].run_started_at as $raw | ($raw | fromdateiso8601) as $epoch
    | select(($epoch | todateiso8601) == $raw) | $epoch' <<<"$schedule")" ||
    unknown 'scheduled release start time is unreadable'
else
  observed="$(completed_wait_epoch)" || unknown 'scheduled release wait step is unreadable'
fi
[[ -n "$observed" ]] || clear 'the current run recorded no website wait'
now="$(date -u +%s)" || unknown 'clock is unreadable'
[[ "$observed" =~ ^[0-9]+$ && "$now" =~ ^[0-9]+$ ]] || unknown 'wait time is invalid'
((observed <= now)) || unknown 'wait time is in the future'
((now - observed < lifetime_seconds)) || clear 'the website wait expired'

ci="$(latest_run ci.yaml push)" || unknown 'website main CI is unreadable'
if [[ "$schedule_state" == in_progress ]]; then
  jq -e '.[0] | .status != "completed" or .conclusion == "success"' <<<"$ci" >/dev/null ||
    clear 'CI did not pass for the current website source'
else
  jq -e '.[0] | .status == "completed" and .conclusion == "success"' <<<"$ci" >/dev/null ||
    clear 'the current website source is waiting for successful CI'
fi

tag="$(api releases/latest | jq -ser '
  def timestamp: . as $raw | type == "string" and (fromdateiso8601 | todateiso8601) == $raw;
  select(length == 1) | .[0] | select(.draft == false and .prerelease == false
    and (.published_at | timestamp))
  | .tag_name | select(type == "string" and test("^v[0-9]+\\.[0-9]+\\.[0-9]+$"))')" ||
  unknown 'current website release is unreadable'
relation="$(api "compare/$tag...$source" | jq -ser '
  select(length == 1) | .[0].status | select(. == "ahead" or . == "behind" or . == "identical")')" ||
  unknown 'the release could not be compared with the current website source'
[[ "$relation" == ahead ]] || clear 'the website source has been released'

verify_main
until="$(jq -nr --argjson time "$((observed + lifetime_seconds))" '$time | todateiso8601')" ||
  unknown 'wait expiry is unreadable'
printf 'WAIT %s run=%s until=%s\n' "$source" "$run_id" "$until"
