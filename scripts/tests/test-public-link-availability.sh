#!/usr/bin/env bash
set -euo pipefail

script_dir=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
fixture_dir=$(mktemp -d)
trap 'rm -r -- "$fixture_dir"' EXIT
report="$fixture_dir/report.json"
baseline="$fixture_dir/baseline.json"
day=$(date -u +%F)
started_at=$(date -u +%s)

fixture() {
  local outage_code=$1 timeout=$2
  jq -n --argjson outage "$outage_code" --argjson timeout "$timeout" '
    def result($url; $code): {url: $url, status: {code: $code, text: "Result"}};
    { total: 4, successful: (2 + (if $outage == 200 then 1 else 0 end) - $timeout),
      errors: (if $outage == 200 then 1 else 2 end), timeouts: $timeout,
      error_map: {"README.md":
        ([result("https://example.net/missing"; 404)] +
         [select($outage != 200) | result("https://example.org/page?setting=fixture"; $outage)])},
      timeout_map: (if $timeout == 0 then {} else
        {"README.md": [result("https://example.com/slow"; null)]} end) }
  ' > "$report"
}

check() {
  local expected_status=$1 expected_output=$2 exit_code=${3:-2}
  local output status=0
  output=$(bash "$script_dir/public-link-availability.sh" compare "$exit_code" "$report" "$baseline" \
    "$day" "$started_at" 2>&1) || status=$?
  if [[ "$status" != "$expected_status" || "$output" != *"$expected_output"* ||
        "$output" == *'setting=fixture'* ]]; then
    printf 'FAIL expected exit %s and %s\n%s\n' "$expected_status" "$expected_output" "$output" >&2
    exit 1
  fi
}

fixture 503 1
bash "$script_dir/public-link-availability.sh" record 2 "$report" "$baseline" "$day" "$started_at"
jq -e '.hashes | length == 2' "$baseline" >/dev/null
if grep -q 'example\.' "$baseline"; then
  printf 'FAIL baseline retained a URL\n' >&2
  exit 1
fi

check 2 'less than 30 minutes old'
jq --argjson started_at "$started_at" '.finished_at = ($started_at - 1800)' "$baseline" > "$fixture_dir/old.json"
mv "$fixture_dir/old.json" "$baseline"

check 1 'Unavailable in both readings https://example.com/slow'
check 1 'Unavailable in both readings https://example.org/page'
fixture 200 0
check 0 'No public link was unavailable in both readings.'
fixture 429 0
check 0 'No public link was unavailable in both readings.'
check 2 'link scan did not complete' 1

printf '{"total": 4, "successful": 3, "errors": 1, "timeouts": 0, "error_map": {}, "timeout_map": {}}\n' > "$report"
check 2 'incomplete link report'
fixture 200 0
jq '.day = "2000-01-01"' "$baseline" > "$fixture_dir/old.json"
mv "$fixture_dir/old.json" "$baseline"
check 2 'first reading is missing, invalid'
printf 'PASS persistent errors, timeouts, recovery, rate limiting, missing evidence and window checks\n'
