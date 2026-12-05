#!/usr/bin/env bash
# Prove the Agentic Engineer lane's schedule Job keeps kagent's scheduled run equal to its manifest.
#
# kagent keeps scheduled runs in its database, so the Job writes the daily run through kagent's
# ScheduledRunService: it creates the schedule when it is missing, updates it when it differs,
# leaves an equal one alone, and fails rather than guess when the schedules it finds are
# ambiguous or a call fails. This runs the Job's real script under `sh`, against a stub `grpcurl`
# that plays the API, and checks the manifest's decisions: a run has no time limit (maintainer
# decision, 2026-11-09), Flux recreates the Job on every change, and kagent serves reflection.
set -euo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
lane="${root}/k8s/providers/hetzner/apps/agent-schedules"
job="${lane}/job-schedule.yaml"
release="${root}/k8s/bases/infrastructure/kagent/helm-release-control-plane.yaml"
work="$(mktemp -d)"
completed=0
# Remove the work directory on exit, and fail any exit that did not reach the final PASS.
cleanup() {
  rm -rf "${work}"
  if [[ "${completed}" != 1 ]]; then
    printf 'FAIL: agentic-engineer schedule: aborted before completion\n' >&2
    exit 1
  fi
}
trap cleanup EXIT
# Print one failure reason and stop.
fail() {
  printf 'FAIL: agentic-engineer schedule: %s\n' "$1" >&2
  exit 1
}
for tool in jq kubectl sh shellcheck yq; do
  command -v "${tool}" >/dev/null || fail "${tool} is required"
done

container='.spec.template.spec.containers[] | select(.name == "schedule")'
# env <name>: the literal value the manifest gives one environment variable.
env_value() { yq "${container} | .env[] | select(.name == \"$1\") | .value" "${job}"; }

kubectl kustomize "${lane}" >"${work}/manifests.yaml"
job_name=agentic-engineer-schedule
rendered_job="$(NAME="${job_name}" yq -o=json -I=0 \
  'select(.kind == "Job" and .metadata.name == strenv(NAME))' "${work}/manifests.yaml")"
[[ "$(jq -cer '[.spec.template.spec.containers[] | select(.name == "schedule") | .command, .args]' <<<"${rendered_job}")" == '[["/bin/sh"],["/schedule/reconcile-schedule.sh"]]' ]] ||
  fail 'the Job must run the shared schedule script'
jq -e '.spec.template.spec.containers[] | select(.name == "schedule") |
  any(.volumeMounts[]; .name == "schedule" and .mountPath == "/schedule" and .readOnly == true)' \
  <<<"${rendered_job}" >/dev/null || fail 'the shared schedule script is not mounted read-only'
config_map="$(jq -er '.spec.template.spec.volumes[] | select(.name == "schedule") | .configMap.name' <<<"${rendered_job}")"
NAME="${config_map}" yq -r \
  'select(.kind == "ConfigMap" and .metadata.name == strenv(NAME) and .metadata.namespace == "agentic-engineer") |
  .data."reconcile-schedule.sh"' "${work}/manifests.yaml" >"${work}/schedule.sh"
[[ -s "${work}/schedule.sh" ]] || fail 'the Job references a missing schedule script'
shellcheck -s sh "${work}/schedule.sh"

# Flux recreates the Job when its mounted script changes.
cp -R "${lane}" "${work}/changed-lane"
yq -i '(.configMapGenerator[] | select(.name == "kagent-schedule-reconciler").literals[0]) += "\n# Check the ConfigMap hash changes with the script.\n"' \
  "${work}/changed-lane/kustomization.yaml"
changed_job="$(kubectl kustomize "${work}/changed-lane" | NAME="${job_name}" yq -o=json -I=0 \
  'select(.kind == "Job" and .metadata.name == strenv(NAME))')"
changed_config_map="$(jq -er '.spec.template.spec.volumes[] | select(.name == "schedule") | .configMap.name' <<<"${changed_job}")"
[[ "${changed_config_map}" != "${config_map}" ]] ||
  fail 'a script change did not change the Job template'

# The manifest's decisions.
[[ -z "$(find "${lane}" -name '*.yaml' -exec grep -l '^kind: CronJob$' {} +)" ]] ||
  fail 'the lane still has a CronJob; kagent schedules the run'
[[ "$(yq '.metadata.annotations["kustomize.toolkit.fluxcd.io/force"]' "${job}")" == enabled ]] ||
  fail 'Flux cannot recreate the Job, so a change would never reach kagent'
[[ "$(yq '.spec.template.spec.restartPolicy' "${job}")" == Never ]] || fail 'the Job does not run once per attempt'
# Flux substitutes braced variables in apps manifests, which would rewrite the script in prod only.
if grep -Fq "\${" "${work}/schedule.sh"; then
  fail 'the script uses a braced variable, which Flux would substitute'
fi
timeout="$(env_value EXECUTION_TIMEOUT)"
[[ "${timeout}" =~ ^[0-9]+s$ ]] || fail "the execution timeout ${timeout} is not a whole number of seconds"
# kagent cancels a run at its deadline; a deadline under a year would be a run time limit.
((${timeout%s} >= 31536000)) || fail "the execution timeout ${timeout} would cut a run off"
[[ "$(env_value PAUSED)" =~ ^(true|false)$ ]] || fail 'PAUSED is not a boolean'
[[ "$(env_value SCHEDULE)" =~ ^[^[:space:]]+([[:space:]][^[:space:]]+){4}$ ]] ||
  fail 'the schedule is not five cron fields, which kagent requires'
# The pace decides what the lane spends, so only the reviewed one passes: 05:15 and 17:15 every day (the
# monorepo's cadence guide, The kagent lane; #6834).
[[ "$(env_value SCHEDULE)" == '15 5,17 * * *' ]] ||
  fail "the schedule $(env_value SCHEDULE) is not the reviewed pace"
[[ -n "$(env_value TIME_ZONE)" && "$(env_value TIME_ZONE)" != Local ]] ||
  fail 'the time zone is not a fixed IANA zone, which kagent requires'
request_id="$(yq "${container} | .env[] | select(.name == \"REQUEST_ID\") | .valueFrom.fieldRef.fieldPath" "${job}")"
[[ "${request_id}" == "metadata.labels['batch.kubernetes.io/controller-uid']" ]] ||
  fail 'the create request ID is not the Job uid, so a retried create could make a second schedule'
[[ "$(yq '.spec.values.config.server.grpcReflection' "${release}")" == true ]] ||
  fail 'kagent does not serve gRPC reflection, which grpcurl needs to read its API'

