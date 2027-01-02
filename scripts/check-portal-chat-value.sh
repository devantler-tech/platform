#!/usr/bin/env bash
# Score one complete portal-chat-v1 report with the reviewed KTurbine build on PATH.
set -euo pipefail
umask 077

if [[ $# -ne 1 || ! -f $1 || ! -r $1 ]]; then
  printf 'Usage: %s REPORT.json\n' "${0##*/}" >&2
  exit 2
fi

if ! command -v kturbine >/dev/null; then
  printf '%s\n' 'Install the reviewed KTurbine build before scoring a portal chat report.' >&2
  exit 2
fi

scripts=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)
policy="$scripts/portal-chat-value-policy.json"
report=$(mktemp)
trap 'rm -- "$report"' EXIT

# Score the same snapshot that passed the vocabulary check.
cat -- "$1" >"$report"
if ! jq -es --slurpfile policy "$policy" '
	($policy[0].cases | [.[]] | unique) as $topics |
	length == 1 and (.[0].results | type == "array") and
		all(.[0].results[]; .topic as $topic | $topics | index($topic) != null)
' "$report" >/dev/null 2>&1; then
  printf '%s\n' 'Supply one portal chat report with approved topic names.' >&2
  exit 2
fi

kturbine chat-value "$policy" "$report"
