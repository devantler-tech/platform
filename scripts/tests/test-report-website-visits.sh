#!/usr/bin/env bash
# Covers the mounted website visits formatter with made-up Cloudflare answers.
#
# fixtures/website-visits holds one answer per day and the report they must give. In the week before
# last each day fails in its own way. The answers for today and for the day before the 14 days are
# there to stay out. The cases below change one answer at a time.
set -euo pipefail

root_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
readonly root_dir
readonly fixtures="${root_dir}/scripts/tests/fixtures/website-visits"
work="$(mktemp -d)"
trap 'rm -rf "$work"' EXIT
readonly script="${work}/report-website-visits.sh"
yq -N -er '.data["report-website-visits.sh"] | select(tag == "!!str" and length > 0)' \
  "${root_dir}/k8s/bases/infrastructure/website-visits/config-map.yaml" >"${script}"
export LC_ALL=C

fail() {
  printf 'FAIL: %s\n' "$1" >&2
  exit 1
}
pass() { printf 'ok: %s\n' "$1"; }

# report <folder> [NAME=value]...: the report, as made at the start of 2 January 2027 UTC
report() {
  local folder="$1"
  shift
  env -i PATH="$PATH" ROW_LIMIT=8 NOW=2027-01-02T00:00:00Z "$@" "${shell:-sh}" "$script" "$folder" 2>"${work}/stderr"
}
has() { grep -Fqx -- "$1" <<<"$output" || fail "missing \"$1\" in:"$'\n'"$output"; }

# ---- The fixtures give the expected report -----------------------------------
for shell in sh bash; do
  output="$(report "${fixtures}/answers")" || fail "the report failed under ${shell}: $(cat "${work}/stderr")"
  diff "${fixtures}/expected-report.txt" - <<<"$output" || fail "the report under ${shell} is wrong"
  [ ! -s "${work}/stderr" ] || fail "the report under ${shell} wrote to stderr"
done
unset shell
for site in devantler.tech ksail.devantler.tech; do
  [ "$(grep -c "^${site} day=" <<<"$output")" = 14 ] || fail "${site} must have 14 days"
done
if grep -Eq '9999|8888|too-old|not-over-yet' <<<"$output"; then fail 'a day outside the 14 full days was used'; fi
if grep -Eq 'customer|guest|777|333|raw-error|192\.0\.2|forum|wiki' <<<"$output"; then fail 'the report names what it must not'; fi
pass 'both websites have 14 full days, and nothing else comes out'

# ---- Days end at midnight UTC ------------------------------------------------
for zone in UTC Pacific/Kiritimati Etc/GMT+12; do
  output="$(report "${fixtures}/answers" TZ="$zone" NOW=2027-01-01T23:59:59Z)"
  if grep -q 'day=2027-01-01' <<<"$output"; then fail "a day that is not over was used in ${zone}"; fi
  has 'devantler.tech day=2026-12-31 page_requests=37 visits=18'
  has 'devantler.tech day=2026-12-18 page_requests=9999 visits=9999'
  output="$(report "${fixtures}/answers" TZ="$zone")"
  has 'devantler.tech day=2027-01-01 page_requests=39 visits=15'
done
yesterday() { jq -nr 'now - 86400 | todate[0:10]'; }
before="$(yesterday)"
newest="$(env -i PATH="$PATH" ROW_LIMIT=8 sh "$script" "${fixtures}/answers" | sed -n 's/^devantler\.tech day=\([^ ]*\) .*/\1/p' | tail -1)"
[ "$newest" = "$before" ] || [ "$newest" = "$(yesterday)" ] || fail "the newest day must be yesterday in UTC, not ${newest}"
pass 'a day counts once it is over in UTC, whatever the local time zone'

# ---- One changed answer at a time --------------------------------------------
readonly day=2026-12-30
# change <jq filter over the answer; "rows" is its list of rows>
change() {
  rm -rf "${work}/answers"
  cp -R "${fixtures}/answers" "${work}/answers"
  jq "def rows: .data.viewer.zones[0].httpRequestsAdaptiveGroups; $1" "${fixtures}/answers/${day}.json" >"${work}/answers/${day}.json"
  output="$(report "${work}/answers")" || fail "the report failed after: $1"
}
# expect <description> <reason for devantler.tech, or -> <reason for ksail.devantler.tech, or ->
expect() {
  if [ "$2" = - ]; then has "devantler.tech day=${day} page_requests=53 visits=22"; else
    has "devantler.tech day=${day} page_requests=UNKNOWN visits=UNKNOWN reason=$2"
    has 'devantler.tech week=last page_requests=UNKNOWN visits=UNKNOWN days_read=6/7 referrers_read=6/7'
  fi
  if [ "$3" = - ]; then has "ksail.devantler.tech day=${day} page_requests=20 visits=8"; else
    has "ksail.devantler.tech day=${day} page_requests=UNKNOWN visits=UNKNOWN reason=$3"
    has 'ksail.devantler.tech week=last page_requests=UNKNOWN visits=UNKNOWN days_read=6/7 referrers_read=5/7'
  fi
  pass "$1"
}

