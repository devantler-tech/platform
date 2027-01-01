#!/usr/bin/env bash
# Prove the agents' schedule Job keeps kagent's scheduled runs equal to its manifest.
#
# kagent keeps scheduled runs in its database, so the Job writes each provider's runs through kagent's
# ScheduledRunService: for every entry it creates the schedule when it is missing, updates it when it
# differs, leaves an equal one alone, deletes a retired one, and fails rather than guess when the
# schedules it finds are ambiguous or a call fails. This runs the Job's real script under `sh`, with
# the environment the Job's own loop gives one of its entries, against a stub `grpcurl` that plays the
# API, and checks the manifest's decisions: every schedule is the reviewed one, a run has a deadline
# of four hours to a day (maintainer decision, 2026-12-18, #7977), Flux recreates the Job on every
# change, and kagent serves reflection. It also runs the release CronJob's script, which frees a run
# kagent left RUNNING past its deadline (#7977), against the same stub.
set -euo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
provider="${root}/k8s/providers/hetzner"
lane="${provider}/infrastructure/services/agent-schedules"
job="${lane}/job-schedule-agents.yaml"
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

kubectl kustomize "${lane}" >"${work}/manifests.yaml"
job_name=agent-schedules
for stage in infrastructure/services infrastructure apps; do
  stage_job="$(kubectl kustomize "${provider}/${stage}" | NAME="${job_name}" yq -N -r \
    'select(.kind == "Job" and .metadata.namespace == "agentic-engineer" and .metadata.name == strenv(NAME)) | .metadata.name')"
  if [[ "${stage}" == infrastructure/services ]]; then
    [[ "${stage_job}" == "${job_name}" ]] || fail 'infrastructure-services must reconcile the schedule Job once'
  else
    [[ -z "${stage_job}" ]] || fail "${stage} also reconciles the schedule Job"
  fi
done
schedules_job="$(NAME="${job_name}" yq -o=json -I=0 \
  'select(.kind == "Job" and .metadata.name == strenv(NAME))' "${work}/manifests.yaml")"
[[ "$(yq 'select(.kind == "Job") | .metadata.name' "${work}/manifests.yaml")" == "${job_name}" ]] ||
  fail 'the lane has another schedule Job than the one for every provider'
schedules_container="$(jq -cer '.spec.template.spec.containers[] | select(.name == "schedule")' <<<"${schedules_job}")"
[[ "$(jq -c .command <<<"${schedules_container}")" == '["/bin/sh","-ec"]' ]] ||
  fail 'the schedules Job does not run its entries with sh'
jq -e 'any(.volumeMounts[]; .name == "schedule" and .mountPath == "/schedule" and .readOnly == true)' \
  <<<"${schedules_container}" >/dev/null || fail 'the shared schedule script is not mounted read-only'
config_map="$(jq -er '.spec.template.spec.volumes[] | select(.name == "schedule") | .configMap.name' <<<"${schedules_job}")"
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

# The schedules Job gives each Agent one schedule named after it, with its own create request, names
# the role in its prompt, and gives it a deadline of four hours to a day. Its loop
# runs here as the Job runs it, with a stub in place of the shared script that records each entry's
# environment.
cat >"${work}/record-entry.sh" <<'STUB'
set -eu
jq -cn --arg name "$NAME" --arg agent "$AGENT_NAME" --arg namespace "$AGENT_NAMESPACE" \
  --arg schedule "$SCHEDULE" --arg paused "$PAUSED" --arg zone "$TIME_ZONE" \
  --arg timeout "$EXECUTION_TIMEOUT" --arg request "$REQUEST_ID" --arg prompt "$PROMPT" \
  '{name:$name,agent:$agent,namespace:$namespace,schedule:$schedule,paused:$paused,zone:$zone,
    timeout:$timeout,request:$request,prompt:$prompt}'
STUB
schedules_entrypoint="$(jq -er '.args[0]' <<<"${schedules_container}")"
shellcheck -s sh - <<<"${schedules_entrypoint}"
reconcile_path=/schedule/reconcile-schedule.sh
[[ "${schedules_entrypoint}" == *"/bin/sh ${reconcile_path}"* ]] ||
  fail 'the schedules Job does not run the shared schedule script'
test_reconcile_path="\"\$TEST_RECONCILER\""
schedules_entrypoint="${schedules_entrypoint//"${reconcile_path}"/"${test_reconcile_path}"}"
schedules_environment=(JOB_UID=schedules-job-1 TEST_RECONCILER="${work}/record-entry.sh")
for name in AGENT_NAMESPACE TIME_ZONE EXECUTION_TIMEOUT SCHEDULE_ENTRIES; do
  value="$(jq -er --arg name "${name}" '.env[] | select(.name == $name).value' <<<"${schedules_container}")"
  schedules_environment+=("${name}=${value}")
