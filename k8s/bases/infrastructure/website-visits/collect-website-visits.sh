#!/bin/sh
# Collect the last 14 completed UTC days for the website visits report.
# ROW_LIMIT is the query limit. CLOUDFLARE_TOKEN_FILE defaults to /credentials/token.
set +ax
set -eu
export LC_ALL=C
umask 077

fail() {
  printf '%s\n' "$1" >&2
  exit 1
}

[ "$#" -eq 0 ] || fail 'usage: collect-website-visits.sh'
case "${ROW_LIMIT:-}" in
  '' | 0* | *[!0-9]* | ??????*) fail 'ROW_LIMIT must be an integer from 1 to 10000' ;;
esac
[ "$ROW_LIMIT" -le 10000 ] || fail 'ROW_LIMIT must be an integer from 1 to 10000'

# Only a single bearer token is allowed, with or without a final newline.
unset token zone_id
token_file="${CLOUDFLARE_TOKEN_FILE:-/credentials/token}"
token=$(jq -erRs 'select(test("\\A[A-Za-z0-9_-]+\\n?\\z")) | sub("\\n\\z"; "")' \
  2>/dev/null <"$token_file") || fail 'the Cloudflare token is missing or invalid'

now=$(date -u '+%Y-%m-%dT%H:%M:%SZ' 2>/dev/null) || fail 'the UTC clock could not be read'
days=$(jq -nr --arg now "$now" '
  ($now | fromdateiso8601 / 86400 | floor) as $today
  | range($today - 14; $today) * 86400 | todate[0:10]
' 2>/dev/null) || fail 'the UTC dates could not be calculated'

script_dir=$(CDPATH='' cd -- "$(dirname -- "$0")" && pwd)
work=$(mktemp -d "${TMPDIR:-/tmp}/website-visits.XXXXXX")
trap 'rm -rf "$work"' EXIT
trap 'exit 1' HUP INT TERM
answers="$work/answers"
mkdir "$answers"
request="$work/request.json"
response="$work/response.json"

fetch() {
  : >"$response" || fail 'the Cloudflare response could not be collected'
  status=$(
    printf 'Authorization: Bearer %s\n' "$token" |
      curl --disable --silent --fail --proto '=https' --noproxy '*' \
        --connect-timeout 5 --max-time 10 --max-filesize 2097152 \
        --header @- --header 'Content-Type: application/json' --data-binary "@$request" \
        --output "$response" --write-out '%{http_code}' \
        https://api.cloudflare.com/client/v4/graphql 2>/dev/null
  ) || return 1
  [ "$status" = 200 ]
}

# Check the same single-zone response shape for discovery and daily reads. Error text stays private.
one_zone='select(length == 1) | .[0]
  | select(type == "object" and has("errors") and (.errors == null or .errors == []))
  | .data.viewer.zones | select(type == "array" and length == 1) | .[0]'

# Request at most two zone IDs so a token with access to more than one cannot pass the check.
printf '%s\n' '{"query":"query { viewer { zones(limit: 2) { zoneTag } } }"}' >"$request"
fetch || fail 'the Cloudflare zone could not be read'
zone_id=$(jq -ers "$one_zone"' | .zoneTag | select(type == "string" and test("\\A[0-9A-Fa-f]{32}\\z"))' \
  "$response" 2>/dev/null) || fail 'Cloudflare must return exactly one valid zone'

write_daily_request() {
  printf '%s' "$zone_id" | jq -cRs --arg day "$day" --argjson limit "$ROW_LIMIT" --arg referrer "$1" '
    {
      query: "query WebsiteVisits($zoneTag: string!) {
        viewer {
          zones(filter: {zoneTag: $zoneTag}) {
            httpRequestsAdaptiveGroups(limit: \($limit), filter: {
              date: \"\($day)\"
              clientRequestHTTPHost_in: [\"devantler.tech\", \"ksail.devantler.tech\"]
              requestSource: \"eyeball\"
              clientRequestHTTPMethodName: \"GET\"
              edgeResponseStatus_geq: 200
              edgeResponseStatus_lt: 300
              edgeResponseContentTypeName: \"html\"
            }) {
              count
              sum { visits }
              dimensions { date clientRequestHTTPHost\($referrer) }
            }
          }
        }
      }",
      variables: {zoneTag: .}
    }
  ' >"$request" 2>/dev/null || fail 'the daily Cloudflare query could not be made'
}

whole_answer() {
  jq -es --argjson limit "$ROW_LIMIT" "$one_zone"' |
    .httpRequestsAdaptiveGroups | type == "array" and length < $limit' "$1" >/dev/null 2>&1
}

have_answer=false
while IFS= read -r day; do
  answer="$answers/$day.json"
  write_daily_request ' clientRefererHost'
  if fetch; then
    mv "$response" "$answer"
    if whole_answer "$answer"; then
      have_answer=true
      continue
    fi
  fi

  # A referrer dimension can cause a query error or fill the row limit. Try totals for the same day.
  # Keep the original answer for the formatter to diagnose if neither query succeeds.
  write_daily_request ''
  if fetch; then
    if whole_answer "$response"; then
      mv "$response" "$answer"
      have_answer=true
    elif [ ! -f "$answer" ]; then
      mv "$response" "$answer"
    fi
  fi
done <<EOF
$days
EOF

NOW="$now" KNOWN_BOTS=counted sh "$script_dir/report-website-visits.sh" "$answers"
[ "$have_answer" = true ] || fail 'Cloudflare returned no usable daily answers'