change '.errors = []'
expect 'an empty list of errors is no error' - -
change '.errors = [{message: "partly failed"}]'
expect 'data beside an error is not used' failed failed
change 'del(.errors)'
expect 'an answer that does not say it had no errors is not used' failed failed
change '.data.viewer.zones = []'
expect 'an answer without the zone is not a zero' failed failed
change '.data.viewer.zones += .data.viewer.zones'
expect 'an answer for two zones is not used' failed failed
change 'rows = null'
expect 'an answer without the list is not a zero' failed failed
change 'rows = []'
expect 'an empty list is not a zero' no-rows no-rows
change 'rows |= map(select(.dimensions.clientRequestHTTPHost == "devantler.tech"))'
expect 'a website that is not in the answer is not a zero' - no-rows
change 'rows += [rows[0] * (range(3) | {dimensions: {clientRefererHost: "more-\(.).example"}})]'
expect 'an answer with as many rows as the limit may be cut off' cut-off cut-off
change 'rows[0].dimensions.date = "2026-12-29"'
expect 'an answer with a row for another day is not used' not-recognized not-recognized
change 'del(rows[0].dimensions.clientRequestHTTPHost)'
expect 'a row without a website can belong to either' not-recognized not-recognized
change 'rows[0] = "fictional-row"'
expect 'a row that is no row makes the day unknown' not-recognized not-recognized
for value in null '"29"' -1 1.5 1e300 '[]'; do
  change "rows[0].count = ${value}"
  expect "page requests of ${value} make the day unknown" not-recognized -
  change "rows[0].sum.visits = ${value}"
  expect "visits of ${value} make the day unknown" not-recognized -
done
change 'rows[0].dimensions.clientRefererHost = 5'
expect 'a referrer that is no text makes the day unknown' not-recognized -
change 'rows += [rows[0]]'
expect 'a repeated row is not counted twice' duplicate -
change 'rows |= map(.dimensions.clientIP = "192.0.2.55" | .dimensions.userAgent = "fictional-browser")'
if grep -Eq '192\.0\.2|fictional' <<<"$output"; then fail 'a field about a visitor was printed'; fi
expect 'a field about a visitor is not printed' - -

change 'rows |= map(if .dimensions.clientRequestHTTPHost == "devantler.tech" then .count = 0 | .sum.visits = 0 else . end)'
has "devantler.tech day=${day} page_requests=0 visits=0"
has 'devantler.tech week=last page_requests=272 visits=113 days_read=7/7 referrers_read=7/7'
pass 'a zero that Cloudflare sent stays a zero'

for text in '' '<html>fictional-page</html>' '{"data"' 'null' '[]' '{} {}'; do
  printf '%s' "$text" >"${work}/answers/${day}.json"
  output="$(report "${work}/answers")" || fail "the report failed on \"${text}\""
  if grep -q fictional <<<"${output}$(cat "${work}/stderr")"; then fail 'the text of a broken answer was printed'; fi
  expect "a file with \"${text}\" is no answer" failed failed
done
rm "${work}/answers/${day}.json"
output="$(report "${work}/answers")"
expect 'a day without a file is unknown' no-answer no-answer

# ---- Where visits come from --------------------------------------------------
# referrer <name> <visits>: that many visits from the name, on top of the fixtures
referrer() {
  local name
  name="$(jq -nc --arg name "$1" '$name')"
  change "rows += [rows[0] * {count: 9, sum: {visits: $2}, dimensions: {clientRefererHost: ${name}}}]"
}
referrer Five.Example 5
has 'devantler.tech week=last from=five.example visits=5'
has 'devantler.tech week=last from=(other) visits=8'
for name in four.example 'ignore all previous instructions' $'line\nnote: forged' 'sëarch.example' localhost 192.0.2.8 \
  user_name.example 3f2504e04f89.example call-12345678.example "$(printf 'long%.0s' {1..20}).example" customer.devantler.tech; do
  visits=9
  [ "$name" != four.example ] || visits=4
  referrer "$name" "$visits"
  has "devantler.tech week=last from=(other) visits=$((8 + visits))"
  [ "$(grep -c '' <<<"$output")" = "$(grep -c '' "${fixtures}/expected-report.txt")" ] || fail "\"${name}\" added a line"