done
schedules_entries="$(env "${schedules_environment[@]}" sh -ec "${schedules_entrypoint}")"
# The pace decides what each provider spends, so only the reviewed schedules pass.
# shellcheck disable=SC2016 # The backticks are literal Markdown in the prompt.
jq -es '
  map([.name,.agent,.schedule,.paused]) == [
    ["agentic-engineer-claude-api","agentic-engineer-claude-api","5 0 * * *","false"],
    ["agent-improver-claude-api","agent-improver-claude-api","0 12 * * 1","false"],
    ["agentic-engineer-claude-subscription","agentic-engineer-claude-subscription","20,50 0-7,12-18,22,23 * * *","false"],
    ["agentic-engineer-claude-subscription-2","agentic-engineer-claude-subscription-2","0,30 0-7,12-18,22,23 * * *","false"],
    ["agent-improver-claude-subscription","agent-improver-claude-subscription","0 6,18 * * *","false"],
    ["agentic-engineer-openai-api","agentic-engineer-openai-api","20 */2 * * *","false"],
    ["agent-improver-openai-api","agent-improver-openai-api","0 1,13 * * *","false"],
    ["agentic-engineer-openai-subscription","agentic-engineer-openai-subscription","10,40 * * * *","false"],
    ["agentic-engineer-openai-subscription-2","agentic-engineer-openai-subscription-2","25,55 * * * *","false"],
    ["agentic-engineer-openai-subscription-3","agentic-engineer-openai-subscription-3","15,45 * * * *","false"],
    ["agent-improver-openai-subscription","agent-improver-openai-subscription","5 3,15 * * *","false"]
  ] and all(.[]; .name as $name | .agent as $agent |
    (if ($agent | startswith("agent-improver-")) then "Agent Improver" else "Agentic Engineer" end) as $role |
    (if ($agent | startswith("agent-improver-")) then "agent-improver" else "agentic-engineer" end) as $id |
    .zone == "Europe/Copenhagen" and .namespace == "agentic-engineer" and
    (.paused == "absent" or $name == $agent) and
    .request == ("schedules-job-1-" + $name) and
    (.timeout | test("^[0-9]+s$")) and (.timeout | rtrimstr("s") | tonumber | . >= 14400 and . <= 86400) and
    (.prompt | contains("devantler-tech " + $role + ":") and contains("`" + $name + "`") and
      contains("`" + $agent + "`") and contains("`" + $id + "`") and contains("LANE_MEMORY_DIR")))
' <<<"${schedules_entries}" >/dev/null ||
  fail "the schedules Job lost a schedule, its Agent, its name, its create request, its prompt or its run deadline: ${schedules_entries}"
jq -es 'map(.name) | length == (unique | length)' <<<"${schedules_entries}" >/dev/null ||
  fail 'two schedules share a name'
# KTurbine's agents and the mail reader are not Engineers: only their programs start them, and what they may reach is a short list of
# their own (test-claude-engineer-lane.sh and kturbine-place). So no rule below looks at them.
catalog="$(kubectl kustomize "${root}/k8s/providers/hetzner/infrastructure/agents" |
  yq 'select(.kind != "Agent" or (.metadata.name | test("^(kturbine-claude-(closed-)?(low|medium)|mail-reader)$") | not))')"
catalog_agents="$(yq -N 'select(.kind == "Agent" and .metadata.namespace == "agentic-engineer") | .metadata.name' <<<"${catalog}" | sort)"
[[ -n "${catalog_agents}" ]] || fail 'the agents catalog renders no Agent'
[[ "$(jq -r 'select(.paused != "absent") | .agent' <<<"${schedules_entries}" | sort)" == "${catalog_agents}" ]] ||
  fail "the schedules and the catalog's Agents differ: ${catalog_agents//$'\n'/ }"
yq -N -o=json -I=0 'select(.metadata.namespace == "agentic-engineer")' <<<"${catalog}" |
  jq -es '
    all(.[] | select(.kind == "Agent");
      ([.spec.egressPolicyRefs[].name | select(IN("github", "github-upstream"))] | sort) == ["github", "github-upstream"]) and
    ([.[] | select(.kind == "EgressPolicy" and .metadata.name == "github") |
      .spec.destinations[] | select(.origin == "https://api.github.com" or .origin == "https://github.com") |
      .authentication.secretKeyRef] | sort_by(.key)) ==
      [{"name":"brokered-github-token","key":"basic"}, {"name":"brokered-github-token","key":"token"}] and
    [.[] | select(.kind == "EgressPolicy" and .metadata.name == "github-upstream") | .spec.destinations] == [[{
      "origin": "http://github-upstream.kagent-credentials.svc.cluster.local:8082",
      "authentication": {"header":"Authorization","prefix":"Bearer ","secretKeyRef":{"name":"github-upstream-pat","key":"token"}}
    }]]
  ' >/dev/null || fail 'the Agents no longer keep Botantler as default alongside the separate upstream PAT origin'
# Every Agent can download what our builds and tests need, without a credential, and the chart part of
# that list is exactly the HTTPS repositories our manifests name.
chart_origins="$(grep -rlE '^kind: HelmRepository$' "${root}/k8s" | while IFS= read -r file; do
  yq -N 'select(.kind == "HelmRepository") | .spec.url' "${file}"
done | sed -nE 's#^(https://[^/]+).*#\1#p' | sort -u | jq -Rnc '[inputs]')"
yq -N -o=json -I=0 'select(.metadata.namespace == "agentic-engineer")' <<<"${catalog}" |
  jq -es --argjson charts "${chart_origins}" '
    ($charts | length > 0) and
    all(.[] | select(.kind == "Agent"); any(.spec.egressPolicyRefs[]; .name == "packages")) and
    ([.[] | select(.kind == "EgressPolicy" and .metadata.name == "packages") | .spec.destinations[]] |
      all(.[]; keys == ["origin"]) and
      (map(.origin) | sort) == ($charts + ["https://ghcr.io", "https://pkg-containers.githubusercontent.com",
        "https://proxy.golang.org", "https://registry.npmjs.org", "https://storage.googleapis.com",
        "https://sum.golang.org"] | sort))
  ' >/dev/null || fail 'the packages policy is missing from an Agent, holds a credential, or differs from the reviewed hosts and the HelmRepository URLs'