# The stub records each call (method, request, flags) and answers from the scenario's files:
# list-<n>.json for the nth ListScheduledRuns, create.json, update.json and executions.json.
# A file holding `fail` makes that call fail as grpcurl does on a gRPC error.
mkdir -p "${work}/bin"
cat >"${work}/bin/grpcurl" <<'STUB'
#!/usr/bin/env bash
set -euo pipefail
dir="${STUB_DIR:?}"
method="${*: -1}"
method="${method##*/}"
printf '%s\n' "$*" >>"${dir}/flags"
printf '%s\n' "${method}" >>"${dir}/calls"
jq -c . >>"${dir}/requests"
if [[ "${STUB_REQUIRE_INVOCATION:-}" == 1 ]]; then
  [[ "${KAGENT_INVOCATION_TOKEN:-}" == projected.token.fixture &&
    " $* " == *' -expand-headers -rpc-header Authorization: Bearer ${KAGENT_INVOCATION_TOKEN} '* ]] ||
    { printf '%s\n' 'missing scheduler workload authorization' >&2; exit 1; }
fi
case "${method}" in
  GetCurrentUser)
    [[ " $* " == *' -expand-headers '* && " $* " == *' -rpc-header Authorization: Bearer ${KAGENT_INVOCATION_TOKEN} '* ]]
    [[ "${KAGENT_INVOCATION_TOKEN:-}" == projected.token.fixture ]]
    reply="${dir}/user.json"
    ;;
  ListScheduledRuns) reply="${dir}/list-$(grep -c '^ListScheduledRuns$' "${dir}/calls").json" ;;
  CreateScheduledRun) reply="${dir}/create.json" ;;
  GetScheduledRun) reply="${dir}/get.json" ;;
  UpdateScheduledRun) reply="${dir}/update.json" ;;
  GetTask)
    [[ " $* " == *' -H a2a-version:1.0 '* ]] || {
      printf 'missing A2A 1.0 protocol version\n' >&2
      exit 1
    }
    reply="${dir}/task.json"
    ;;
  ListScheduledRunExecutions)
    reply="${dir}/executions.json"
    [[ -f "${reply}" ]] || { printf '%s\n' '{"executions":[]}'; exit 0; }
    ;;
  *) printf 'unexpected method %s\n' "${method}" >&2; exit 1 ;;
esac
[[ -f "${reply}" ]] || { printf 'no reply for %s\n' "${method}" >&2; exit 1; }
if [[ "$(cat "${reply}")" == fail ]]; then
  printf 'ERROR:\n  Code: Unavailable\n  Message: connection refused\n' >&2
  exit 1
fi
cat "${reply}"
STUB
chmod +x "${work}/bin/grpcurl"

# run <scenario> [KEY=value ...]: runs the script with the manifest's environment and optional
# overrides for another scheduled role. The scenario's reply files must be in place first.
run() {
  local dir="${work}/$1" status=0 name
  shift
  mkdir -p "${dir}"
  : >"${dir}/calls"
  : >"${dir}/requests"
  : >"${dir}/flags"
  local -a environment=(PATH="${work}/bin:${PATH}" STUB_DIR="${dir}" REQUEST_ID=job-uid-1)
  for name in NAME AGENT_NAMESPACE AGENT_NAME SCHEDULE TIME_ZONE PAUSED EXECUTION_TIMEOUT PROMPT; do
    environment+=("${name}=$(env_value "${name}")")
  done
  env -i "${environment[@]}" "$@" sh -e "${work}/schedule.sh" >"${dir}/out" 2>&1 || status=$?
  printf '%s' "${status}"
}
# calls <scenario> <method>: how many times a scenario called one method.
calls() { grep -c "^$2\$" "${work}/$1/calls" || true; }
# request <scenario> <method>: the last request a scenario sent to one method.
request() {
  paste -d '\t' "${work}/$1/calls" "${work}/$1/requests" | awk -F '\t' -v m="$2" '$1 == m {r = $2} END {print r}'
}
# scenario <name>: makes a scenario's directory and prints its path.
scenario() { mkdir -p "${work}/$1" && printf '%s' "${work}/$1"; }
# schedule <config>: a ScheduledRun as the API returns it, for the lane's agent.
schedule() {
  jq -cn --argjson config "$1" --arg id "${2:-run-1}" '{id: $id, creator: "admin@kagent.dev",
    agent: {namespace: "agentic-engineer", name: "agentic-engineer"}, config: $config,
    etag: "etag-1", nextExecutionTime: null}'
}
# reply <schedule>: a create or update reply carrying one schedule.
reply() { jq -c '{scheduledRun: .}' <<<"$1"; }

# A missing schedule is created, once, with the manifest's config and the Job's request ID.
dir="$(scenario missing)"
printf '{"scheduledRuns":[],"page":{"nextPageToken":""}}' >"${dir}/list-1.json"
want_placeholder='{"name":"agentic-engineer-daily"}'
reply "$(schedule "${want_placeholder}")" >"${dir}/create.json"
[[ "$(run missing)" == 0 ]] || fail "a missing schedule was not created: $(cat "${dir}/out")"
[[ "$(calls missing CreateScheduledRun)" == 1 && "$(calls missing UpdateScheduledRun)" == 0 ]] ||
  fail 'a missing schedule was not created exactly once'
created="$(request missing CreateScheduledRun)"
want="$(jq -c .config <<<"${created}")"
expected="$(jq -cn --arg name "$(env_value NAME)" --arg schedule "$(env_value SCHEDULE)" \
  --arg timeZone "$(env_value TIME_ZONE)" --arg prompt "$(env_value PROMPT)" \
  --argjson paused "$(env_value PAUSED)" --arg timeout "$(env_value EXECUTION_TIMEOUT)" \
  '{name: $name, schedule: $schedule, timeZone: $timeZone, prompt: $prompt, paused: $paused,
    executionTimeout: $timeout}')"
[[ "${want}" == "${expected}" ]] || fail "the created config is not the manifest's: ${want}"
[[ "$(jq -c .agent <<<"${created}")" == '{"namespace":"agentic-engineer","name":"agentic-engineer"}' ]] ||
  fail "the schedule does not target the lane's agent: ${created}"
[[ "$(jq -r .requestId <<<"${created}")" == job-uid-1 ]] || fail 'the create did not carry the Job uid'
grep -q '^created scheduled run run-1: ' "${dir}/out" || fail "a create was not reported: $(cat "${dir}/out")"

