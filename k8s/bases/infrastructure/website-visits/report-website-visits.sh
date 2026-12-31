#!/bin/sh
# Turns Cloudflare's daily totals for our own two websites into the short report that agents read
# (platform#8849). It makes no network call and needs no credential. platform#8799 adds the job that
# asks Cloudflare and leaves this report in its pod's status, like the usage report does
# (k8s/bases/infrastructure/umami/cron-job-usage-report.yaml). The image of a job often has no bash,
# so this is plain sh.
#
# Usage: ROW_LIMIT=<n> [KNOWN_BOTS=counted|left-out] report-website-visits.sh <folder>
#
# The folder holds one file per UTC day, <YYYY-MM-DD>.json: Cloudflare's unchanged answer to a query
# for that day alone, because one failing part fails a whole Cloudflare query. The query must
#   - ask httpRequestsAdaptiveGroups of one zone for count, sum { visits } and
#     dimensions { date clientRequestHTTPHost clientRefererHost }. Without clientRefererHost, if our
#     plan does not give it, the report still has the days and says that the referrers were not read;
#   - filter on the day, the two websites, requestSource "eyeball" and pages that loaded, so without
#     images, scripts and other files. The answer does not show this, so the report relies on it;
#   - use ROW_LIMIT as its limit. An answer with that many rows may be cut off.
#
# KNOWN_BOTS says what the query does with known bots. Without it the report says that nobody knows.
#
# Prints at most 4096 bytes, which is what the status of a pod holds: one line per website for each
# of the 14 full UTC days before today, then the two weeks, then the websites that visits came from.
# A number is printed only when Cloudflare's answer for that day is whole and holds the website.
# Otherwise the line says UNKNOWN and why:
#   no-answer       there is no file for the day
#   failed          Cloudflare reported an error, or the file is no Cloudflare answer
#   cut-off         the answer has as many rows as the query allows
#   not-recognized  a row is for another day, or misses a field
#   duplicate       two rows are for the same website and referrer
#   no-rows         the answer does not mention the website. Cloudflare leaves out what it did not
#                   see, so this can be a day without requests or a website it no longer serves
#
# Rows for other websites are left out, and never named. Anyone can send a made-up referrer. A name
# therefore counts under "(other)" when it has fewer than 5 visits in the week, is no ordinary host
# name, looks like a long identifier or is another website of ours, which can be a customer's.
# Nothing else from an answer is printed, also not in an error.
set -eu

folder="${1:?a folder with one answer per day is required}"
: "${ROW_LIMIT:?the limit of the query is required}"
case "$ROW_LIMIT" in
  *[!0-9]* | 0*)
    echo 'ROW_LIMIT must be a whole number above zero' >&2
    exit 2
    ;;
esac
if [ ! -d "$folder" ]; then
  echo 'the folder with the answers does not exist' >&2
  exit 2
fi