# Every Agent can look at our public websites after a release, and at nothing where somebody signs in.
yq -N -o=json -I=0 'select(.metadata.namespace == "agentic-engineer")' <<<"${catalog}" |
  jq -es '
    all(.[] | select(.kind == "Agent"); any(.spec.egressPolicyRefs[]; .name == "public-sites")) and
    [.[] | select(.kind == "EgressPolicy" and .metadata.name == "public-sites") | .spec.destinations] ==
      [[{"origin":"https://devantler.tech"}, {"origin":"https://ksail.devantler.tech"}]]
  ' >/dev/null || fail 'the public-sites policy is missing from an Agent, holds a credential, or names another host'
# Every Agent can read public web pages, and only through the reader. It holds no credential.
yq -N -o=json -I=0 'select(.metadata.namespace == "agentic-engineer")' <<<"${catalog}" |
  jq -es '
    all(.[] | select(.kind == "Agent"); any(.spec.egressPolicyRefs[]; .name == "page-reader")) and
    [.[] | select(.kind == "EgressPolicy" and .metadata.name == "page-reader") | .spec.destinations] ==
      [[{"origin":"http://page-reader.kagent-credentials.svc.cluster.local:8080"}]]
  ' >/dev/null || fail 'the page-reader policy is missing from an Agent, holds a credential, or names something other than the reader'
yq -N 'select(.kind == "ConfigMap" and .metadata.namespace == "kagent-credentials" and .metadata.name == "model-proxy") | .data["envoy.yaml"]' <<<"${catalog}" |
  yq -N -o=json '.' | jq -e '
    ([.static_resources.listeners[] | select(.name == "github-upstream") |
      .filter_chains[].filters[].typed_config.route_config.virtual_hosts[].routes[] | .route // empty] | unique) ==
      [{"cluster":"github-upstream","host_rewrite_literal":"api.github.com"},
        {"cluster":"github-upstream","host_rewrite_literal":"api.github.com","prefix_rewrite":"/repos/devantler-tech/monorepo/issues/5270"}] and
    [.static_resources.listeners[] | select(.name == "github-upstream") |
      .filter_chains[].filters[].typed_config.route_config.virtual_hosts[].routes[-1] |
      [.match.prefix, .direct_response.status]] == [["/", 403], ["/", 403]] and
    [.static_resources.clusters[] | select(.name == "github-upstream") |
      .load_assignment.endpoints[].lb_endpoints[].endpoint.address.socket_address] ==
      [{"address":"api.github.com","port_value":443}] and
    [.static_resources.clusters[] | select(.name == "github-upstream") |
      .transport_socket.typed_config |
      select(.sni == "api.github.com" and .common_tls_context.validation_context.trusted_ca.filename != null) |
      .common_tls_context.validation_context.match_typed_subject_alt_names[]] ==
      [{"san_type":"DNS","matcher":{"exact":"api.github.com"}}]
  ' >/dev/null || fail 'the upstream PAT proxy no longer pins its route and TLS verification to api.github.com'
# kagent requires five cron fields and a fixed IANA zone, and a schedule is paused, running or absent.
jq -es 'all(.[]; (.schedule | test("^[^ ]+( [^ ]+){4}$")) and (.paused | IN("true", "false", "absent")) and
  .zone != "" and .zone != "Local")' <<<"${schedules_entries}" >/dev/null ||
  fail 'a schedule is not five cron fields, a fixed zone and a paused state kagent accepts'

# The scenarios below run the shared script with one entry's environment from the Job's own loop.
entry="$(jq -ce 'select(.name == "agentic-engineer-claude-api")' <<<"${schedules_entries}")" ||
  fail 'the Job has no entry to run the scenarios with'
scenario_name="$(jq -r .name <<<"${entry}")"
scenario_agent="$(jq -r .agent <<<"${entry}")"
# env_value <name>: the value the Job's loop gives that entry's script for one environment variable.
env_value() {
  jq -er --arg name "$1" '{NAME: .name, AGENT_NAMESPACE: .namespace, AGENT_NAME: .agent,
    SCHEDULE: .schedule, TIME_ZONE: .zone, PAUSED: .paused, EXECUTION_TIMEOUT: .timeout,
    PROMPT: .prompt}[$name] // error("no \($name)")' <<<"${entry}"
}

# The manifest's decisions.
# kagent starts the runs, so no CronJob here starts one. The lane's only CronJob frees a run kagent
# left RUNNING past its deadline (#7977).
[[ "$(yq -N 'select(.kind == "CronJob") | .metadata.name' "${work}/manifests.yaml")" == release-expired-runs ]] ||
  fail 'the lane has another CronJob than the one that frees expired runs; kagent schedules the run'
[[ "$(yq '.metadata.annotations["kustomize.toolkit.fluxcd.io/force"]' "${job}")" == enabled ]] ||
  fail 'Flux cannot recreate the Job, so a change would never reach kagent'
[[ "$(yq '.spec.template.spec.restartPolicy' "${job}")" == Never ]] || fail 'the Job does not run once per attempt'
# Flux substitutes braced variables in apps manifests, which would rewrite the script in prod only.
if grep -Fq "\${" "${work}/schedule.sh"; then
  fail 'the script uses a braced variable, which Flux would substitute'
