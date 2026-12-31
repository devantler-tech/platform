#!/usr/bin/env bash
# Runs the collector and real formatter with a fixed clock and a stub Cloudflare API.
set -euo pipefail

root_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
work="$(mktemp -d)"
trap 'rm -rf "$work"' EXIT
mkdir "$work/bin" "$work/tmp"
config="$root_dir/k8s/bases/infrastructure/website-visits/config-map.yaml"
for script in collect-website-visits.sh report-website-visits.sh; do
  SCRIPT_KEY="$script" yq -N -er '.data[strenv(SCRIPT_KEY)] | select(tag == "!!str" and length > 0)' \
    "$config" >"$work/$script"
done
shellcheck "$work/collect-website-visits.sh" "$work/report-website-visits.sh"
readonly token=synthetic-bearer_test-token
readonly zone=0123456789abcdef0123456789abcdef
printf 'Authorization: Bearer %s' "$token" >"$work/request-header"

fail() {
  printf 'FAIL: %s\n' "$1" >&2
  exit 1
}

# Remove this check with the temporary Job when enabling the CronJob.
kubectl kustomize "$root_dir/k8s/providers/hetzner/infrastructure/operations" |
  yq -N -o=json 'select(.metadata.namespace == "umami" and
    ((.kind == "Job" and .metadata.name == "website-visits-probe") or
    (.kind == "CronJob" and .metadata.name == "website-visits")))' |
  jq -se '
    map(select(.kind == "Job")) as $jobs |
    map(select(.kind == "CronJob")) as $cronjobs |
    ($jobs | length) == 1 and ($cronjobs | length) == 1 and
    ($jobs[0] as $probe | $cronjobs[0].spec as $schedule |
      $schedule.suspend == true and
      $probe.spec == $schedule.jobTemplate.spec and
      $probe.spec.backoffLimit == 0 and $probe.spec.activeDeadlineSeconds == 360 and
      (($probe.spec.completions // 1) == 1) and (($probe.spec.parallelism // 1) == 1) and
      ($probe.spec.suspend != true) and ($probe.spec | has("ttlSecondsAfterFinished") | not) and
      ($probe.metadata.annotations["kustomize.toolkit.fluxcd.io/force"] != "enabled"))
  ' >/dev/null || fail 'the production probe must match the suspended schedule and run once with a deadline'
printf '%s\n' 'ok: the production probe uses the suspended CronJob template and keeps its result'

cat >"$work/bin/date" <<'EOF'
#!/usr/bin/env bash
printf '%s\n' "$*" >>"$TEST_WORK/clock"
if [[ $(wc -l <"$TEST_WORK/clock") -gt 1 ]]; then
  printf '%s\n' '2027-01-03T00:00:00Z'
else
  printf '%s\n' '2027-01-02T00:00:00Z'
fi
EOF

cat >"$work/bin/curl" <<'EOF'
#!/usr/bin/env bash
set -euo pipefail
: >"$TEST_WORK/curl-invoked"

violation() {
  printf '%s\n' "$1" >>"$TEST_WORK/violations"
  exit 1
}

[[ "$*" != *"$TEST_TOKEN"* && "$*" != *"$TEST_ZONE"* ]] || violation 'credential exposed in curl arguments'
[[ ! -v token && ! -v zone_id ]] || violation 'credential exported to curl'
expected=(--disable --silent --fail --proto '=https' --noproxy '*' --connect-timeout 5 --max-time 10
  --max-filesize 2097152 --header "@$CLOUDFLARE_HEADER_FILE" --header 'Content-Type: application/json' --data-binary)
[[ "${*:1:${#expected[@]}}" == "${expected[*]}" ]] || violation 'incorrect curl safety options'
shift "${#expected[@]}"
[[ $# == 6 && $1 == @* && $2 == --output && $4 == --write-out && $5 == '%{http_code}' &&
  $6 == https://api.cloudflare.com/client/v4/graphql ]] || violation 'incorrect request output or endpoint'
request="${1#@}"
response="$3"
[[ "$request" == "$TEST_WORK"/tmp/website-visits.*/request.json &&
  "$response" == "${request%/*}/response.json" ]] || violation 'request or response outside private temp directory'
[[ $(cat -- "$CLOUDFLARE_HEADER_FILE") == "Authorization: Bearer $TEST_TOKEN" ]] || violation 'incorrect authorization header file'

printf '%s\n' 'raw-curl-error' >&2
if jq -e '. == {query: "query { viewer { zones(limit: 2) { zoneTag } } }"}' "$request" >/dev/null; then
  printf '%s\n' discovery >>"$TEST_WORK/calls"
  jq -n --arg zone "$TEST_ZONE" --arg mode "$TEST_MODE" --arg raw "$TEST_TOKEN" '
    {errors: null, data: {viewer: {zones: [{zoneTag: $zone}]}}}
    | if $mode == "multiple" then .data.viewer.zones += [{zoneTag: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}]
      elif $mode == "none" then .data.viewer.zones = []
      elif $mode == "invalid" then .data.viewer.zones[0].zoneTag = $raw
      elif $mode == "discovery-error" then .errors = [{message: $raw}]
      else . end
  ' >"$response"
  printf '200'
  exit 0
fi

day=$(jq -er '.query | capture("date: \"(?<day>[0-9]{4}-[0-9]{2}-[0-9]{2})\"").day' "$request") || violation 'query is missing its date'
kind=referrers
selection=' clientRefererHost'
if ! jq -e '.query | contains("clientRefererHost")' "$request" >/dev/null; then
  kind=totals
  selection=''
fi
query="query WebsiteVisits(\$zoneTag: string!) {
  viewer { zones(filter: {zoneTag: \$zoneTag}) { httpRequestsAdaptiveGroups(limit: 3, filter: {
    date: \"$day\" clientRequestHTTPHost_in: [\"devantler.tech\", \"ksail.devantler.tech\"] requestSource: \"eyeball\"
    clientRequestHTTPMethodName: \"GET\" edgeResponseStatus_geq: 200 edgeResponseStatus_lt: 300 edgeResponseContentTypeName: \"html\"
  }) { count sum { visits } dimensions { date clientRequestHTTPHost$selection } } } }
}"
jq -e --arg query "$query" --arg zone "$TEST_ZONE" '
  (.variables == {zoneTag: $zone}) and ((.query | gsub("\\s"; "")) == ($query | gsub("\\s"; "")))
' "$request" >/dev/null || violation 'day, zone, filters or requested fields differ from the expected query'
printf '%s %s\n' "$day" "$kind" >>"$TEST_WORK/calls"

jq -n --arg day "$day" --arg kind "$kind" --arg mode "$TEST_MODE" --arg raw "$TEST_TOKEN raw-provider-error" '
  def rows: .data.viewer.zones[0].httpRequestsAdaptiveGroups;
  {errors: null, data: {viewer: {zones: [{httpRequestsAdaptiveGroups: [
    ("devantler.tech", "ksail.devantler.tech") | {count: 19, sum: {visits: 8}, dimensions: {date: $day, clientRequestHTTPHost: .}}
    | if $kind == "referrers" then .dimensions.clientRefererHost = "search.example" else .count = 30 end
  ]}]}}}
  | if $mode == "outage" or $day == "2026-12-21" or ($day == "2026-12-20" and $kind == "referrers")
    then .errors = [{message: $raw}] | rows[0].count = 9900
    elif $kind == "referrers" and ($day == "2026-12-24" or $day == "2026-12-25")
    then rows += [rows[0] | .dimensions.clientRefererHost = "other.example"]
    elif $day == "2026-12-27" then rows |= .[:1]
    else . end
' >"$response"
if [[ "$TEST_MODE" == mixed ]]; then
  case "$day $kind" in
    '2026-12-22 '* | '2026-12-24 totals') printf '000'; exit 28 ;;
    '2026-12-23 '*) printf '302'; exit 0 ;;
    '2026-12-26 referrers') printf '%s' '<html>raw-provider-error</html>' >"$response" ;;
  esac