# jq can quote its input in an error message, so none of its messages may be shown. A file that
# cannot be read is missing from the first jq's output, and its day becomes UNKNOWN.
report="$(
  for file in "$folder"/*.json; do
    jq -Rs --arg day "$(basename "$file" .json)" '{($day): .}' "$file" 2>/dev/null || true
  done | jq -rs --argjson limit "$ROW_LIMIT" --arg bots "${KNOWN_BOTS:-}" --arg now "${NOW:-}" '
    def sites: ["devantler.tech", "ksail.devantler.tech"];
    def total(value): reduce .[] as $row (0; . + ($row | value));
    def amount: type == "number" and . >= 0 and . <= 1e9 and . == floor;

    # The rows of an answer, or the reason why they cannot be used.
    def rows($day):
      if . == null then "no-answer" else
        (try fromjson catch null)
        | if type != "object" or (has("errors") | not) or (.errors != null and .errors != [])
          then "failed" else
            (try (.data.viewer.zones | if length == 1 then .[0].httpRequestsAdaptiveGroups else null end)
              catch null)
            | if type != "array" then "failed"
              elif length >= $limit then "cut-off"
              else map(try {
                  date: .dimensions.date, site: .dimensions.clientRequestHTTPHost,
                  from: .dimensions.clientRefererHost, requests: .count, visits: .sum.visits
                } catch {})
                | if all(.[]; .date == $day and (.site | type) == "string") then . else "not-recognized" end
              end
          end
      end;

    # One website on one day: its totals, or the reason why they are unknown.
    def totals($site):
      if type == "string" then {reason: .} else
        map(select(.site == $site))
        | if length == 0 then {reason: "no-rows"}
          elif all(.[]; (.requests | amount) and (.visits | amount) and
            (.from | type | . == "string" or . == "null")) | not then {reason: "not-recognized"}
          elif (unique_by(.from) | length) != length then {reason: "duplicate"}
          else {
              requests: total(.requests), visits: total(.visits),
              from: (if any(.[]; .from == null) then null else map({name: .from, visits}) end)
            }
          end
      end;

    def referrer:
      ascii_downcase
      | if . == "" then "(not given)"
        elif length <= 60 and test("\\A([a-z0-9]([a-z0-9-]*[a-z0-9])?\\.)+[a-z]{2,24}\\z")
          and (test("[0-9a-f]{12}|[0-9]{6}") | not)
          and ((endswith(".devantler.tech") | not) or IN(sites[])) then .
        else "(other)" end;
    def merged: group_by(.name) | map({name: .[0].name, visits: total(.visits)});

    (add // {}) as $answers
    | (if $now == "" then now else ($now | fromdateiso8601) end / 86400 | floor) as $today
    | [range($today - 14; $today) | . * 86400 | todate[0:10]] as $days
    | [$days[] as $day | {day: $day, rows: ($answers[$day] | rows($day))}] as $read
    | [sites[] as $site | {site: $site, days: [$read[] | {day} + (.rows | totals($site))]}] as $all
    | [
        $all[]
        | .site as $site
        | ({week: "before", days: .days[:7]}, {week: "last", days: .days[7:]})
        | (.days | map(select(.from))) as $sources
        | {
            site: $site, week, known: (.days | map(select(.reason | not)) | length),
            requests: (.days | total(.requests // 0)), visits: (.days | total(.visits // 0)),
            sources: ($sources | length),
            from: ($sources | map(.from[] | select(.visits > 0) | .name |= referrer) | merged
              | map(if .visits < 5 and .name != "(not given)" then .name = "(other)" else . end)
              | merged)
          }
      ] as $weeks
    | [
        "period: the 14 days before \($today * 86400 | todate[0:10]) (UTC). week=before starts \($days[0]), week=last starts \($days[7])",
        "note: page_requests counts loaded pages. A visit is a page opened from another website or directly. Neither counts people, and Cloudflare may estimate both.",
        "note: UNKNOWN is not zero. A from= line covers only the days in referrers_read.",
        "note: known bots are " + ({"counted": "counted", "left-out": "left out"}[$bots]
          // "UNKNOWN, so they may be counted"),
        (if any($read[]; (.rows | type) == "array" and any(.rows[]; .site | IN(sites[]) | not))
          then "note: Cloudflare also sent rows for other websites. They are left out." else empty end),
        ($all[] | .site as $site | .days[]
          | "\($site) day=\(.day) " + if .reason
            then "page_requests=UNKNOWN visits=UNKNOWN reason=\(.reason)"
            else "page_requests=\(.requests) visits=\(.visits)" end),
        ($weeks[]
          | (if .known == 7 then . else . + {requests: "UNKNOWN", visits: "UNKNOWN"} end)
          | "\(.site) week=\(.week) page_requests=\(.requests) visits=\(.visits) days_read=\(.known)/7 referrers_read=\(.sources)/7"),
        ($weeks[] | . as $week | .from[] | select(.name | startswith("("))
          | "\($week.site) week=\($week.week) from=\(.name) visits=\(if .visits < 5 then "fewer than 5" else .visits end)")
      ] as $fixed
    # One name of each website and week in turn, so that none can push the others out.
    | [
        $weeks | to_entries[] | .key as $turn | .value as $week
        | $week.from | map(select(.name | startswith("(") | not)) | sort_by(-.visits, .name) | to_entries[]
        | {place: [.key, $turn], line: "\($week.site) week=\($week.week) from=\(.value.name) visits=\(.value.visits)"}
      ]
    | sort_by(.place)
    # Every line is plain ASCII, so a character is a byte.
    | reduce .[].line as $line ({lines: $fixed, size: ($fixed | total(length + 1)), left: 0};
        if .left > 0 or .size + ($line | length) + 1 > 4000 then .left += 1
        else .lines += [$line] | .size += ($line | length) + 1 end)
    | .lines[], (if .left > 0 then "\(.left) more referring websites are not shown" else empty end)
  ' 2>/dev/null
)" || {
  echo 'the report could not be made' >&2
  exit 1
}
printf '%s\n' "$report"