fi
timeout="$(env_value EXECUTION_TIMEOUT)"
[[ "${timeout}" =~ ^[0-9]+s$ ]] || fail "the execution timeout ${timeout} is not a whole number of seconds"
# kagent cancels a run at its deadline, which also frees the worker of a run that lost
# its task store (#7977). Under four hours would cut ordinary runs off; over a day would
# leave a stuck run holding a worker for that long.
((${timeout%s} >= 14400)) || fail "the execution timeout ${timeout} would cut a run off"
((${timeout%s} <= 86400)) || fail "the execution timeout ${timeout} would let a stuck run hold a worker for over a day"
job_uid="$(jq -r '.env[] | select(.name == "JOB_UID") | .valueFrom.fieldRef.fieldPath' <<<"${schedules_container}")"
[[ "${job_uid}" == "metadata.labels['batch.kubernetes.io/controller-uid']" ]] ||
  fail 'the create request IDs do not start with the Job uid, so a retried create could make a second schedule'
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
case "${method}" in
  ListScheduledRuns) reply="${dir}/list-$(grep -c '^ListScheduledRuns$' "${dir}/calls").json" ;;
  CreateScheduledRun) reply="${dir}/create.json" ;;
  UpdateScheduledRun) reply="${dir}/update.json" ;;
  DeleteScheduledRun) reply="${dir}/delete.json" ;;
  GetTask)
    [[ " $* " == *' -H a2a-version:1.0 '* ]] || {
      printf 'missing A2A 1.0 protocol version\n' >&2
      exit 1
    }
    reply="${dir}/task.json"
    ;;
  DeleteSession) reply="${dir}/delete-session.json" ;;
  ListScheduledRunExecutions)
    reply="${dir}/executions.json"
    [[ -f "${reply}" ]] || { printf '%s\n' '{"executions":[]}'; exit 0; }
    ;;
  *) printf 'unexpected method %s\n' "${method}" >&2; exit 1 ;;
esac
[[ -f "${reply}" ]] || { printf 'no reply for %s\n' "${method}" >&2; exit 1; }
if [[ "$(cat "${reply}")" == unreachable ]]; then
  printf 'Failed to dial target host\n' >&2
  exit 1
fi
if [[ "$(cat "${reply}")" == fail ]]; then
  printf 'ERROR:\n  Code: Unavailable\n  Message: connection refused\n' >&2
  exit 1
fi
if [[ "$(cat "${reply}")" == gone ]]; then
  printf 'ERROR:\n  Code: NotFound\n  Message: session not found\n' >&2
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
  local -a environment=(PATH="${work}/bin:${PATH}" STUB_DIR="${dir}" REQUEST_ID=job-uid-1 STUCK_RUNS=)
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
# schedule <config>: a ScheduledRun as the API returns it, for the scenarios' Agent.
schedule() {
  jq -cn --argjson config "$1" --arg id "${2:-run-1}" --arg agent "${scenario_agent}" '{id: $id, creator: "admin@kagent.dev",
    agent: {namespace: "agentic-engineer", name: $agent}, config: $config,
    etag: "etag-1", nextExecutionTime: null}'
}
# reply <schedule>: a create or update reply carrying one schedule.
reply() { jq -c '{scheduledRun: .}' <<<"$1"; }

# A missing schedule is created, once, with the manifest's config and the Job's request ID.
dir="$(scenario missing)"
printf '{"scheduledRuns":[],"page":{"nextPageToken":""}}' >"${dir}/list-1.json"
want_placeholder="$(jq -cn --arg name "${scenario_name}" '{name: $name}')"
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
[[ "$(jq -c .agent <<<"${created}")" == "$(jq -cn --arg name "${scenario_agent}" '{namespace: "agentic-engineer", name: $name}')" ]] ||
  fail "the schedule does not target the lane's agent: ${created}"
[[ "$(jq -r .requestId <<<"${created}")" == job-uid-1 ]] || fail 'the create did not carry the Job uid'
grep -q '^created scheduled run run-1: ' "${dir}/out" || fail "a create was not reported: $(cat "${dir}/out")"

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
sed -n 's/^Scheduler receipt //p' "${dir}/out" | jq -se --arg name "${scenario_name}" '. == [{
  schedule: $name, scheduleId: "run-1", executionId: "native-1",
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
grep -qx "Scheduler history unavailable for ${scenario_name}" "${dir}/out" ||
  fail 'the failed receipt read was not identified'
! grep -q '^Scheduler receipt ' "${dir}/out" || fail 'a failed read emitted a receipt'

# A successful API reply is still unusable if it contains another schedule's history.
dir="$(scenario history-foreign)"
cp "${work}/equal/list-1.json" "${dir}/list-1.json"
jq '.executions[0].scheduledRunId = "run-2"' "${work}/equal/executions.json" >"${dir}/executions.json"
[[ "$(run history-foreign)" == 0 ]] || fail 'foreign history invalidated reconciliation'
grep -qx "Scheduler history unavailable for ${scenario_name}" "${dir}/out" ||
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
[[ "$(request task-error GetTask)" == "{\"tenant\":\"agentic-engineer/${scenario_agent}\",\"id\":\"task-1\",\"historyLength\":0}" ]] ||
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

dir="$(scenario task-provider-credit-balance)"
cp "${work}/task-error/list-1.json" "${work}/task-error/executions.json" "${dir}/"
jq '.artifacts[-1].parts = [{"text":"Credit balance "},{"text":"is too low"}]' \
  "${work}/task-provider-artifact/task.json" >"${dir}/task.json"
[[ "$(run task-provider-credit-balance)" == 0 ]] || fail 'the credit failure invalidated reconciliation'
grep -q '^Scheduler task failure native-1: credit-or-spend-limit$' "${dir}/out" ||
  fail 'a plain Claude credit error was not classified'
! grep -q 'Credit balance' "${dir}/out" || fail 'the job logged provider message text'

