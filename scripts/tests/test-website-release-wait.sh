#!/usr/bin/env bash
# Exercise the Website release wait check with fixed API responses and a fixed clock.
set -euo pipefail

script_dir=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
fixture=$(mktemp -d "${TMPDIR:-/tmp}/pl9271-test.XXXXXX")
trap 'rm -r -- "$fixture"' EXIT
mkdir -p "$fixture/bin" "$fixture/baseline" "$fixture/responses"
export WEBSITE_WAIT_FIXTURE="$fixture" WEBSITE_WAIT_REAL_DATE
export WEBSITE_WAIT_HEAD=aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa
WEBSITE_WAIT_REAL_DATE=$(command -v date)

cat >"$fixture/bin/date" <<'STUB'
#!/usr/bin/env bash
if [[ $# == 2 && $1 == -u && $2 == +%s ]]; then
  printf '%s\n' 1798718400 # 2026-12-31T12:00:00Z
else
  exec "$WEBSITE_WAIT_REAL_DATE" "$@"
fi
STUB

cat >"$fixture/bin/gh" <<'STUB'
#!/usr/bin/env bash
set -euo pipefail
fixture=$WEBSITE_WAIT_FIXTURE
repo=devantler-tech/business-site
reject() {
  printf '%s\n' "$*" >>"$fixture/unexpected"
  exit 88
}
[[ ${1-} == api ]] || reject "$@"
shift
while (($# > 1)); do
  case "$1 $2" in
    '-X GET'|'--method GET'|'--hostname github.com') shift 2 ;;
    *) reject "$@" ;;
  esac
done
[[ $# == 1 ]] || reject "$@"
case "$1" in
  "repos/$repo/git/ref/heads/main")
    response=head
    if [[ -e "$fixture/read-head" ]]; then response=recheck; fi
    touch "$fixture/read-head"
    ;;
  "repos/$repo/actions/workflows/auto-release-runtime.yaml/runs?branch=main&event=schedule&head_sha=$WEBSITE_WAIT_HEAD&per_page=1&status=in_progress") response=active_schedule ;;
  "repos/$repo/actions/workflows/auto-release-runtime.yaml/runs?branch=main&event=schedule&head_sha=$WEBSITE_WAIT_HEAD&per_page=1") response=schedule ;;
  "repos/$repo/actions/runs/42/attempts/2/jobs?per_page=100") response=jobs ;;
  "repos/$repo/actions/workflows/ci.yaml/runs?branch=main&event=push&head_sha=$WEBSITE_WAIT_HEAD&per_page=1") response=ci ;;
  "repos/$repo/releases/latest") response=release ;;
  "repos/$repo/compare/v1.2.3...$WEBSITE_WAIT_HEAD") response=compare ;;
  *) reject "$@" ;;
esac
printf '%s\n' "$response" >>"$fixture/requests"
if [[ -f "$fixture/unreadable" && $(cat "$fixture/unreadable") == "$response" ]]; then
  printf '%s\n' 'API read failed' >&2
  exit 1
fi
cat "$fixture/responses/$response.json"
STUB
chmod +x "$fixture/bin/date" "$fixture/bin/gh"