token_file="${work}/scheduler-token"
printf '%s\n' 'projected.token.fixture' >"${token_file}"
scheduler_user=system:serviceaccount:agentic-engineer:schedule
dir="$(scenario workload-owner)"
jq -cn --arg user "${scheduler_user}" '{claims:{username:$user}}' >"${dir}/user.json"
printf '%s\n' '{"scheduledRuns":[]}' >"${dir}/list-1.json"
reply "$(schedule "${want}")" >"${dir}/create.json"
[[ "$(run workload-owner STUB_REQUIRE_INVOCATION=1 "KAGENT_TOKEN_FILE=${token_file}" \
  "KAGENT_SCHEDULER_USER=${scheduler_user}")" == 0 ]] ||
  fail "a verified scheduler could not reconcile its schedule: $(cat "${dir}/out")"
[[ "$(calls workload-owner GetCurrentUser)" == 1 &&
"$(head -n 1 "${dir}/calls")" == GetCurrentUser &&
"$(calls workload-owner CreateScheduledRun)" == 1 ]] || fail 'the workload did not verify its identity before creating'
! grep -Fq 'projected.token.fixture' "${dir}/flags" "${dir}/out" ||
  fail 'the projected token reached the command arguments or output'

dir="$(scenario wrong-workload-owner)"
printf '%s\n' '{"claims":{"username":"different"}}' >"${dir}/user.json"
[[ "$(run wrong-workload-owner STUB_REQUIRE_INVOCATION=1 "KAGENT_TOKEN_FILE=${token_file}" \
  "KAGENT_SCHEDULER_USER=${scheduler_user}")" != 0 &&
"$(calls wrong-workload-owner GetCurrentUser)" == 1 &&
"$(calls wrong-workload-owner ListScheduledRuns)" == 0 ]] ||
  fail 'a different caller was allowed to reconcile schedules'

[[ "$(run workload-owner-no-token "KAGENT_SCHEDULER_USER=${scheduler_user}")" != 0 &&
! -s "${work}/workload-owner-no-token/calls" ]] ||
  fail 'the workload without a projected token fell back to the default caller'

# An equal schedule is left alone.
dir="$(scenario equal)"
jq -c '{scheduledRuns: [.], page: {nextPageToken: ""}}' <<<"$(schedule "${want}")" >"${dir}/list-1.json"
cat >"${dir}/executions.json" <<'JSON'
{"executions":[
  {"id":"native-1","scheduledRunId":"run-1","scheduledTime":"2026-12-03T16:15:00Z","state":"SCHEDULED_RUN_EXECUTION_STATE_SUCCEEDED","completedAt":"2026-12-03T17:10:00Z","sessionId":"session-1","taskId":"task-1","prompt":"private-native-prompt"},
  {"id":"manual-1","scheduledRunId":"run-1","manualRequestId":"manual-start","prompt":"private-manual-prompt"}
]}
JSON
[[ "$(run equal)" == 0 ]] || fail "an equal schedule failed: $(cat "${dir}/out")"
[[ "$(calls equal CreateScheduledRun)" == 0 && "$(calls equal UpdateScheduledRun)" == 0 ]] ||
  fail 'an equal schedule was written'
grep -q '^unchanged scheduled run run-1: ' "${dir}/out" || fail "an unchanged schedule was not reported: $(cat "${dir}/out")"
[[ "$(request equal ListScheduledRunExecutions)" == '{"scheduledRunId":"run-1","page":{"limit":20}}' ]] ||
  fail 'the history read was not bounded to the reconciled schedule'
sed -n 's/^Scheduler receipt //p' "${dir}/out" | jq -se '. == [{
  schedule: "agentic-engineer-daily", scheduleId: "run-1", executionId: "native-1",
  scheduledTime: "2026-12-03T16:15:00Z", state: "SCHEDULED_RUN_EXECUTION_STATE_SUCCEEDED",
  completedAt: "2026-12-03T17:10:00Z", sessionId: "session-1", taskId: "task-1"
}]' >/dev/null || fail 'the job did not report exactly the scheduled firing metadata'
! grep -Eq 'manual-1|private-(native|manual)-prompt' "${dir}/out" ||
  fail 'the job logged an interactive invocation or a prompt'
[[ "$(calls equal GetTask)" == 0 ]] || fail 'the job read the task body for a successful or manual run'

# An unavailable receipt read leaves successful schedule reconciliation successful.
dir="$(scenario history-unavailable)"
cp "${work}/equal/list-1.json" "${dir}/list-1.json"
printf 'fail' >"${dir}/executions.json"
[[ "$(run history-unavailable)" == 0 ]] || fail 'the receipt read invalidated reconciliation'
grep -q '^Scheduler history unavailable for agentic-engineer-daily$' "${dir}/out" ||
  fail 'the failed receipt read was not identified'
! grep -q '^Scheduler receipt ' "${dir}/out" || fail 'a failed read emitted a receipt'

# A successful API reply is still unusable if it contains another schedule's history.
dir="$(scenario history-foreign)"
cp "${work}/equal/list-1.json" "${dir}/list-1.json"
jq '.executions[0].scheduledRunId = "run-2"' "${work}/equal/executions.json" >"${dir}/executions.json"
[[ "$(run history-foreign)" == 0 ]] || fail 'foreign history invalidated reconciliation'
grep -q '^Scheduler history unavailable for agentic-engineer-daily$' "${dir}/out" ||
  fail 'the foreign history was not identified'
! grep -q '^Scheduler receipt ' "${dir}/out" || fail 'the job reported a firing from another schedule'

# A terminal native failure should link the exact task and report a category only.
dir="$(scenario task-error)"
cp "${work}/equal/list-1.json" "${dir}/list-1.json"
jq '.executions[0].state = "SCHEDULED_RUN_EXECUTION_STATE_FAILED"' \
  "${work}/equal/executions.json" >"${dir}/executions.json"
cat >"${dir}/task.json" <<'JSON'
{"id":"task-1","contextId":"session-1","status":{"state":"TASK_STATE_FAILED","message":{"parts":[{"text":"API Error: 400 {\"error\":{\"details\":{\"error_code\":\"claude_code_version_too_old\"}}} private-task-result"}]}}}
JSON
[[ "$(run task-error)" == 0 ]] || fail 'the error read invalidated reconciliation'
[[ "$(request task-error GetTask)" == '{"tenant":"agentic-engineer/agentic-engineer","id":"task-1","historyLength":0}' ]] ||
  fail 'the task read did not request exactly the linked task without its history'
grep -q '^Scheduler task failure native-1: claude-client-version$' "${dir}/out" ||
  fail 'the native failure did not have the expected classification'