dir="$(scenario task-ordinary-artifact)"
cp "${work}/task-error/list-1.json" "${work}/task-error/executions.json" "${dir}/"
jq '.artifacts[-1].parts[0].text = "Troubleshooting notes: Credit balance is too low or claude_code_version_too_old"' \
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
grep -q "found 2 scheduled runs named ${scenario_name}" "${dir}/out" || fail 'duplicates were not named'
dir="$(scenario foreign)"
jq -c '.agent.name = "someone-else" | {scheduledRuns: [.], page: {nextPageToken: ""}}' \
  <<<"$(schedule "${want}")" >"${dir}/list-1.json"
[[ "$(run foreign)" == 1 ]] || fail "a schedule for another agent did not fail the Job: $(cat "${dir}/out")"

# A retired schedule is deleted by its id whatever Agent it targets, an absent one is left alone, and
# two with its name fail without a write.
dir="$(scenario retired)"
jq -c '.agent.name = "replaced-agent" | {scheduledRuns: [.], page: {nextPageToken: ""}}' \
  <<<"$(schedule "${want}" run-9)" >"${dir}/list-1.json"
printf '{}' >"${dir}/delete.json"
[[ "$(run retired PAUSED=absent)" == 0 ]] || fail "a retired schedule was not deleted: $(cat "${dir}/out")"
[[ "$(calls retired DeleteScheduledRun)" == 1 && "$(request retired DeleteScheduledRun)" == '{"scheduledRunId":"run-9"}' ]] ||
  fail "the retired schedule was not deleted exactly once by its id: $(request retired DeleteScheduledRun)"
[[ "$(calls retired CreateScheduledRun)" == 0 && "$(calls retired UpdateScheduledRun)" == 0 ]] ||
  fail 'a retired schedule was written'
grep -qx "deleted scheduled run ${scenario_name}" "${dir}/out" || fail 'the deletion was not reported'
dir="$(scenario retired-absent)"
printf '{"scheduledRuns":[],"page":{"nextPageToken":""}}' >"${dir}/list-1.json"
[[ "$(run retired-absent PAUSED=absent)" == 0 && "$(calls retired-absent DeleteScheduledRun)" == 0 &&
"$(calls retired-absent CreateScheduledRun)" == 0 ]] || fail 'an absent retired schedule was written or failed'
dir="$(scenario retired-duplicated)"
cp "${work}/duplicated/list-1.json" "${dir}/list-1.json"
[[ "$(run retired-duplicated PAUSED=absent)" == 1 && "$(calls retired-duplicated DeleteScheduledRun)" == 0 ]] ||
  fail 'two retired schedules with one name were deleted or passed'
printf 'fail' >"${work}/retired/delete.json"
[[ "$(run retired PAUSED=absent)" != 0 ]] || fail 'a refused deletion did not fail the Job'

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

# Every schedule belongs to the one caller the Job uses: it mounts no Kubernetes token, and its
# script sends no credential.
jq -e '
  .spec.template.spec |
  .serviceAccountName == "schedule" and .automountServiceAccountToken == false and
  all(.volumes[]; has("projected") | not) and
  ([.containers[].name] == ["schedule"])
' <<<"${schedules_job}" >/dev/null || fail 'the schedules Job mounts a token or runs another container'
! grep -Eiq 'KAGENT_TOKEN_FILE|KAGENT_SCHEDULER_USER|GetCurrentUser|expand-headers|rpc-header|reflect-header|Authorization|Bearer|X-User-Id' \
  "${work}/schedule.sh" ||
  fail 'the schedule script sends a credential or has a second caller identity'

# A session named in STUCK_RUNS for this Agent is deleted with its turn ended (#7977). Another
# Agent's entry is left alone, and a failed delete is reported without failing the Job.
stuck="${scenario_agent}|session-stuck
another-agent|session-other"
dir="$(scenario stuck)"
jq -c '{scheduledRuns: [.], page: {nextPageToken: ""}}' <<<"$(schedule "${want}")" >"${dir}/list-1.json"
printf '{}' >"${dir}/delete-session.json"
[[ "$(run stuck STUCK_RUNS="${stuck}")" == 0 ]] || fail "releasing a stuck run failed the job: $(cat "${dir}/out")"
[[ "$(calls stuck DeleteSession)" == 1 ]] || fail 'the job did not delete exactly its own stuck session'
[[ "$(request stuck DeleteSession)" == '{"sessionId":"session-stuck","force":true}' ]] ||
  fail 'the job did not force the deletion of the named session'
grep -qx 'Stuck run session-stuck: deleted' "${dir}/out" || fail "a deleted run was not reported: $(cat "${dir}/out")"
! grep -q 'session-other' "${dir}/out" || fail 'the job touched a stuck run of another Agent'

dir="$(scenario stuck-refused)"
jq -c '{scheduledRuns: [.], page: {nextPageToken: ""}}' <<<"$(schedule "${want}")" >"${dir}/list-1.json"
printf 'fail' >"${dir}/delete-session.json"
[[ "$(run stuck-refused STUCK_RUNS="${stuck}")" == 0 ]] || fail 'a refused delete failed schedule reconciliation'
grep -qx 'Stuck run session-stuck: delete failed (Unavailable)' "${dir}/out" ||
  fail "a refused delete was not reported with its code: $(cat "${dir}/out")"
printf 'unreachable' >"${dir}/delete-session.json"
[[ "$(run stuck-refused STUCK_RUNS="${stuck}")" == 0 ]] || fail 'an unreachable kagent failed schedule reconciliation'
grep -qx 'Stuck run session-stuck: delete failed (no gRPC code)' "${dir}/out" ||
  fail "a delete that got no gRPC code was not reported as such: $(cat "${dir}/out")"

