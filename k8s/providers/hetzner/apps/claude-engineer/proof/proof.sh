#!/bin/sh
# The proof of the Claude lane (devantler-tech/monorepo#4940): three runs of one
# agent, one after the other, started through kagent's API. Each is started once:
# the ids of the requests are fixed, and kagent answers the same id with the same
# run. Of what they leave it prints only the lines chosen below.
#
# 1. stop:  the switch is open; it is closed while the run is at work, which ends it.
# 2. off:   the switch is closed, so the run must fail before it reads anything.
# 3. proof: the switch is open again; the message in probe.md, whose every line must be ok.
#
# It cannot see the switch: that a run ended because of it is judged by the times of
# the issue's own history (monorepo#5270) beside the times printed here.
#
# The first run must have said that it is at work, and the last must succeed, so a
# lane that does not work at all proves nothing (the number is not in its message: it
# must have been worked out). A step that does not end as it
# should ends the proof. One that could not be started is tried again by the next
# Job; the ids keep that from starting anything twice.
set -u
PATH="/tools:${PATH}"
api=kagent-controller.kagent.svc.cluster.local:8083
runs=kagent.api.v1.ScheduledRunService
call() { grpcurl -plaintext -emit-defaults -max-time 30 -d @ "${api}" "${runs}/$1"; }
task() { grpcurl -plaintext -emit-defaults -max-time 30 -H 'a2a-version: 1.0' -d @ "${api}" lf.a2a.v1.A2AService/GetTask; }
redact() { sed -E 's/sk-ant[A-Za-z0-9_-]*/[redacted]/g'; }
finish() {
  echo "proof: $1"
  exit 0
}
# start <name> <message-file>: one run of the agent; its execution is in ${execution}.
start() {
  listed="$(jq -n '{page: {limit: 100}}' | call ListScheduledRuns)" || return 1
  found="$(printf '%s' "${listed}" | jq -er --arg name "claude-engineer-$1" 'first(.scheduledRuns[]? | select(.config.name == $name)).id // ""')" || found=""
  if [ -z "${found}" ]; then
    made="$(jq -n --arg name "claude-engineer-$1" --arg request "${REQUEST_ID}-$1-create" --rawfile prompt "$2" '{
      agent: {namespace: "agentic-engineer", name: "claude-engineer"}, requestId: $request,
      config: {name: $name, schedule: "0 0 1 1 *", timeZone: "UTC", prompt: $prompt, paused: true, executionTimeout: "1800s"}}' |
      call CreateScheduledRun)" || return 1
    found="$(printf '%s' "${made}" | jq -er '.scheduledRun.id | select(. != "")')" || return 1
  fi
  triggered="$(jq -n --arg id "${found}" --arg request "${REQUEST_ID}-$1" '{scheduledRunId: $id, requestId: $request}' | call TriggerScheduledRun)" || return 1
  execution="$(printf '%s' "${triggered}" | jq -er '.execution.id | select(. != "")')" || return 1
  echo "proof: $1 started at $(date -u +%H:%M:%SZ)"
}
# settle <name>: waits for that run and leaves how it ended in ${state}.
settle() {
  state=UNKNOWN shown=''
  for _ in $(seq 1 240); do
    answer="$(jq -n --arg id "${execution}" '{executionId: $id}' | call GetScheduledRunExecution)" || answer='{}'
    state="$(printf '%s' "${answer}" | jq -r '.execution.state // "" | sub("SCHEDULED_RUN_EXECUTION_STATE_"; "")')"
    if [ "${state}" != "${shown}" ]; then
      echo "proof: $1 is ${state:-unknown} at $(date -u +%H:%M:%SZ)"
      shown="${state}"
    fi
    case "${state}" in SUCCEEDED | FAILED | TIMED_OUT) break ;; esac
    sleep 10
  done
  taken="$(printf '%s' "${answer}" | jq -r '.execution.taskId // ""')"
  echo "proof: $1 ended ${state}: $(printf '%s' "${answer}" | jq -r '.execution | "\(.createdAt) to \(.completedAt // "?"): \(.failureReason // "")"' | tr '\n' ' ' | redact | cut -c1-300)"
  kept=''
  kept="$(jq -n --arg id "${taken}" '{tenant: "agentic-engineer/claude-engineer", id: $id}' | task)" || {
    echo "proof: $1 could not be read"
    kept=''
    return 0
  }
  printf '%s' "${kept}" | jq -r '[.. | strings | scan("(?:probe|network): [a-zA-Z0-9][a-zA-Z0-9 .,()-]{0,119}")] | unique[]' | redact | sed "s/^/$1 | /"
  printf '%s' "${kept}" | jq -c '[.. | objects | with_entries(select(.key | test("model|usage|token|cost|duration"; "i"))) | select(length > 0)] | unique | .[:8]' |
    redact | cut -c1-900 | sed "s/^/$1 | recorded: /"
}

echo "proof: waiting ${WAIT_SECONDS}s for the sign-in to arrive"
sleep "${WAIT_SECONDS}"
start stop /messages/stop.md || finish 'the first run could not be started'
settle stop
[ "${state}" = FAILED ] || finish "a run that was switched off ended ${state}"
printf '%s' "${kept}" | jq -e '[.. | strings] | any(contains("probe: at work 42"))' >/dev/null ||
  finish 'the first run was never seen at work, so its end proves nothing'
start off /messages/off.md || finish 'the second run could not be started'
settle off
[ "${state}" = FAILED ] || finish "a run with the switch closed ended ${state}"
echo "proof: waiting ${WAIT_SECONDS}s for the switch to be open"
sleep "${WAIT_SECONDS}"
start proof /messages/probe.md || finish 'the third run could not be started'
settle proof
[ "${state}" = SUCCEEDED ] || finish "the bounded run ended ${state}"
# Every line of the probe and of the network report, each once, and none that failed.
lines() { printf '%s' "${kept}" | jq -r '[.. | strings | scan("(?:probe|network): [a-zA-Z0-9][a-zA-Z0-9 .,()-]{0,119}")] | unique[]'; }
if lines | grep -q FAILED; then finish 'the bounded run has lines that FAILED'; fi
good="$(lines | grep -c ' ok$')"
[ "${good}" = 26 ] || finish "the bounded run has ${good} good lines of 26"
finish 'all three runs ended as they should; when the switch changed is in its own history'