jq -n --arg sha "$WEBSITE_WAIT_HEAD" '{ref:"refs/heads/main",object:{type:"commit",sha:$sha}}' >"$fixture/baseline/head.json"
cp "$fixture/baseline/head.json" "$fixture/baseline/recheck.json"
printf '%s\n' '{"total_count":0,"workflow_runs":[]}' >"$fixture/baseline/active_schedule.json"
jq -n --arg sha "$WEBSITE_WAIT_HEAD" '{total_count:2,workflow_runs:[{
  id:42,run_attempt:2,head_branch:"main",head_sha:$sha,event:"schedule",
  path:".github/workflows/auto-release-runtime.yaml",head_repository:{full_name:"devantler-tech/business-site"},
  status:"completed",conclusion:"success"
}]}' >"$fixture/baseline/schedule.json"
jq -n --arg sha "$WEBSITE_WAIT_HEAD" '{total_count:2,jobs:[
  {name:"select",head_sha:$sha,run_id:42,run_attempt:2,status:"completed",conclusion:"success",steps:[
    {name:"Website release waiting for Platform",status:"completed",conclusion:"success",completed_at:"2026-12-31T11:55:00Z"}
  ]},
  {name:"release",head_sha:$sha,run_id:42,run_attempt:2,status:"completed",conclusion:"skipped",steps:[]}
]}' >"$fixture/baseline/jobs.json"
jq -n --arg sha "$WEBSITE_WAIT_HEAD" '{total_count:2,workflow_runs:[{
  id:73,run_attempt:1,head_branch:"main",head_sha:$sha,event:"push",
  path:".github/workflows/ci.yaml",head_repository:{full_name:"devantler-tech/business-site"},
  status:"completed",conclusion:"success"
}]}' >"$fixture/baseline/ci.json"
printf '%s\n' '{"tag_name":"v1.2.3","published_at":"2026-12-31T09:00:00Z","draft":false,"prerelease":false}' >"$fixture/baseline/release.json"
printf '%s\n' '{"status":"ahead"}' >"$fixture/baseline/compare.json"

exercise() {
  local scenario=$1 expected_status=$2 expected=$3
  local output status=0 response change
  shift 3
  rm -f "$fixture/unexpected" "$fixture/unreadable" "$fixture/read-head" "$fixture/requests"
  cp "$fixture/baseline/"*.json "$fixture/responses/"
  while (($#)); do
    response=$1 change=$2
    shift 2
    case "$change" in
      unreadable) printf '%s\n' "$response" >"$fixture/unreadable" ;;
      malformed) printf '%s\n' 'not JSON' >"$fixture/responses/$response.json" ;;
      *) jq "$change" "$fixture/baseline/$response.json" >"$fixture/responses/$response.json" ;;
    esac
  done
  output=$(PATH="$fixture/bin:$PATH" bash "$script_dir/website-release-wait.sh" 2>"$fixture/stderr") || status=$?
  if [[ -e "$fixture/unexpected" ]]; then
    printf 'FAIL %s, unexpected GitHub request\n' "$scenario" >&2
    cat "$fixture/unexpected" >&2
    exit 1
  fi
  if [[ $status != "$expected_status" || ($output != "$expected" && $output != "$expected "*) ]]; then
    printf 'FAIL %s (expected %s and exit %s, got exit %s)\n%s\n' "$scenario" "$expected" "$expected_status" "$status" "$output" >&2
    cat "$fixture/stderr" >&2
    exit 1
  fi
  printf 'PASS %s\n' "$scenario"
}

exercise 'fresh wait on the current head' 0 "WAIT $WEBSITE_WAIT_HEAD run=42 until=2026-12-31T12:15:00Z"
diff -u <(printf '%s\n' head active_schedule schedule jobs ci release compare recheck) "$fixture/requests"
exercise 'receipt exactly 20 minutes old' 0 CLEAR jobs '.jobs[0].steps[0].completed_at = "2026-12-31T11:40:00Z"'
exercise 'wait step was skipped' 0 CLEAR jobs '.jobs[0].steps[0] |= (.conclusion = "skipped" | .completed_at = null)'
exercise 'no scheduled run for the head' 0 CLEAR schedule '.total_count = 0 | .workflow_runs = []'
exercise 'latest CI is queued' 0 CLEAR ci '.workflow_runs[0] |= (.status = "queued" | .conclusion = null)'
exercise 'latest CI failed' 0 CLEAR ci '.workflow_runs[0].conclusion = "failure"'
exercise 'successful CI is for another head' 2 UNKNOWN ci '.workflow_runs[0].head_sha = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"'
exercise 'main moved during the reads' 2 UNKNOWN recheck '.object.sha = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"'
exercise 'main moved while checking for a wait' 2 UNKNOWN \
  schedule '.total_count = 0 | .workflow_runs = []' \
  recheck '.object.sha = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"'
