#!/usr/bin/env bash
# Summarize consecutive public link failures without retaining URLs across runs.
set -euo pipefail

unknown() {
  printf 'UNKNOWN %s\n' "$*" >&2
  exit 2
}

[[ $# == 6 ]] || unknown 'usage: public-link-availability.sh record|compare STATUS REPORT BASELINE DAY STARTED_AT'
mode=$1
scan_status=$2
report=$3
baseline=$4
day=$5
started_at=$6

[[ $mode == record || $mode == compare ]] || unknown 'invalid report mode'
[[ $scan_status == 0 || $scan_status == 2 ]] || unknown 'link scan did not complete'
[[ $day =~ ^[0-9]{4}-[0-9]{2}-[0-9]{2}$ && $started_at =~ ^[1-9][0-9]{8,10}$ ]] ||
  unknown 'invalid observation time'

failed_urls=$(jq -esc --argjson scan_status "$scan_status" '
  def complete($count):
    type == "object" and ($count | type) == "number" and $count >= 0 and
    all(.[]; type == "array" and length > 0) and
    (([.[][]] | length) as $entries |
     $entries <= $count and ($entries == 0) == ($count == 0));
  def unavailable:
    (.status.code // 0) as $code |
    $code == 0 or $code == 408 or ($code >= 500 and $code <= 599);
  def public_url:
    test("^https?://[^/@?#[:space:][:cntrl:]]+([/?#]|$)") and
    (test("[[:space:][:cntrl:]]") | not);
  if length == 1 then .[0] else error("expected one scan report") end |
  . as $scan |
  if (.total | type) != "number" or .total <= 0 or
     (.successful | type) != "number" or .successful < 0 or
     (.error_map | complete($scan.errors) | not) or
     (.timeout_map | complete($scan.timeouts) | not) or
     (.successful + .errors + .timeouts <= 0) or
     (($scan_status == 0) != (.errors == 0 and .timeouts == 0))
  then error("inconsistent scan")
  else
    [ .error_map[][], .timeout_map[][] ] |
    if any(.[]; (.url | type) != "string" or
                (.status.text | type) != "string" or
                ((.status.code // 0) | type) != "number")
    then error("invalid outcome")
    else [ .[] | select(unavailable) | .url | select(public_url) ] | unique end
  end
' "$report" 2>/dev/null) || unknown 'incomplete link report'

outcomes=$(jq -r '.[]' <<< "$failed_urls" |
  while IFS= read -r url; do
    digest=$(printf '%s' "$url" | sha256sum)
    label=${url%%[?#]*}
    printf '%s\t%s\n' "${digest%% *}" "$label"
  done |
  jq -Rn '[inputs | split("\t") | {hash: .[0], label: .[1]}]') ||
  unknown 'could not summarize link outcomes'

if [[ $mode == record ]]; then
  jq -n --arg day "$day" --argjson outcomes "$outcomes" \
    '{day: $day, finished_at: (now | floor), hashes: ($outcomes | map(.hash))}' > "$baseline"
  printf 'First reading recorded %s unavailable links.\n' "$(jq 'length' <<< "$outcomes")"
  exit 0
fi

persistent=$(jq -ec --arg day "$day" --argjson started_at "$started_at" \
  --slurpfile first "$baseline" '
  $first[0] as $previous |
  if ($first | length) != 1 or $previous.day != $day or
     ($previous.finished_at | type) != "number" or
     $started_at - $previous.finished_at < 1800 or
     ($previous.hashes | type) != "array" or
     any($previous.hashes[]; type != "string" or (test("^[0-9a-f]{64}$") | not))
  then error("missing or unmatched first reading")
  else [ .[] | .hash as $hash | select($previous.hashes | index($hash)) ] end
' <<< "$outcomes" 2>/dev/null) || unknown 'first reading is missing, invalid, or less than 30 minutes old'

if [[ $persistent == '[]' ]]; then
  printf 'No public link was unavailable in both readings.\n'
  exit 0
fi

jq -r '.[].label | "Unavailable in both readings \(.)"' <<< "$persistent"
exit 1
