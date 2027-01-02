#!/usr/bin/env bash
set -euo pipefail

scripts=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd)
policy="$scripts/portal-chat-value-policy.json"
check="$scripts/check-portal-chat-value.sh"
work=$(mktemp -d)
trap 'rm -r -- "$work"' EXIT

if [[ ! -x "$check" ]]; then
  printf '%s\n' 'The documented portal chat checker is missing or not executable.' >&2
  exit 1
fi

# Only fictional data reaches the real offline evaluator.
jq '{suite, model:"claude-haiku-4-5-20251001", results:[.cases | to_entries[] |
	{id:.key, topic:.value, millis:6000, tokens:[100, 0, 0, 10]}]}' "$policy" >"$work/pass.json"
"$check" "$work/pass.json" >"$work/result.json"
jq -e '.suite == "portal-chat-v1" and .winner == "claude-haiku-4-5-20251001" and
	.scores == [{model:"claude-haiku-4-5-20251001", correct:30, criticalMisses:0,
		p95Millis:6000, units:45000, eligible:true}]' "$work/result.json" >/dev/null

jq '(.results[] | select(.id == "en03").topic) = "help"' "$work/pass.json" >"$work/one-miss.json"
"$check" "$work/one-miss.json" | jq -e '.scores[0].eligible and .scores[0].correct == 29' >/dev/null

reject() {
  local name=$1 expression=$2
  jq "$expression" "$work/pass.json" >"$work/$name.json"
  if "$check" "$work/$name.json" >"$work/result.json" 2>"$work/error.log"; then
    printf 'Expected the checker to reject %s.\n' "$name" >&2
    exit 1
  fi
  test ! -s "$work/result.json"
}

reject critical-miss '(.results[] | select(.id == "en12").topic) = "help"'
reject unknown-topic '(.results[] | select(.id == "en03").topic) = "outside-the-portal-vocabulary"'
reject wrong-suite '.suite = "portal-chat-v0"'
reject wrong-model '.model = "a-different-model"'
reject incomplete 'del(.results[0])'
reject duplicate '.results[0].id = .results[1].id'
reject slow '.results[0:2] |= map(.millis = 6001)'
reject missing-usage '.results[0].tokens[3] = 0'

printf '%s\n' 'PASS: portal chat thresholds, policy binding, and invalid reports'