! grep -q 'private-task-result' "${dir}/out" || fail 'the job logged private task content'

# The runtime can replace a verbose failure message with a generic status
# while retaining the provider error in its last streamed artifact.
dir="$(scenario task-provider-artifact)"
cp "${work}/task-error/list-1.json" "${work}/task-error/executions.json" "${dir}/"
cat >"${dir}/task.json" <<'JSON'
{
  "id":"task-1",
  "contextId":"session-1",
  "status":{"state":"TASK_STATE_FAILED","message":{"parts":[{"text":"Harness runtime execution failed"}]}},
  "artifacts":[
    {"parts":[{"text":"API Error: 400 {\"type\":\"error\",\"error\":{\"type\":\"invalid_request_error\",\"message\":\"credit balance is too low\"}}"}]},
    {"parts":[{"text":"API Error: 400 {\"type\":\"error\",\"error\":{\"type\":\"invalid_request_error\",\"details\":{\"error_code\":\"claude_code_key_creator_not_member\"},\"message\":\"private-provider-response\"}}"}]}
  ]
}
JSON
[[ "$(run task-provider-artifact)" == 0 ]] || fail 'the provider artifact invalidated reconciliation'
grep -q '^Scheduler task failure native-1: claude-key-membership$' "${dir}/out" ||
  fail 'the final provider artifact did not classify the generic task failure'
! grep -q 'private-provider-response' "${dir}/out" || fail 'the job logged the provider response'

dir="$(scenario task-provider-message)"
cp "${work}/task-error/list-1.json" "${work}/task-error/executions.json" "${dir}/"
jq '.artifacts[-1].parts[0].text = "API Error: 400 Your credit balance is too low. private-provider-message"' \
  "${work}/task-provider-artifact/task.json" >"${dir}/task.json"
[[ "$(run task-provider-message)" == 0 ]] || fail 'the provider message invalidated reconciliation'
grep -q '^Scheduler task failure native-1: credit-or-spend-limit$' "${dir}/out" ||
  fail 'the final provider message did not classify the generic task failure'
! grep -q 'private-provider-message' "${dir}/out" || fail 'the job logged provider message text'

dir="$(scenario task-ordinary-artifact)"
cp "${work}/task-error/list-1.json" "${work}/task-error/executions.json" "${dir}/"
jq '.artifacts[-1].parts[0].text = "Troubleshooting notes: claude_code_version_too_old"' \
  "${work}/task-provider-artifact/task.json" >"${dir}/task.json"
[[ "$(run task-ordinary-artifact)" == 0 ]] || fail 'the ordinary artifact invalidated reconciliation'
grep -q '^Scheduler task failure native-1: unclassified$' "${dir}/out" ||
  fail 'the job classified ordinary text or an earlier artifact as the provider failure'

# A response from a different conversation cannot classify the scheduled failure.
dir="$(scenario task-foreign)"
cp "${work}/task-error/list-1.json" "${work}/task-error/executions.json" "${dir}/"
jq '.contextId = "another-session"' "${work}/task-error/task.json" >"${dir}/task.json"
[[ "$(run task-foreign)" == 0 ]] || fail 'the rejected task read invalidated reconciliation'
grep -q '^Scheduler task failure native-1: unavailable$' "${dir}/out" ||
  fail 'the response was not bound to the scheduled session'

# A long history must not cause an unbounded number of task reads.
dir="$(scenario task-bounded)"
cp "${work}/task-error/list-1.json" "${work}/task-error/task.json" "${dir}/"
jq '.executions[0] as $entry | .executions = [$entry,
  ($entry | .id = "native-2" | .taskId = "task-2"),
  ($entry | .id = "native-3" | .taskId = "task-3")]' \
  "${work}/task-error/executions.json" >"${dir}/executions.json"
[[ "$(run task-bounded)" == 0 && "$(calls task-bounded GetTask)" == 2 ]] ||
  fail 'the scheduler read more than two recent failed tasks'

# A schedule that differs, for example one paused or edited in the UI, is updated to the manifest.
dir="$(scenario drifted)"
drifted="$(jq -c '.paused = (.paused | not) | .schedule = "0 0 * * *"' <<<"${want}")"
jq -c '{scheduledRuns: [.], page: {nextPageToken: ""}}' <<<"$(schedule "${drifted}")" >"${dir}/list-1.json"
reply "$(schedule "${want}")" >"${dir}/update.json"
[[ "$(run drifted)" == 0 ]] || fail "a drifted schedule was not updated: $(cat "${dir}/out")"
[[ "$(calls drifted UpdateScheduledRun)" == 1 && "$(calls drifted CreateScheduledRun)" == 0 ]] ||
  fail 'a drifted schedule was not updated exactly once'
[[ "$(request drifted UpdateScheduledRun)" == "$(jq -cn --argjson config "${want}" \
  '{scheduledRunId: "run-1", etag: "etag-1", config: $config}')" ]] ||
  fail "the update did not send the manifest's config with the schedule's etag: $(request drifted UpdateScheduledRun)"
grep -q '^updated scheduled run run-1: ' "${dir}/out" || fail "an update was not reported: $(cat "${dir}/out")"

# An Improver deployment can reconcile its own paused schedule beside the existing Engineer.
dir="$(scenario improver)"
improver_want="$(jq -c '.name = "improver-pilot" | .schedule = "0 0,6,12,18 * * *" | .paused = true' <<<"${want}")"
improver="$(jq -c '.agent.name = "claude-improver" | .etag = "improver-1"' \
  <<<"$(schedule "${improver_want}" improver-1)")"
jq -cn --argjson engineer "$(schedule "${want}")" --argjson improver "${improver}" \
  '{scheduledRuns: [$engineer, ($improver | .config.paused = false)], page: {nextPageToken: ""}}' >"${dir}/list-1.json"
reply "${improver}" >"${dir}/update.json"
[[ "$(run improver NAME=improver-pilot AGENT_NAME=claude-improver 'SCHEDULE=0 0,6,12,18 * * *' PAUSED=true)" == 0 ]] ||
  fail "a separate Improver schedule failed: $(cat "${dir}/out")"
[[ "$(calls improver UpdateScheduledRun)" == 1 && "$(calls improver CreateScheduledRun)" == 0 ]] ||
  fail 'the Improver did not update only its existing schedule'
[[ "$(request improver UpdateScheduledRun)" == "$(jq -cn --argjson config "${improver_want}" \
  '{scheduledRunId: "improver-1", etag: "improver-1", config: $config}')" ]] ||
  fail 'the Improver updated a different schedule or failed to keep its pilot paused'