fi
printf '200'
EOF
chmod +x "$work/bin/date" "$work/bin/curl"

run() {
  : >"$work/calls"
  : >"$work/clock"
  : >"$work/violations"
  rm -f "$work/curl-invoked"
  status=0
  env -i PATH="$work/bin:$PATH" TZ=Pacific/Kiritimati TMPDIR="$work/tmp" \
    TEST_WORK="$work" TEST_TOKEN="$token" TEST_ZONE="$zone" TEST_MODE="$1" \
    zone_id=exported-input ROW_LIMIT=3 CLOUDFLARE_HEADER_FILE="$work/request-header" \
    "${@:2}" sh "$work/collect-website-visits.sh" >"$work/stdout" 2>"$work/stderr" || status=$?
  [[ ! -s "$work/violations" ]] || fail "$(cat "$work/violations")"
  [[ -z $(ls -A "$work/tmp") ]] || fail 'collector left a temporary directory'
  if grep -Fq -e "$token" -e "$zone" -e 'raw-' "$work/stdout" "$work/stderr"; then
    fail 'collector printed credentials or an unsanitized provider error'
  fi
}

has() { grep -Fqx -- "$1" "$work/stdout" || fail "missing report line: $1"; }
run mixed
[[ "$status" == 0 && ! -s "$work/stderr" ]] || fail 'mixed daily results did not produce a clean report'
[[ $(cat "$work/clock") == '-u +%Y-%m-%dT%H:%M:%SZ' ]] || fail 'UTC clock was not captured exactly once'
{
  printf '%s\n' discovery
  for date in 2026-12-{19..31} 2027-01-01; do
    printf '%s referrers\n' "$date"
    case "$date" in 2026-12-2[0-6]) printf '%s totals\n' "$date" ;; esac
  done
} >"$work/expected-calls"
diff -u "$work/expected-calls" "$work/calls" || fail 'days or same-day fallback calls are wrong'
has 'period: the 14 days before 2027-01-02 (UTC). week=before starts 2026-12-19, week=last starts 2026-12-26'
has 'note: known bots are counted'
has 'devantler.tech week=before page_requests=UNKNOWN visits=UNKNOWN days_read=3/7 referrers_read=1/7'
has 'devantler.tech week=last page_requests=144 visits=56 days_read=7/7 referrers_read=6/7'
has 'devantler.tech week=last from=search.example visits=48'
has 'devantler.tech day=2026-12-20 page_requests=30 visits=8'
has 'devantler.tech day=2026-12-21 page_requests=UNKNOWN visits=UNKNOWN reason=failed'
has 'devantler.tech day=2026-12-22 page_requests=UNKNOWN visits=UNKNOWN reason=no-answer'
has 'devantler.tech day=2026-12-23 page_requests=UNKNOWN visits=UNKNOWN reason=no-answer'
has 'devantler.tech day=2026-12-24 page_requests=UNKNOWN visits=UNKNOWN reason=cut-off'
has 'devantler.tech day=2026-12-25 page_requests=30 visits=8'
has 'devantler.tech day=2026-12-26 page_requests=30 visits=8'
has 'ksail.devantler.tech day=2026-12-27 page_requests=UNKNOWN visits=UNKNOWN reason=no-rows'
for site in devantler.tech ksail.devantler.tech; do
  [[ $(awk -v site="$site" '$1 == site && $2 ~ /^day=/ {count++} END {print count}' "$work/stdout") == 14 ]] ||
    fail "the report must contain 14 days for $site"
