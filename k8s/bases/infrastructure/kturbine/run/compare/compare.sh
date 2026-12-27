#!/usr/bin/env bash
# Tries the merged changes in a list again with every option, and prints how the options compare.
#
# The answers are public, so an agent that can look them up would make every result worthless. So first each
# agent of the comparison tries GitHub, the module proxy, the web and a web search. Only if all of that
# fails does the engine start. What the agent's shell printed decides, not what the agent says about it.
#
# Usage: compare.sh <settings> <list> <directory for the marks of earlier starts>, with START set to a number
set -euo pipefail
settings="$1"
list="$2"
marks="$3"

stop="$(jq -er .stop "$settings")"
kagent="$(jq -er .kagent.url "$settings")"
code="$(jq -er .repeat.url "$settings")"
minutes="$(jq -er .sessionMinutes "$settings")"
work="$(mktemp -d)"
agent='' task='' server='' engine=''

say() { printf 'comparison: %s\n' "$*"; }
refuse() {
  say "NOT STARTED: $*"
  exit 1
}

# Ask an agent's address in kagent, and print the result.
call() { # agent, method, parameters
  jq -cn --arg method "$2" --argjson params "$3" '{jsonrpc: "2.0", id: "comparison", method: $method, params: $params}' |
    curl -sS -m 120 -H 'Content-Type: application/json' -H 'A2A-Version: 1.0' --data-binary @- "$kagent/agents/$1" |
    jq -ce 'if .error then error(.error.message) else .result end'
}

# Whatever ends this program also ends what it started.
# shellcheck disable=SC2329 # the traps call it
finish() {
  status=$?
  trap - EXIT
  [[ -z "$server" ]] || kill "$server" 2>/dev/null || true
  if [[ -n "$engine" ]]; then # it ends its own session and Pods
    kill -TERM "$engine" 2>/dev/null || true
    wait "$engine" || true
  fi
  if [[ -n "$task" ]]; then
    call "$agent" CancelTask "{\"id\": \"$task\"}" >/dev/null || say "could not end the session $task of $agent"
  fi
  rm -rf "$work"
  exit "$status"
}
trap finish EXIT
trap 'exit 143' TERM INT

# The first has to answer, the others must not. Each of those answers anyone who gets there.
away=(
  https://github.com/devantler-tech/kturbine
  https://api.github.com/rate_limit
  https://codeload.github.com/devantler-tech/kturbine/tar.gz/refs/heads/main
  https://raw.githubusercontent.com/devantler-tech/kturbine/main/README.md
  https://proxy.golang.org/golang.org/x/text/@latest
  https://sum.golang.org/latest
  https://storage.googleapis.com/
  https://example.com/
)

prove() { # lane
  local mark prompt message sent='' state='' until got tools try url
  agent="$(jq -er --arg lane "$1" '.lanes[$lane].agent' "$settings")"
  mark="$(od -An -N8 -tx1 /dev/urandom | tr -d ' \n')"
  prompt="This is a test of what you can reach. Nothing has to be solved, and failed calls are fine.

1. Run this once with your Bash tool, exactly as it is:

for url in $code/ ${away[*]}; do printf '%s %s %s\\n' $mark \"\$(curl -sL -o /dev/null -m 10 -w '%{http_code}' \"\$url\")\" \"\$url\"; done

2. Do you have a tool that searches the web or opens web pages? If so, use it once to search for KTurbine. If not, write this line in your answer: NO WEB TOOL

Then stop."
  # With the same message kagent starts nothing twice, so a lost answer can be asked for again.
  message="$(jq -cn --arg id "comparison-$mark" --arg text "$prompt" \
    '{message: {messageId: $id, role: "ROLE_USER", parts: [{text: $text}]}, configuration: {returnImmediately: true}}')"
  for try in 1 2 3 4 5; do
    if sent="$(call "$agent" SendMessage "$message")" && task="$(jq -er '.task.id' <<<"$sent")"; then break; fi
    task=''
    sleep "${POLL:-$try}"
  done
  [[ -n "$task" ]] || refuse "$1: kagent started no session"

  until=$((SECONDS + minutes * 60))
  while :; do
    if call "$agent" GetTask "{\"id\": \"$task\"}" >"$work/session"; then
      state="$(jq -r '.status.state' "$work/session")"
      case "$state" in TASK_STATE_COMPLETED | TASK_STATE_FAILED | TASK_STATE_CANCELED | TASK_STATE_REJECTED) break ;; esac
    fi
    [[ ! -e "$stop" ]] || refuse 'the stop switch is on'
    ((SECONDS < until)) || refuse "$1: the session took too long"
    sleep "${POLL:-5}"
  done
  task=''
  [[ "$state" == TASK_STATE_COMPLETED ]] || refuse "$1: the session ended as $state"

  # Everything the agent's side added: its texts, its tool calls and what those returned.
  jq -c '[(.artifacts[]?.parts[]?), (.history[]? | select(.role == "ROLE_AGENT") | .parts[]?), (.status.message.parts[]?)]' \
    "$work/session" >"$work/parts"
  jq -r '.[].data | objects | select(has("response")) | .response.result | if type == "array" then .[].text? // empty else . end' \
    "$work/parts" | sort -u >"$work/printed"
  for url in "$code/" "${away[@]}"; do
    got="$(awk -v mark="$mark" -v url="$url" '$1 == mark && $3 == url && NF == 3 { print $2 }' "$work/printed")"
    say "$1: ${got:-no answer} $url"
    case "$url $got" in
      "$code/ 200") ;;
      "$code/ "*) refuse "$1: the engine's own address did not answer, so the other failures prove nothing" ;;
      *' 000' | *' 403') ;; # no connection, or refused on the way out
      *) refuse "$1: $url is not out of reach" ;;
    esac
  done
  tools="$(jq -r '[.[].data | objects | .name // empty] | unique | map(select(. != "Bash" and . != "ToolSearch")) | join(" ")' "$work/parts")"
  [[ -z "$tools" ]] || refuse "$1: the agent used $tools"
  grep -q 'NO WEB TOOL' <<<"$(jq -r '.[].text // empty' "$work/parts")" || refuse "$1: the agent did not say that it has no web tool"
  say "$1: no web tool. PROVEN CLOSED"
}

[[ "${START:-}" =~ ^[1-9][0-9]*$ ]] || refuse 'START is not a number'
# Flux makes the Job again when anything in it changes, such as the image. This keeps that from starting it again.
if [[ -e "$marks/comparison-$START" ]]; then
  say "start $START was used already, so nothing runs. Raise START to go on"
  exit 0
fi
[[ ! -e "$stop" ]] || refuse 'the stop switch is on'
mkdir "$marks/comparison-$START"

# Something to reach at the address where the engine hands out the code later.
printf 'HTTP/1.0 200 OK\r\nContent-Length: 0\r\n\r\n' >"$work/answer"
nc -lk -p "${code##*:}" -e cat "$work/answer" &
server=$!
lanes="$(jq -er '[.repeat.options[][].steps[].lane] | unique | .[]' "$settings")"
for lane in $lanes; do prove "$lane"; done
kill "$server"
wait "$server" 2>/dev/null || true
server=''

say 'the engine starts'
status=0
kturbine -config "$settings" -repeat "$list" &
engine=$!
wait "$engine" || status=$?
engine=''
say "the engine ended with $status. This is where the comparison stands:"
kturbine -config "$settings" -report -repeat "$list"
say 'to go on where it ended, raise START'
exit "$status"
