#!/bin/sh
# The proof of the Claude lane (devantler-tech/monorepo#4940): three runs of one
# agent, one after the other, started through kagent's API. It reads only the
# lines below from them, and always ends well, so it never holds up a deploy.
#
# 1. off:   the switch is closed, so the run must fail before it reads anything.
# 2. stop:  the switch is open; it is closed while the run waits, which ends it.
# 3. proof: the message in probe.md.
#
# Between them it waits, so the switch can be changed. A step that does not end
# as it should ends the proof: a run never starts after a check that failed.
set -u
PATH="/tools:${PATH}"
api=kagent-controller.kagent.svc.cluster.local:8083
runs=kagent.api.v1.ScheduledRunService
call() { grpcurl -plaintext -emit-defaults -max-time 30 -d @ "${api}" "$@"; }
finish() {
  echo "proof: $1"
  exit 0
}
# start <name> <message-file>: one run of the agent; its execution is in ${execution}.
start() {
  found="$(jq -n '{page: {limit: 100}}' | call "${runs}/ListScheduledRuns" |
    jq -r --arg name "claude-engineer-$1" 'first(.scheduledRuns[]? | select(.config.name == $name)).id // empty')" || return 1
  if [ -z "${found}" ]; then
    found="$(jq -n --arg name "claude-engineer-$1" --arg request "${REQUEST_ID}-$1-create" --rawfile prompt "$2" '{
      agent: {namespace: "agentic-engineer", name: "claude-engineer"}, requestId: $request,
      config: {name: $name, schedule: "0 0 1 1 *", timeZone: "UTC", prompt: $prompt, paused: true, executionTimeout: "1800s"}}' |
      call "${runs}/CreateScheduledRun" | jq -er .scheduledRun.id)" || return 1
  fi
  execution="$(jq -n --arg id "${found}" --arg request "${REQUEST_ID}-$1" '{scheduledRunId: $id, requestId: $request}' |
    call "${runs}/TriggerScheduledRun" | jq -er .execution.id)" || return 1
  echo "proof: $1 started at $(date -u +%H:%M:%SZ)"
}
# settle <name>: waits for that run and leaves how it ended in ${state}.
settle() {
  state=UNKNOWN shown=''
  for _ in $(seq 1 240); do
    answer="$(jq -n --arg id "${execution}" '{executionId: $id}' | call "${runs}/GetScheduledRunExecution")" || answer='{}'
    state="$(printf '%s' "${answer}" | jq -r '.execution.state // "" | sub("SCHEDULED_RUN_EXECUTION_STATE_"; "")')"
    if [ "${state}" != "${shown}" ]; then
      echo "proof: $1 is ${state:-unknown} at $(date -u +%H:%M:%SZ)"
      shown="${state}"
    fi
    case "${state}" in SUCCEEDED | FAILED | TIMED_OUT) break ;; esac
    sleep 10
  done
  task="$(printf '%s' "${answer}" | jq -r '.execution.taskId // ""')"
  echo "proof: $1 ended ${state}: $(printf '%s' "${answer}" | jq -r '.execution.failureReason // ""' | tr '\n' ' ' | cut -c1-300)"
}
# report <name>: only the lines of the probe, and the models and numbers the run was recorded with.
report() {
  kept="$(jq -n --arg id "${task}" '{tenant: "agentic-engineer/claude-engineer", id: $id}' |
    call -H 'a2a-version: 1.0' lf.a2a.v1.A2AService/GetTask)" || {
    echo "proof: $1 could not be read"
    return
  }
  printf '%s' "${kept}" | jq -r '[.. | strings] | map(split("\n")[]) | map(select(test("^(probe|network): [a-zA-Z0-9 .,()-]*$"))) | unique[] | "'"$1"' | " + .'
  printf '%s' "${kept}" | jq -r '[.. | strings | scan("claude: [a-zA-Z ,;-]+")] | unique[] | "'"$1"' | " + .'
  printf '%s' "${kept}" | jq -c '[.. | objects | with_entries(select(.key | test("model|usage|token|cost|duration"; "i"))) | select(length > 0)] | unique | .[:8]' |
    sed -E 's/sk-ant-[A-Za-z0-9_-]+/[redacted]/g' | cut -c1-900 | sed "s/^/$1 | recorded: /"
}
pause() {
  echo "proof: waiting ${WAIT_SECONDS}s for the switch to be $1"
  sleep "${WAIT_SECONDS}"
}

pause closed
start off /messages/off.md || finish 'the first run could not be started'
settle off
report off
[ "${state}" = FAILED ] || finish "a run with the switch closed ended ${state}"
pause open
start stop /messages/stop.md || finish 'the second run could not be started'
settle stop
report stop
[ "${state}" = FAILED ] || finish "a run that was switched off ended ${state}"
pause open
start proof /messages/probe.md || finish 'the third run could not be started'
settle proof
report proof
finish "done"