done
[[ $(wc -c <"$work/stdout") -le 4096 ]] || fail 'the report exceeded the termination message limit'
printf '%s\n' 'ok: one captured UTC clock, fixed queries, same-day totals and safe partial results'

run outage
[[ "$status" != 0 && $(cat "$work/stderr") == 'Cloudflare returned no usable daily answers' ]] ||
  fail 'a complete daily outage did not return a fixed failure'
[[ $(grep -c 'reason=failed' "$work/stdout") == 28 && $(wc -l <"$work/calls") == 29 ]] ||
  fail 'a complete daily outage did not produce a full unknown report'
printf '%s\n' 'ok: an outage produces an unknown report and fails the job'

for mode in multiple none invalid discovery-error; do
  run "$mode"
  [[ "$status" != 0 && ! -s "$work/stdout" && $(cat "$work/calls") == discovery ]] ||
    fail "zone discovery accepted $mode or called an analytics dataset"
done
printf '%s\n' 'ok: zone discovery requires exactly one valid zone and no API errors'

refused() {
  run mixed "$@"
  [[ "$status" != 0 && ! -s "$work/stdout" && ! -e "$work/curl-invoked" ]] || fail 'bad input did not fail before curl'
}
refused ROW_LIMIT=
refused ROW_LIMIT=0
refused ROW_LIMIT=10001
refused ROW_LIMIT='3}) { forged'
refused CLOUDFLARE_HEADER_FILE="$work/missing"
: >"$work/bad-header"
refused CLOUDFLARE_HEADER_FILE="$work/bad-header"
printf ' \t\n' >"$work/bad-header"
refused CLOUDFLARE_HEADER_FILE="$work/bad-header"
printf 'Authorization: Bearer %s\nX-Injected: raw-injected-header\n' "$token" >"$work/bad-header"
refused CLOUDFLARE_HEADER_FILE="$work/bad-header"
printf 'Authorization: Bearer %s\n\n' "$token" >"$work/bad-header"
refused CLOUDFLARE_HEADER_FILE="$work/bad-header"
printf 'Authorization: Bearer %s\r\n' "$token" >"$work/bad-header"
refused CLOUDFLARE_HEADER_FILE="$work/bad-header"
printf '%s\n' 'ok: bad limits and header files fail before curl'