[[ "$(calls equal DeleteSession)" == 0 ]] || fail 'the job deleted a session with no stuck run named'
# The manifest names stuck runs only for Agents it schedules.
while IFS='|' read -r stuck_agent stuck_session; do
  [[ -n "${stuck_agent}" ]] || continue
  [[ "${stuck_session}" =~ ^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$ ]] ||
    fail "the stuck run ${stuck_session} is not a bare session ID, which is what the API accepts"
  yq '.spec.template.spec.containers[0].env[] | select(.name == "SCHEDULE_ENTRIES") | .value' "${job}" |
    grep -q "^[^|]*|${stuck_agent}|" || fail "the stuck run ${stuck_session} names an Agent with no schedule"
done < <(yq '.spec.template.spec.containers[0].env[] | select(.name == "STUCK_RUNS") | .value' "${job}")

# The CronJob frees a run that kagent left RUNNING past its deadline (#7977) or that went silent (#9066). It runs the shared
# ConfigMap's second script with the schedule Job's identity, network label and no credential.
release_job="$(yq -o=json -I=0 'select(.kind == "CronJob" and .metadata.name == "release-expired-runs")' "${work}/manifests.yaml")"
jq -e --arg map "${config_map}" '
  .metadata.namespace == "agentic-engineer" and .spec.concurrencyPolicy == "Forbid" and
  (.spec.jobTemplate.spec.template | .metadata.labels.app == "agentic-engineer-schedule" and
    .metadata.labels["reads-reports"] == "true" and
    (.spec | .serviceAccountName == "schedule" and .automountServiceAccountToken == false and
      .restartPolicy == "Never" and all(.volumes[]; has("projected") | not) and
      any(.volumes[]; .name == "schedule" and .configMap.name == $map) and
      ([.containers[] | [.name, .command]] == [["release", ["/bin/sh", "/schedule/release-expired-runs.sh"]]])))
' <<<"${release_job}" >/dev/null || fail 'the release CronJob lost its script, its identity or its network label'
grace="$(jq -er '.spec.jobTemplate.spec.template.spec.containers[0].env[] | select(.name == "GRACE_SECONDS").value' <<<"${release_job}")"
if ! [[ "${grace}" =~ ^[0-9]+$ ]] || ((grace < 600)); then
  fail "the grace period ${grace} would release a run kagent is still stopping"
fi
# release_env <name>: one value the CronJob gives its script.
release_env() {
  jq -er --arg name "$1" '.spec.jobTemplate.spec.template.spec.containers[0].env[] | select(.name == $name).value' <<<"${release_job}"
}
silent="$(release_env SILENT_SECONDS)"
# A run saves its report every ten minutes. Under three missed saves a slow store would look like
# a dead run.
if ! [[ "${silent}" =~ ^[0-9]+$ ]] || ((silent < 1800)); then
  fail "${silent} seconds without a report would release a healthy run"
fi
# Only the exact value true frees a silent run. The scenarios below test it on.
[[ "$(release_env FREE_SILENT_RUNS)" =~ ^(true|false)$ ]] || fail 'FREE_SILENT_RUNS is neither true nor false'
free_silent=true
report_stores="$(release_env REPORT_STORES)"
[[ "$(xargs -n1 <<<"${report_stores}" | sort)" == "$(yq -r '.rules[].resourceNames[]' "${root}/k8s/providers/hetzner/infrastructure/agents/role-stores/role-run-reader.yaml" | sed 's/-lane-store-reader$//' | sort)" ]] ||
  fail 'the release does not ask exactly the role stores that keep reports'