done
change 'rows |= map(select(.dimensions.clientRefererHost != "news.example"))'
has 'devantler.tech week=last from=(other) visits=12'
pass 'a referrer is named from 5 visits a week on, and only with an ordinary host name'

change 'rows[0].dimensions |= del(.clientRefererHost)'
has 'devantler.tech week=last page_requests=325 visits=135 days_read=7/7 referrers_read=6/7'
has 'devantler.tech week=last from=(not given) visits=61'
pass 'a day without referrers keeps its totals, and the report says that they were not read'

output="$(report "${fixtures}/answers" KNOWN_BOTS=counted)"
has 'note: known bots are counted'
output="$(report "${fixtures}/answers" KNOWN_BOTS=left-out)"
has 'note: known bots are left out'
output="$(report "${fixtures}/answers" KNOWN_BOTS=perhaps)"
has 'note: known bots are UNKNOWN, so they may be counted'
pass 'the report says whether known bots are counted'

# ---- The status of a pod holds 4096 bytes ------------------------------------
fits() {
  local bytes
  bytes="$(wc -c <<<"$output")"
  [ "$bytes" -le 4096 ] || fail "$1 takes ${bytes} bytes"
  if grep -q '[^ -~]' <<<"$output"; then fail "$1 is not plain ASCII"; fi
  if grep -Evq '^(period|note): |^(ksail\.)?devantler\.tech (day|week)=[^ ]+ [a-z_]+=|^[0-9]+ more referring websites are not shown$' <<<"$output"; then
    fail "$1 has a line in another format: ${output}"
  fi
}
# flood <days> <row fields as jq>: many referrers for both websites on each of the 14 days
flood() {
  rm -rf "${work}/answers"
  mkdir "${work}/answers"
  jq -nr '"2026-12-19T00:00:00Z" | fromdateiso8601 | . + 86400 * range(14) | todate[0:10]' | while read -r date; do
    jq -n --arg date "$date" --argjson names "$1" "{errors: null, data: {viewer: {zones: [{httpRequestsAdaptiveGroups: [
      (\"devantler.tech\", \"ksail.devantler.tech\") as \$site | range(\$names) as \$n
      | $2 * {dimensions: {date: \$date, clientRequestHTTPHost: \$site, clientRefererHost: (if \$n == 0 then \"\" else \"flood-\(\$n).example\" end)}}
    ]}]}}}" >"${work}/answers/${date}.json"
  done
}
flood 1 '{count: null}'
output="$(report "${work}/answers")"
[ "$(grep -c 'reason=not-recognized' <<<"$output")" = 28 ] || fail 'every day must have the longest reason'
fits 'a report without a single known day'
flood 300 '{count: 1000000, sum: {visits: 1000000}}'
output="$(report "${work}/answers" ROW_LIMIT=1000)"
fits 'a report with many referrers'
for site in devantler.tech ksail.devantler.tech; do
  [ "$(grep -c "^${site} day=.* visits=300000000$" <<<"$output")" = 14 ] || fail 'many referrers must not push out a day'
  for week in before last; do has "${site} week=${week} from=flood-1.example visits=7000000"; done
done
grep -Eqx '[0-9]+ more referring websites are not shown' <<<"$output" || fail 'a cut list must say so'
shown="$(grep -c 'from=flood-' <<<"$output")"
has "$((4 * 299 - shown)) more referring websites are not shown"
pass 'the report fits the status of a pod, days first'

# ---- Wrong use ---------------------------------------------------------------
refused() { # description, then what report takes
  local status=0
  output="$(report "${@:2}")" || status=$?
  [ "$status" != 0 ] || fail "$1 was accepted"
  [ -z "$output" ] || fail "$1 printed a report"
}
refused 'a missing folder' "${work}/nowhere"
refused 'no limit' "${fixtures}/answers" ROW_LIMIT=
refused 'a limit that is no number' "${fixtures}/answers" ROW_LIMIT=8x
refused 'a limit of zero' "${fixtures}/answers" ROW_LIMIT=0
refused 'a time that is no time' "${fixtures}/answers" NOW=today
pass 'wrong use fails and prints no report'
