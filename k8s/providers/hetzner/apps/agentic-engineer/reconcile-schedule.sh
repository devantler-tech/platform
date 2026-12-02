#!/bin/sh
set -eu
# Flux substitutes braced variables in this manifest, so the
# script uses none. Each reply is kept before it is formatted: a
# pipeline's status is its last command's, which would hide a
# failed call.
PATH="/tools:$PATH"
api=kagent-controller.kagent.svc.cluster.local:8083
# No X-User-Id: kagent's insecure auth gives a caller without one
# the kagent UI's default user, and the UI shows only its own
# user's schedules and sessions.
call() {
  grpcurl -plaintext -emit-defaults -max-time 30 -d @ \
    "$api" "kagent.api.v1.ScheduledRunService/$1"
}
# Print what a create or update returned, or fail if it is not a schedule.
show() {
  printf '%s' "$2" | jq -er --arg verb "$1" '.scheduledRun |
    select(.id != null and .id != "") |
    "\($verb) scheduled run \(.id): \(.config.schedule) \(.config.timeZone), paused \(.config.paused), next \(.nextExecutionTime // "none")"'
}
want=$(jq -n --arg name "$NAME" --arg schedule "$SCHEDULE" \
  --arg timeZone "$TIME_ZONE" --arg prompt "$PROMPT" \
  --argjson paused "$PAUSED" --arg timeout "$EXECUTION_TIMEOUT" \
  '{name: $name, schedule: $schedule, timeZone: $timeZone,
    prompt: $prompt, paused: $paused, executionTimeout: $timeout}')
agent=$(jq -n --arg namespace "$AGENT_NAMESPACE" --arg name "$AGENT_NAME" \
  '{namespace: $namespace, name: $name}')
# Every schedule of that user, across pages.
runs='[]'
token=''
while :; do
  page=$(jq -n --arg token "$token" '{page: {limit: 100, pageToken: $token}}' |
    call ListScheduledRuns)
  runs=$(printf '%s' "$runs" |
    jq --argjson page "$page" '. + ($page.scheduledRuns // [])')
  token=$(printf '%s' "$page" | jq -r '.page.nextPageToken // ""')
  [ -n "$token" ] || break
done
matches=$(printf '%s' "$runs" | jq -c --arg name "$NAME" '[.[] | select(.config.name == $name)]')
count=$(printf '%s' "$matches" | jq length)
case "$count" in
  0)
    created=$(jq -n --argjson agent "$agent" --arg id "$REQUEST_ID" --argjson config "$want" \
      '{agent: $agent, requestId: $id, config: $config}' | call CreateScheduledRun)
    show created "$created"
    ;;
  1)
    have=$(printf '%s' "$matches" | jq -c '.[0]')
    if ! printf '%s' "$have" | jq -e --argjson agent "$agent" '.agent == $agent' >/dev/null; then
      echo "scheduled run $NAME targets $(printf '%s' "$have" | jq -c .agent), not $agent" >&2
      exit 1
    fi
    if printf '%s' "$have" | jq -e --argjson want "$want" '.config == $want' >/dev/null; then
      show unchanged "$(printf '%s' "$have" | jq '{scheduledRun: .}')"
    else
      updated=$(printf '%s' "$have" | jq --argjson config "$want" \
        '{scheduledRunId: .id, etag: .etag, config: $config}' | call UpdateScheduledRun)
      show updated "$updated"
    fi
    ;;
  *)
    echo "found $count scheduled runs named $NAME: delete all but one in the kagent UI" >&2
    exit 1
    ;;
esac