# The schedule is found on a later page, and the next page is asked for with the token given.
dir="$(scenario paged)"
other="$(schedule "$(jq -c '.name = "other"' <<<"${want}")" run-2)"
jq -c '{scheduledRuns: [.], page: {nextPageToken: "page-2"}}' <<<"${other}" >"${dir}/list-1.json"
jq -c '{scheduledRuns: [.], page: {nextPageToken: ""}}' <<<"$(schedule "${want}")" >"${dir}/list-2.json"
[[ "$(run paged)" == 0 ]] || fail "a schedule on a later page failed: $(cat "${dir}/out")"
[[ "$(calls paged ListScheduledRuns)" == 2 ]] || fail 'the script did not read every page'
[[ "$(calls paged CreateScheduledRun)" == 0 && "$(calls paged UpdateScheduledRun)" == 0 ]] ||
  fail 'a schedule on a later page was written as if missing'
[[ "$(request paged ListScheduledRuns)" == '{"page":{"limit":100,"pageToken":"page-2"}}' ]] ||
  fail "the second page was not asked for with its token: $(request paged ListScheduledRuns)"

# Two schedules with the lane's name, or one for another agent, fail without a write.
dir="$(scenario duplicated)"
jq -cn --argjson a "$(schedule "${want}")" --argjson b "$(schedule "${want}" run-3)" \
  '{scheduledRuns: [$a, $b], page: {nextPageToken: ""}}' >"${dir}/list-1.json"
[[ "$(run duplicated)" == 1 ]] || fail "duplicate schedules did not fail the Job: $(cat "${dir}/out")"
grep -q 'found 2 scheduled runs named agentic-engineer-daily' "${dir}/out" || fail 'duplicates were not named'
dir="$(scenario foreign)"
jq -c '.agent.name = "someone-else" | {scheduledRuns: [.], page: {nextPageToken: ""}}' \
  <<<"$(schedule "${want}")" >"${dir}/list-1.json"
[[ "$(run foreign)" == 1 ]] || fail "a schedule for another agent did not fail the Job: $(cat "${dir}/out")"

# A failed call fails the Job: before a write, during one, and when a write returns no schedule.
dir="$(scenario unreachable)"
printf 'fail' >"${dir}/list-1.json"
[[ "$(run unreachable)" != 0 ]] || fail 'an unreachable API did not fail the Job'
dir="$(scenario refused)"
printf '{"scheduledRuns":[],"page":{"nextPageToken":""}}' >"${dir}/list-1.json"
printf 'fail' >"${dir}/create.json"
[[ "$(run refused)" != 0 ]] || fail 'a refused create did not fail the Job'
dir="$(scenario empty)"
printf '{"scheduledRuns":[],"page":{"nextPageToken":""}}' >"${dir}/list-1.json"
printf '{}' >"${dir}/create.json"
[[ "$(run empty)" != 0 ]] || fail 'a create that returned no schedule did not fail the Job'

for name in missing equal drifted paged duplicated foreign; do
  case "${name}" in duplicated | foreign)
    [[ "$(calls "${name}" CreateScheduledRun)" == 0 && "$(calls "${name}" UpdateScheduledRun)" == 0 ]] ||
      fail "the ${name} scenario wrote a schedule"
    ;;
  esac
  # The UI shows only its own user's schedules, which a call without X-User-Id gets.
  if grep -q -e '-H' -e 'X-User-Id' "${work}/${name}/flags"; then
    fail "the ${name} scenario sent a header, so its schedule would not be the UI user's"
  fi
  grep -q -- '-plaintext' "${work}/${name}/flags" || fail "the ${name} scenario did not call kagent's plaintext port"
done

grep -Fq 'bash scripts/tests/test-agentic-engineer-schedule.sh' "${root}/.github/workflows/ci.yaml" ||
  fail 'CI does not run this test'

# A paused subscription rollout gives each Claude task its own schedule and create request.
claude_job="$(yq -o=json -I=0 'select(.kind == "Job" and .metadata.name == "claude-subscription-schedules")' "${work}/manifests.yaml")"
claude_container="$(jq -cer '.spec.template.spec.containers[] | select(.name == "schedule")' <<<"${claude_job}")"
jq -e --arg config "${config_map}" 'any(.spec.template.spec.volumes[]; .name == "schedule" and .configMap.name == $config)' \
  <<<"${claude_job}" >/dev/null || fail 'the Claude Job does not use the shared schedule script'
cat >"${work}/record-claude-entry.sh" <<'STUB'
set -eu
jq -cn --arg name "$NAME" --arg agent "$AGENT_NAME" --arg namespace "$AGENT_NAMESPACE" \
  --arg schedule "$SCHEDULE" --argjson paused "$PAUSED" --arg zone "$TIME_ZONE" \
  --arg request "$REQUEST_ID" --arg prompt "$PROMPT" \
  '{name:$name,agent:$agent,namespace:$namespace,schedule:$schedule,paused:$paused,zone:$zone,request:$request,prompt:$prompt}'
STUB
claude_entrypoint="$(jq -er '.args[0]' <<<"${claude_container}")"
shellcheck -s sh - <<<"${claude_entrypoint}"
reconcile_path=/schedule/reconcile-schedule.sh
test_reconcile_path="\"\$TEST_RECONCILER\""
claude_entrypoint="${claude_entrypoint//"${reconcile_path}"/"${test_reconcile_path}"}"
claude_environment=(JOB_UID=claude-job-1 TEST_RECONCILER="${work}/record-claude-entry.sh")
for name in AGENT_NAMESPACE TIME_ZONE SCHEDULE_ENTRIES; do
  value="$(jq -er --arg name "${name}" '.env[] | select(.name == $name).value' <<<"${claude_container}")"
  claude_environment+=("${name}=${value}")
done
claude_entries="$(env "${claude_environment[@]}" sh -ec "${claude_entrypoint}")"
jq -es '
  map([.name,.agent,.schedule]) == [
    ["claude-daily-ai-assistant","agentic-engineer-claude","50 * * * *"],
    ["claude-agentic-engineer-2","agentic-engineer-claude","20 * * * *"],
    ["claude-agent-improver","agent-improver-claude","0 0,6,12,18 * * *"]
  ] and all(.[]; (.name | sub("^claude-"; "")) as $entry |
    .paused and .zone == "Europe/Copenhagen" and .namespace == "agentic-engineer" and
    (.request == ("claude-job-1-" + $entry)) and (.prompt | contains($entry)))
