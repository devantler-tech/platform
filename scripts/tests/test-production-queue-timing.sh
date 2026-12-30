#!/usr/bin/env bash
set -euo pipefail

script_dir=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
fixture_dir=$(mktemp -d)
trap 'rm -r -- "$fixture_dir"' EXIT

cat >"$fixture_dir/gh" <<'STUB'
#!/usr/bin/env bash
set -euo pipefail
case "$*" in
  *'/actions/workflows/ci.yaml/runs '*)
    attempts=1
    if [[ "$TIMING_FIXTURE" == partial ]]; then attempts=2; fi
    printf '[{"total_count":2,"workflow_runs":[{"id":10,"run_attempt":%s,"status":"completed","head_branch":"gh-readonly-queue/main/pr-5-a","created_at":"2026-12-21T07:25:22Z"},{"id":20,"run_attempt":1,"status":"completed","head_branch":"gh-readonly-queue/main/pr-6-b","created_at":"2026-12-21T07:30:22Z"}]}]' "$attempts"
    ;;
  *'/runs/10/attempts/1/jobs?'*)
    printf '%s\n' '[{"total_count":2,"jobs":[{"id":101,"name":"🚀 Deploy to Prod","status":"completed","conclusion":"success","created_at":"2026-12-21T07:35:54Z","started_at":"2026-12-21T07:36:02Z","completed_at":"2026-12-21T07:51:12Z"},{"id":102,"name":"CI - Required Checks","status":"completed","conclusion":"success","created_at":"2026-12-21T07:51:13Z","started_at":"2026-12-21T07:51:17Z","completed_at":"2026-12-21T07:51:32Z"}]}]'
    ;;
  *'/runs/10/attempts/2/jobs?'*)
    printf '%s\n' '[{"total_count":1,"jobs":[{"id":103,"name":"CI - Required Checks","status":"completed","conclusion":"success","created_at":"2026-12-21T07:51:40Z","started_at":"2026-12-21T07:51:44Z","completed_at":"2026-12-21T07:51:55Z"}]}]'
    ;;
  *'/runs/20/attempts/1/jobs?'*)
    start=2026-12-21T07:52:07Z
    total=2
    case "$TIMING_FIXTURE" in
      delayed) start=2026-12-21T07:57:07Z ;;
      incomplete) total=3 ;;
      forbidden) exit 1 ;;
    esac
    jq -cn --arg start "$start" --argjson total "$total" '
      [{total_count:$total, jobs:[
        {id:201, name:"🚀 Deploy to Prod", status:"completed", conclusion:"success",
         created_at:"2026-12-21T07:51:58Z", started_at:$start, completed_at:"2026-12-21T08:07:17Z"},
        {id:202, name:"CI - Required Checks", status:"completed", conclusion:"success",
         created_at:"2026-12-21T08:07:17Z", started_at:"2026-12-21T08:07:23Z", completed_at:"2026-12-21T08:07:35Z"}
      ]}]'
    ;;
  *) exit 88 ;;
esac
STUB
chmod +x "$fixture_dir/gh"

check() {
  local scenario=$1 expected_status=$2 expected_output=$3
  local output status=0
  output=$(TIMING_FIXTURE="$scenario" PATH="$fixture_dir:$PATH" \
    bash "$script_dir/production-queue-timing.sh" 2026-12-21T07:00:00Z 2026-12-21T08:00:00Z 2>&1) || status=$?
  if [[ "$status" != "$expected_status" || "$output" != *"$expected_output"* ]]; then
    printf 'FAIL %s (exit %s)\n%s\n' "$scenario" "$status" "$output" >&2
    exit 1
  fi
  printf 'PASS %s\n' "$scenario"
}

check healthy 0 'successful_deploy_gap_seconds samples=1 p50=55 p90=55'
check delayed 1 'ABOVE_TARGET deploy_gap_p90_seconds>=300'
check partial 0 'merge_group_attempts=3 unsuccessful_deploy_jobs=0'
check incomplete 2 'UNKNOWN could not read timing for run 20 attempt 1'
check forbidden 2 'UNKNOWN could not read timing for run 20 attempt 1'