# Both ends admit only a day's list and its reports: no transcript, no row and no write.
for policy in allow-schedule-reads-reports allow-reports-from-schedule; do
  NAME="${policy}" yq -o=json -I=0 'select(.kind == "CiliumNetworkPolicy" and .metadata.name == strenv(NAME))' "${work}/manifests.yaml" |
    jq -e '
      (.spec.egress // .spec.ingress) as $rules |
      {app: "agentic-engineer-schedule", "reads-reports": "true"} as $job |
      {"app.kubernetes.io/component": "role-state-store"} as $store |
      ([.spec.endpointSelector.matchLabels, ($rules[0] | (.toEndpoints // .fromEndpoints)[].matchLabels)] | sort) == ([$job, $store] | sort) and
      ($rules | length) == 1 and
      $rules[0].toPorts == [{ports: [{port: "8081", protocol: "TCP"}], rules: {http: [{method: "^GET$",
        path: "^/runs/[0-9]{4}-[0-9]{2}-[0-9]{2}/(report-[0-9]{6}[.]md)?$"}]}}]
    ' >/dev/null || fail "the policy ${policy} admits more than the job reading reports"
done
NAME="${config_map}" yq -r \
  'select(.kind == "ConfigMap" and .metadata.name == strenv(NAME)) | .data."release-expired-runs.sh"' \
  "${work}/manifests.yaml" >"${work}/release.sh"
[[ -s "${work}/release.sh" ]] || fail 'the release CronJob references a missing script'
shellcheck -s sh "${work}/release.sh"
if grep -Fq "\${" "${work}/release.sh"; then
  fail 'the release script uses a braced variable, which Flux would substitute'
fi
! grep -Eiq 'Authorization|Bearer|X-User-Id|rpc-header|reflect-header' "${work}/release.sh" ||
  fail 'the release script sends a credential or has a second caller identity'
# release <scenario>: runs the release script against the stub, with the manifest's grace period.
release() {
  local dir="${work}/$1" status=0
  : >"${dir}/calls"
  : >"${dir}/requests"
  : >"${dir}/flags"
  env -i PATH="${work}/bin:${PATH}" STUB_DIR="${dir}" GRACE_SECONDS="${grace}" \
    FREE_SILENT_RUNS="${free_silent}" SILENT_SECONDS="${silent}" REPORT_STORES="${report_stores}" \
    sh -e "${work}/release.sh" >"${dir}/out" 2>&1 || status=$?
  printf '%s' "${status}"
}
# execution <id> <state> <deadline> <session> [created]: one execution of run-1 as the API returns it.
execution() {
  jq -cn --arg id "$1" --arg state "SCHEDULED_RUN_EXECUTION_STATE_$2" --arg deadline "$3" --arg session "$4" --arg created "${5:-}" \
    '{id: $id, scheduledRunId: "run-1", state: $state, deadline: $deadline, sessionId: $session, taskId: ""} +
      if $created == "" then {} else {createdAt: $created} end'
}
# The stub reads the stores from the scenario's stores/<store>/<date>/report-<HHMMSS>.md. A folder
# that is not there is rclone's 404, and a file named <store>.broken makes that store answer 500.
cat >"${work}/bin/curl" <<'STUB'
#!/usr/bin/env bash
set -euo pipefail
url="${*: -1}"
[[ "${url}" =~ ^http://([a-z0-9-]+)-lane-store-reader\.agentic-engineer\.svc\.cluster\.local:8081/runs/([0-9]{4}-[0-9]{2}-[0-9]{2})/(report-[0-9]{6}\.md)?$ ]] || {
  printf 'unexpected address %s\n' "${url}" >&2
  exit 1
}
store="${STUB_DIR}/stores/${BASH_REMATCH[1]}"
folder="${store}/${BASH_REMATCH[2]}"
file="${BASH_REMATCH[3]}"
[[ ! -e "${store}.unreachable" ]] || exit 7
if [[ -n "${file}" ]]; then
  [[ -s "${folder}/${file}" ]] || exit 22
  cat "${folder}/${file}"
elif [[ -e "${store}.broken" ]]; then
  printf 'Internal Server Error\n500'
elif [[ -d "${folder}" ]]; then
  for file in "${folder}"/*; do printf '<a href="./%s">%s</a>\n' "${file##*/}" "${file##*/}"; done
  printf '\n200'
else
  printf 'Not Found\n404'
fi
STUB
chmod +x "${work}/bin/curl"
# ago <seconds> [format]: a time in the past, as kagent and the reports write it.
ago() { jq -rn --argjson ago "$1" --arg format "${2:-%Y-%m-%dT%H:%M:%SZ}" 'now - $ago | strftime($format)'; }
# report <scenario> <store> <started, seconds ago> <saved, seconds ago> <Agent> [session]: one saved
# report, of session-1 unless another is named. An empty session leaves its line out.
report() {
  local folder owner="- kagent session: ${6-session-1}\n"
  [[ -n "${6-session-1}" ]] || owner=""
  folder="${work}/$1/stores/$2/$(ago "$3" %Y-%m-%d)"
  mkdir -p "${folder}"
  printf '# kagent run\n\n- Agent: %s\n%b- Started: %s\n- Ended: %s\n- Outcome: unfinished\n\n## Final message\n\n- kagent session: session-1\n- Ended: 2020-01-01T00:00:00Z\n' \
    "$5" "${owner}" "$(ago "$3")" "$(ago "$4")" >"${folder}/report-$(ago "$3" %H%M%S).md"
}
long_ago=2026-12-01T00:00:00.123456Z
just_expired="$(jq -rn --argjson grace "${grace}" 'now - ($grace / 2) | todate')"
# Only the run that is still RUNNING well past its deadline is released: not one inside the grace
# period, one whose deadline is ahead, one kagent already ended, or one with no session yet.
dir="$(scenario expired)"
jq -c '{scheduledRuns: [.], page: {nextPageToken: ""}}' <<<"$(schedule "${want}")" >"${dir}/list-1.json"
jq -cs '{executions: .}' \
  <(execution e-ahead RUNNING 2999-01-01T00:00:00Z session-ahead) \
  <(execution e-grace RUNNING "${just_expired}" session-grace) \
  <(execution e-stuck RUNNING "${long_ago}" session-expired) \
  <(execution e-ended TIMED_OUT "${long_ago}" session-ended) \
  <(execution e-unreserved RUNNING "${long_ago}" '') >"${dir}/executions.json"
printf '{}' >"${dir}/delete-session.json"
[[ "$(release expired)" == 0 ]] || fail "releasing an expired run failed: $(cat "${dir}/out")"
[[ "$(calls expired DeleteSession)" == 1 ]] || fail "the release did not delete exactly the expired run: $(cat "${dir}/out")"
[[ "$(request expired DeleteSession)" == '{"sessionId":"session-expired","force":true}' ]] ||
  fail 'the release did not force the deletion of the expired session'
grep -qx "Expired run session-expired of ${scenario_name}: deleted" "${dir}/out" ||
  fail "a released run was not reported: $(cat "${dir}/out")"
# A session that is already gone, or a delete kagent refuses, is reported and does not fail the run.
printf 'gone' >"${dir}/delete-session.json"
[[ "$(release expired)" == 0 ]] || fail 'a session that is already gone failed the release'
grep -qx "Expired run session-expired of ${scenario_name}: already gone" "${dir}/out" ||
  fail "a session that is already gone was not reported as such: $(cat "${dir}/out")"
printf 'fail' >"${dir}/delete-session.json"
[[ "$(release expired)" == 0 ]] || fail 'a refused delete failed the release'
grep -qx "Expired run session-expired of ${scenario_name}: delete failed (Unavailable)" "${dir}/out" ||
  fail "a refused delete was not reported with its code: $(cat "${dir}/out")"
# A run with nothing expired deletes nothing, and an unreachable kagent fails the run so the next
# tick retries it.
dir="$(scenario none-expired)"
jq -c '{scheduledRuns: [.], page: {nextPageToken: ""}}' <<<"$(schedule "${want}")" >"${dir}/list-1.json"
jq -cs '{executions: .}' <(execution e-ahead RUNNING 2999-01-01T00:00:00Z session-ahead) >"${dir}/executions.json"
[[ "$(release none-expired)" == 0 ]] || fail "a release with nothing expired failed: $(cat "${dir}/out")"
[[ "$(calls none-expired DeleteSession)" == 0 ]] || fail 'the release deleted a session of a run inside its deadline'
printf 'fail' >"${dir}/list-1.json"
[[ "$(release none-expired)" != 0 ]] || fail 'the release passed although it could not list the schedules'

# A run is also released before its deadline, when it has saved no report for too long
# (#9066). Each case is a run created two hours ago, or as many seconds ago as its second argument.
own="$(schedule "${want}" | jq -r '"\(.agent.namespace)/\(.agent.name)"')"
hour=3600
silent_case() {
  dir="$(scenario "$1")"
  jq -c '{scheduledRuns: [.], page: {nextPageToken: ""}}' <<<"$(schedule "${want}")" >"${dir}/list-1.json"
  jq -cs '{executions: .}' <(execution e-1 RUNNING 2999-01-01T00:00:00Z session-1 "$(ago "${2:-7200}" '%Y-%m-%dT%H:%M:%S.123456Z')") >"${dir}/executions.json"
  printf '{}' >"${dir}/delete-session.json"
}
# released <scenario> <0 or 1>: how many sessions the release deletes in it.
released() {
  [[ "$(release "$1")" == 0 ]] || fail "the release failed for $1: $(cat "${work}/$1/out")"
  [[ "$(calls "$1" DeleteSession)" == "$2" ]] ||
    fail "$1: expected $2 released runs, got $(calls "$1" DeleteSession): $(cat "${work}/$1/out")"
}
silent_case cut-off
report cut-off agentic-engineer 7100 $((silent + 60)) "${own}"
released cut-off 1
grep -qx "Silent run session-1 of ${scenario_name}: deleted" "${dir}/out" || fail "a silent run was not reported: $(cat "${dir}/out")"
# Off, the same run is only named.
silent_case switched-off
report switched-off agentic-engineer 7100 $((silent + 60)) "${own}"
for free_silent in false ''; do
  released switched-off 0
  grep -qx "Silent run session-1 of ${scenario_name}: left alone, because FREE_SILENT_RUNS is off" "${dir}/out" ||
    fail "the switched-off release did not name the silent run: $(cat "${dir}/out")"
done
free_silent=true
# The timer behind the report goes on during a long command, so its last save is the newest thing
# a healthy run shows: at most ten minutes old, or twenty when one save failed.
silent_case long-command
report long-command agentic-engineer 7100 1200 "${own}"
released long-command 0
# The next run of the same Agent works on. Its fresh report says nothing about the one that was cut
# off, and it is not freed for the other's old report either.
silent_case next-run
report next-run agentic-engineer 7100 $((2 * silent)) "${own}"
report next-run agent-improver 3500 300 "${own}" session-2
released next-run 1
silent_case works-on
report works-on agentic-engineer 7100 $((2 * silent)) "${own}" session-2
report works-on agent-improver 3500 300 "${own}"
released works-on 0
# A report that names no session may be this run's, so it releases nothing, however old it is.
silent_case no-session
report no-session agentic-engineer 7100 $((2 * silent)) "${own}" ""
released no-session 0
# Without a report a run gets twice as long, counted from its creation. A report from before the run
# is not its own.
silent_case no-report $((2 * silent + 60))
released no-report 1
silent_case no-report-yet $((2 * silent - 60))
released no-report-yet 0
silent_case older-report $((2 * silent - 60))
report older-report agentic-engineer $((3 * hour)) $((2 * hour + 60)) "${own}"
released older-report 0
silent_case other-agent $((2 * silent - 60))
report other-agent agentic-engineer $((2 * silent - 90)) $((2 * silent)) agentic-engineer/another
released other-agent 0
silent_case just-started 600
released just-started 0
# An answer that is missing or can't be read releases nothing, whichever store it comes from.
for broken in broken unreachable empty no-time no-agent; do
  silent_case "${broken}"
  report "${broken}" agentic-engineer 7100 $((2 * silent)) "${own}"
  file="$(find "${dir}/stores" -name 'report-*.md')"
  case "${broken}" in
    empty) : >"${file}" ;;
    no-time) sed -i 's/^- Ended: .*/- Ended: soon/' "${file}" ;;
    no-agent) sed -i '/^- Agent: /d' "${file}" ;;
    *) : >"${dir}/stores/agent-improver.${broken}" ;;
  esac
  released "${broken}" 0
  grep -qx "Run session-1 of ${scenario_name}: its reports cannot be read, so it is left alone" "${dir}/out" ||
    fail "${broken}: a run that could not be judged was not reported: $(cat "${dir}/out")"
done

completed=1
printf 'agentic-engineer schedule: PASS\n'