' <<<"${claude_entries}" >/dev/null || fail 'the Claude Job changed a schedule, enabled a dispatch, or lost its task identity'

# The approved API state checks use a separate paused schedule with the projected workload token.
jq -e '
  .spec.template.spec |
  .serviceAccountName == "schedule" and .automountServiceAccountToken == false and
  any(.volumes[]; .name == "invocation-token" and
    .projected.sources == [{serviceAccountToken:{audience:"kagent-invocation",expirationSeconds:600,path:"token"}}]) and
  all(.initContainers[] | .volumeMounts[]?; .name != "invocation-token") and
  all(.containers[] | select(.name != "api-state-canary") | .volumeMounts[]?; .name != "invocation-token") and
  any(.containers[]; .name == "api-state-canary" and
    any(.volumeMounts[]; .name == "invocation-token" and .mountPath == "/invocation" and .readOnly == true) and
    (.env | map({key:.name,value:.value}) | from_entries |
      .AGENT_NAME == "agent-improver-claude-api" and .PAUSED == "true" and
      .TIME_ZONE == "UTC" and .EXECUTION_TIMEOUT == "180s" and
      .KAGENT_TOKEN_FILE == "/invocation/token" and
      .KAGENT_SCHEDULER_USER == "system:serviceaccount:agentic-engineer:schedule" and
      .PROMPT == "Reply with CLAUDE_API_STATE_CANARY_OK exactly. Do not use any tools."))
' <<<"${claude_job}" >/dev/null || fail 'the API canary is missing or can start without its projected scheduler identity'

native_canary_job="$(yq -o=json -I=0 'select(.kind == "Job" and .metadata.name == "claude-api-improver-native-canary")' "${work}/manifests.yaml")"
[[ -n "${native_canary_job}" ]] || fail 'the native Claude API canary seed Job is missing'
native_container="$(jq -cer '.spec.template.spec.containers[] | select(.name == "schedule")' <<<"${native_canary_job}")"
jq -e --arg config "${config_map}" '
  .spec.template.spec |
  .serviceAccountName == "claude-api-canary" and .automountServiceAccountToken == false and
  any(.volumes[]; .name == "schedule" and .configMap.name == $config) and
  any(.volumes[]; .name == "invocation-token" and
    .projected.sources == [{serviceAccountToken:{audience:"kagent-invocation",expirationSeconds:600,path:"token"}}]) and
  all(.initContainers[] | .volumeMounts[]?; .name != "invocation-token") and
  (.containers | length == 1)
' <<<"${native_canary_job}" >/dev/null || fail 'the native canary Job lost its dedicated projected identity'
jq -e '
  .command == ["/bin/sh"] and .args == ["/schedule/reconcile-schedule.sh"] and
  any(.volumeMounts[]; .name == "invocation-token" and .mountPath == "/invocation" and .readOnly == true) and
  (.env | map({key:.name,value:.value}) | from_entries |
    .NAME == "claude-api-improver-native-canary" and
    .AGENT_NAMESPACE == "agentic-engineer" and .AGENT_NAME == "agent-improver-claude-api" and
    .TIME_ZONE == "UTC" and .EXECUTION_TIMEOUT == "180s" and
    .KAGENT_TOKEN_FILE == "/invocation/token" and
    .KAGENT_SCHEDULER_USER == "system:serviceaccount:agentic-engineer:claude-api-canary" and
    .KAGENT_REQUIRE_BOUND_ACTIVATION == "true" and
    .REQUEST_ID == "claude-api-improver-native-canary-v1" and
    .PROMPT == "Reply with CLAUDE_API_STATE_CANARY_OK exactly. Do not use any tools.")
' <<<"${native_container}" >/dev/null || fail 'the native canary role, prompt or authorization changed'

# Compare the Job with the actual configuration mounted by the gate. The stages render independently.
kubectl kustomize "${root}/k8s/providers/hetzner/infrastructure" >"${work}/infrastructure.yaml"
gate="$(yq -o=json -I=0 'select(.kind == "Deployment" and .metadata.name == "claude-api-canary" and
  .metadata.namespace == "agentic-engineer")' "${work}/infrastructure.yaml" | jq -ces 'select(length == 1) | .[0]')"
gate_map="$(jq -er '.spec.template.spec.volumes[] | select(.name == "gate-config") | .configMap.name' <<<"${gate}")"
gate_config="$(NAME="${gate_map}" yq -r 'select(.kind == "ConfigMap" and .metadata.name == strenv(NAME) and
  .metadata.namespace == "agentic-engineer").data."config.json"' "${work}/infrastructure.yaml" |
  jq -ces 'select(length == 1) | .[0]')"
jq -e --argjson replicas "$(jq -er '.spec.replicas' <<<"${gate}")" --argjson gate "${gate_config}" '
  def uuid: type == "string" and test("^[0-9a-f]{8}-([0-9a-f]{4}-){3}[0-9a-f]{12}$");
  (.env | map({key:.name,value:.value}) | from_entries) as $env |
  if $env.PAUSED == "true" then
    $env.SCHEDULE == "0 0 1 1 *" and $replicas == 0 and $gate.first == null and $gate.second == null
  elif $env.PAUSED == "false" then
    $replicas == 1 and ($gate.agentUid | uuid) and ($gate.scheduleId | uuid) and
    ($gate.runtimeRevision | test("^[0-9a-f]{64}$")) and
    ($gate.scheduleOwner | test("^[A-Za-z0-9_-]+[.][A-Za-z0-9_-]+$")) and
    $gate.scheduleId == $env.KAGENT_REQUIRED_SCHEDULE_ID and $gate.scheduleOwner == $env.KAGENT_REQUIRED_SCHEDULE_CREATOR and
    ($gate.first | fromdateiso8601) as $first | ($gate.second | fromdateiso8601) as $second |
    $gate.first == $env.KAGENT_FIRST_FIRING_UTC and $gate.second == $env.KAGENT_SECOND_FIRING_UTC and
    ($first / 3600 | floor) == ($second / 3600 | floor) and $second - $first >= 180 and
    ($first % 60) == 0 and ($second % 60) == 0 and
    ($first | gmtime) as $start | ($second | gmtime) as $end |
    $env.SCHEDULE == "\($start[4]),\($end[4]) \($start[3]) \($start[2]) \($start[1] + 1) *"
  else false end
' <<<"${native_container}" >/dev/null || fail 'the rendered native canary schedule and gate disagree'