exercise 'head is the published release' 0 CLEAR compare '.status = "identical"'
exercise 'head is behind the published release' 0 CLEAR compare '.status = "behind"'
exercise 'head and published release diverged' 2 UNKNOWN compare '.status = "diverged"'
exercise 'latest release cannot be read' 2 UNKNOWN release unreadable
exercise 'latest release has an invalid publication date' 2 UNKNOWN release '.published_at = "2026-02-31T09:00:00Z"'
exercise 'main ref is malformed JSON' 2 UNKNOWN head malformed
exercise 'scheduled runs list is missing its first run' 2 UNKNOWN schedule '.workflow_runs = []'
exercise 'jobs response is incomplete' 2 UNKNOWN jobs '.total_count += 1'
exercise 'select job belongs to another attempt' 2 UNKNOWN jobs '.jobs[0].run_attempt = 1'
exercise 'completed wait step has no timestamp' 2 UNKNOWN jobs 'del(.jobs[0].steps[0].completed_at)'
exercise 'completed wait timestamp has extra text' 2 UNKNOWN jobs '.jobs[0].steps[0].completed_at += " invalid"'

running_schedule='.workflow_runs[0] |= (.status = "in_progress" | .conclusion = null | .run_started_at = "2026-12-31T11:54:00Z")'
running_wait="WAIT $WEBSITE_WAIT_HEAD run=42 until=2026-12-31T12:14:00Z"
exercise 'running scheduler reserves production while CI is pending' 0 "$running_wait" \
  schedule "$running_schedule" ci '.workflow_runs[0] |= (.status = "pending" | .conclusion = null)'
diff -u <(printf '%s\n' head active_schedule schedule ci release compare recheck) "$fixture/requests"
exercise 'running scheduler reserves production while CI is missing' 0 "$running_wait" \
  schedule "$running_schedule" ci '.total_count = 0 | .workflow_runs = []'
exercise 'running scheduler reserves production when CI passed' 0 "$running_wait" schedule "$running_schedule"
exercise 'running scheduler clears when CI failed' 0 CLEAR \
  schedule "$running_schedule" ci '.workflow_runs[0].conclusion = "failure"'
exercise 'running scheduler clears when CI was cancelled' 0 CLEAR \
  schedule "$running_schedule" ci '.workflow_runs[0].conclusion = "cancelled"'
exercise 'running scheduler clears exactly 20 minutes after it started' 0 CLEAR \
  schedule "$running_schedule | .workflow_runs[0].run_started_at = \"2026-12-31T11:40:00Z\""
exercise 'running scheduler clears when the head is already released' 0 CLEAR \
  schedule "$running_schedule" compare '.status = "identical"'
exercise 'queued scheduler does not reserve production' 0 CLEAR \
  schedule "$running_schedule | .workflow_runs[0].status = \"queued\""
exercise 'running scheduler has a malformed start timestamp' 2 UNKNOWN \
  schedule "$running_schedule | .workflow_runs[0].run_started_at = \"2026-02-31T11:54:00Z\""
exercise 'running scheduler has no start timestamp' 2 UNKNOWN \
  schedule "$running_schedule | del(.workflow_runs[0].run_started_at)"
exercise 'running scheduler started in the future' 2 UNKNOWN \
  schedule "$running_schedule | .workflow_runs[0].run_started_at = \"2026-12-31T12:00:01Z\""

running_schedule_response=$(jq -c ".total_count = 1 | $running_schedule" "$fixture/baseline/schedule.json")
queued_schedule='.workflow_runs[0] |= (.id = 43 | .run_attempt = 1 | .status = "queued" | .conclusion = null | del(.run_started_at))'
exercise 'older running scheduler still reserves production ahead of a newer queued run' 0 "$running_wait" \
  active_schedule "$running_schedule_response" schedule "$queued_schedule" \
  ci '.workflow_runs[0] |= (.status = "pending" | .conclusion = null)'
diff -u <(printf '%s\n' head active_schedule ci release compare recheck) "$fixture/requests"
exercise 'active schedule query returns a queued run' 2 UNKNOWN \
  active_schedule "$running_schedule_response | $queued_schedule"
diff -u <(printf '%s\n' head active_schedule) "$fixture/requests"
exercise 'active schedule query cannot be read' 2 UNKNOWN active_schedule unreadable
diff -u <(printf '%s\n' head active_schedule) "$fixture/requests"