# Start the API scenarios with a paused seed regardless of the live manifest's phase.
native_env=(PAUSED=true 'SCHEDULE=0 0 1 1 *')
while IFS= read -r setting; do
  native_env+=("${setting}")
done < <(jq -r '.env[] | select(.name | IN("KAGENT_TOKEN_FILE", "PAUSED", "SCHEDULE", "KAGENT_REQUIRED_SCHEDULE_ID",
  "KAGENT_REQUIRED_SCHEDULE_CREATOR", "KAGENT_FIRST_FIRING_UTC", "KAGENT_SECOND_FIRING_UTC") | not) |
  .name + "=" + .value' <<<"${native_container}")
native_env+=(STUB_REQUIRE_INVOCATION=1 "KAGENT_TOKEN_FILE=${token_file}")
native_user="$(jq -er '.env[] | select(.name == "KAGENT_SCHEDULER_USER").value' <<<"${native_container}")"
dir="$(scenario native-canary-seed)"
jq -cn --arg user "${native_user}" '{claims:{username:$user}}' >"${dir}/user.json"
printf '%s\n' '{"scheduledRuns":[]}' >"${dir}/list-1.json"
jq -cn '{
  scheduledRun: {
    id: "12345678-9abc-4def-8123-456789abcdef", etag: "seed", nextExecutionTime: null,
    creator: "a3ViZXJuZXRlczpwbGF0Zm9ybS1wcm9k.MTIzNDU2NzgtOWFiYy00ZGVmLTgxMjMtNDU2Nzg5YWJjZGVm",
    agent: {namespace: "agentic-engineer", name: "agent-improver-claude-api"},
    config: {
      name: "claude-api-improver-native-canary", schedule: "0 0 1 1 *", timeZone: "UTC", paused: true,
      prompt: "Reply with CLAUDE_API_STATE_CANARY_OK exactly. Do not use any tools.", executionTimeout: "180s"
    }
  }
}' >"${dir}/create.json"
cp "${dir}/create.json" "${dir}/get.json"
[[ "$(run native-canary-seed "${native_env[@]}")" == 0 &&
"$(head -n 1 "${dir}/calls")" == GetCurrentUser &&
"$(calls native-canary-seed CreateScheduledRun)" == 1 &&
"$(calls native-canary-seed GetScheduledRun)" == 1 ]] || fail 'the native identity could not seed and read back its paused schedule'
sed -n 's/^Scheduler binding //p' "${dir}/out" | jq -se '
  length == 1 and (.[0] | .paused and .nextExecutionTime == null and .config == null and
    (.creator | test("^[A-Za-z0-9_-]+[.][A-Za-z0-9_-]+$")))
' >/dev/null || fail 'the seed did not emit sanitized persisted binding evidence'
native_request="$(request native-canary-seed CreateScheduledRun)"
jq -e --argjson sent "${native_request}" '
  .scheduledRun | .config.paused and .config == $sent.config and .agent == $sent.agent and
    $sent.requestId == "claude-api-improver-native-canary-v1"
' "${dir}/create.json" >/dev/null || fail 'the seed changed the requested schedule or lost its retry key'
dir="$(scenario native-canary-retry)"
cp "${work}/native-canary-seed/"{get.json,user.json} "${dir}/"
jq -c '{scheduledRuns: [.scheduledRun]}' "${work}/native-canary-seed/create.json" >"${dir}/list-1.json"
[[ "$(run native-canary-retry "${native_env[@]}")" == 0 &&
"$(calls native-canary-retry CreateScheduledRun)" == 0 &&
"$(calls native-canary-retry UpdateScheduledRun)" == 0 ]] || fail 'a repeated seed changed the paused native schedule'

dir="$(scenario native-canary-bad-readback)"
cp "${work}/native-canary-seed/"{create.json,list-1.json,user.json} "${dir}/"
jq '.scheduledRun.creator = "unexpected.principal"' "${dir}/create.json" >"${dir}/get.json"
[[ "$(run native-canary-bad-readback "${native_env[@]}")" != 0 ]] ||
  fail 'a changed persisted caller was accepted'
! grep -q '^Scheduler binding ' "${dir}/out" || fail 'an inconsistent schedule produced binding evidence'

dir="$(scenario native-canary-unexpected-config)"
cp "${work}/native-canary-seed/"{list-1.json,user.json} "${dir}/"
jq '.scheduledRun.config.schedule = "7 11 5 12 *"' "${work}/native-canary-seed/create.json" >"${dir}/create.json"
cp "${dir}/create.json" "${dir}/get.json"
[[ "$(run native-canary-unexpected-config "${native_env[@]}")" != 0 ]] ||
  fail 'a stored schedule differing from GitOps intent was accepted'
! grep -q '^Scheduler binding ' "${dir}/out" || fail 'the wrong stored configuration produced binding evidence'

# Native canary activation binds the paused schedule, opaque creator and two UTC ticks.
native_owner="$(jq -er '.scheduledRun.creator' "${work}/native-canary-seed/create.json")"
native_id="$(jq -er '.scheduledRun.id' "${work}/native-canary-seed/create.json")"
native_active_env=(
  "${native_env[@]}"
  PAUSED=false
  'SCHEDULE=7,19 11 5 12 *'
  "KAGENT_REQUIRED_SCHEDULE_ID=${native_id}"
  "KAGENT_REQUIRED_SCHEDULE_CREATOR=${native_owner}"
  KAGENT_FIRST_FIRING_UTC=2099-12-05T11:07:00Z
  KAGENT_SECOND_FIRING_UTC=2099-12-05T11:19:00Z
)
dir="$(scenario native-canary-activate)"
cp "${work}/native-canary-retry/"{list-1.json,user.json} "${dir}/"
jq '.scheduledRun.config.paused = false | .scheduledRun.config.schedule = "7,19 11 5 12 *" |
  .scheduledRun.nextExecutionTime = "2099-12-05T11:07:00Z"' \
  "${work}/native-canary-seed/create.json" >"${dir}/update.json"
cp "${dir}/update.json" "${dir}/get.json"
[[ "$(run native-canary-activate "${native_active_env[@]}")" == 0 &&
"$(calls native-canary-activate CreateScheduledRun)" == 0 &&
"$(calls native-canary-activate UpdateScheduledRun)" == 1 ]] || fail 'the two approved UTC ticks did not activate'
request native-canary-activate UpdateScheduledRun | jq -e --arg id "${native_id}" '
  .scheduledRunId == $id and .etag == "seed" and .config.paused == false and .config.schedule == "7,19 11 5 12 *"
' >/dev/null || fail 'the bound activation lost its ETag or changed the approved configuration'

dir="$(scenario native-canary-wrong-next-execution)"
jq -c '{scheduledRuns: [.scheduledRun]}' "${work}/native-canary-activate/update.json" >"${dir}/list-1.json"
cp "${work}/native-canary-retry/user.json" "${dir}/user.json"
jq '.scheduledRun.nextExecutionTime = "2100-12-05T11:07:00Z"' \
  "${work}/native-canary-activate/get.json" >"${dir}/get.json"
[[ "$(run native-canary-wrong-next-execution "${native_active_env[@]}")" != 0 ]] ||
  fail 'a native schedule with its next execution outside the approved window was accepted'
! grep -q '^Scheduler binding ' "${dir}/out" || fail 'an unapproved firing produced binding evidence'

for case_name in unbound replaced wrong-creator no-etag retired wrong-cron wrong-year overlapping changed-predecessor expired; do
  dir="$(scenario "native-canary-${case_name}")"
  cp "${work}/native-canary-retry/"{list-1.json,get.json,user.json} "${dir}/"
  overrides=()
  case "${case_name}" in
    unbound) overrides+=(KAGENT_REQUIRED_SCHEDULE_ID=) ;;
    replaced) overrides+=(KAGENT_REQUIRED_SCHEDULE_ID=12345678-9abc-4def-8123-456789abcdee) ;;
    wrong-creator) overrides+=(KAGENT_REQUIRED_SCHEDULE_CREATOR=another.principal) ;;
    no-etag)
      jq 'del(.scheduledRuns[0].etag)' "${dir}/list-1.json" >"${dir}/changed.json"
      mv "${dir}/changed.json" "${dir}/list-1.json"
      ;;
    retired)
      jq '.scheduledRuns[0].deletedAt = "2026-12-01T11:19:00Z"' "${dir}/list-1.json" >"${dir}/changed.json"
      mv "${dir}/changed.json" "${dir}/list-1.json"
      ;;
    wrong-cron) overrides+=('SCHEDULE=7,19,30 11 5 12 *') ;;
    wrong-year) overrides+=(KAGENT_SECOND_FIRING_UTC=2098-12-05T11:19:00Z) ;;
    overlapping) overrides+=(KAGENT_SECOND_FIRING_UTC=2099-12-05T11:08:00Z 'SCHEDULE=7,8 11 5 12 *') ;;
    changed-predecessor)
      jq '.scheduledRuns[0].config.prompt = "changed"' "${dir}/list-1.json" >"${dir}/changed.json"
      mv "${dir}/changed.json" "${dir}/list-1.json"
      ;;
    expired) overrides+=(KAGENT_FIRST_FIRING_UTC=2000-12-05T11:07:00Z KAGENT_SECOND_FIRING_UTC=2000-12-05T11:19:00Z) ;;
  esac
  status="$(run "native-canary-${case_name}" "${native_active_env[@]}" "${overrides[@]}")"
  if [[ "${case_name}" == expired ]]; then
    [[ "${status}" == 0 ]] || fail 'a missed activation stopped reconciliation'
    grep -q '^skipped scheduled run .*paused true' "${dir}/out" ||
      fail 'a missed activation did not leave the original canary paused'
  else
    [[ "${status}" != 0 ]] || fail "activation unexpectedly accepted ${case_name}"
  fi
  [[ "$(calls "native-canary-${case_name}" CreateScheduledRun)" == 0 &&
  "$(calls "native-canary-${case_name}" UpdateScheduledRun)" == 0 ]] || fail "activation wrote a schedule for ${case_name}"
done

dir="$(scenario native-canary-repause)"
cp "${work}/native-canary-retry/user.json" "${dir}/user.json"
jq -c '{scheduledRuns: [.scheduledRun]}' "${work}/native-canary-activate/update.json" >"${dir}/list-1.json"
cp "${work}/native-canary-seed/create.json" "${dir}/update.json"
cp "${dir}/update.json" "${dir}/get.json"
[[ "$(run native-canary-repause "${native_env[@]}" "KAGENT_REQUIRED_SCHEDULE_ID=${native_id}" \
  "KAGENT_REQUIRED_SCHEDULE_CREATOR=${native_owner}")" == 0 &&
"$(calls native-canary-repause UpdateScheduledRun)" == 1 &&
"$(calls native-canary-repause CreateScheduledRun)" == 0 ]] || fail 'cleanup could not pause the same native canary'
request native-canary-repause UpdateScheduledRun | jq -e --arg id "${native_id}" '
  .scheduledRunId == $id and .etag == "seed" and .config.paused and .config.schedule == "0 0 1 1 *"
' >/dev/null || fail 'cleanup did not restore the original paused configuration by ETag'

run_claude_probe() {
  local entry="$1" directory="$2" command
  # shellcheck disable=SC2016 # The Markdown code fences must stay literal.
  command="$(jq -er --arg name "claude-${entry}" 'select(.name == $name).prompt' <<<"${claude_entries}" |
    sed -n '/^```sh$/,/^```$/{ /^```/d; p; }')"
  [[ -n "${command}" ]] || fail "${entry} is missing the state check"
  LANE_MEMORY_DIR="${directory}" sh -ec "${command}"
}

mkdir "${work}/engineer-memory" "${work}/improver-memory"
first="$(run_claude_probe daily-ai-assistant "${work}/engineer-memory")"
grep -qx 'previous: none' <<<"${first}" || fail 'a new Engineer store reported an earlier run'
witness="$(sed -n 's/^current: //p' <<<"${first}")"
[[ "${witness}" =~ ^daily-ai-assistant\ [a-f0-9]{32}$ ]] || fail 'the first Engineer entry did not write its witness'
second="$(run_claude_probe agentic-engineer-2 "${work}/engineer-memory")"
grep -Fqx "previous: ${witness}" <<<"${second}" || fail 'the other Engineer entry did not read the previous witness'
improver="$(run_claude_probe agent-improver "${work}/improver-memory")"
grep -qx 'previous: none' <<<"${improver}" || fail 'the Improver reported the Engineer witness'
improver_witness="$(sed -n 's/^current: //p' <<<"${improver}")"
[[ "${improver_witness}" =~ ^agent-improver\ [a-f0-9]{32}$ ]] || fail 'the Improver did not write its witness'
improver_next="$(run_claude_probe agent-improver "${work}/improver-memory")"
grep -Fqx "previous: ${improver_witness}" <<<"${improver_next}" || fail 'the Improver did not read its own witness'

completed=1
printf 'agentic-engineer schedule: PASS\n'
