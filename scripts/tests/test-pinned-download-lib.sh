#!/usr/bin/env bash

# A lost download must be retried by curl, and one that stays lost must stop its
# test and name the address (#8513). The stub below stands in for curl.
set -euo pipefail

root_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
library="${root_dir}/scripts/tests/lib/pinned-download.shlib"
# shellcheck source=/dev/null
source "${library}"
scratch="$(mktemp -d)"
trap 'rm -rf "${scratch}"' EXIT
readonly address=https://downloads.example.invalid/tool.tar.gz
readonly other_digest=0000000000000000000000000000000000000000000000000000000000000000

# Print the supplied failure message to stderr and stop the test.
fail() {
  printf 'FAIL: %s\n' "$1" >&2
  exit 1
}

# Record the arguments, write a file, and end with ${curl_status}.
curl() {
  printf '%s\n' "$@" >"${scratch}/arguments"
  printf 'call\n' >>"${scratch}/calls"
  printf 'tool' >"${scratch}/tool"
  return "${curl_status}"
}

# Run one download with curl ending in status $1 and the reviewed digest $2.
download() {
  curl_status="$1"
  : >"${scratch}/calls"
  status=0
  pinned_download "${address}" "$2" "${scratch}/tool" --max-filesize 1000 2>"${scratch}/stderr" || status=$?
  [ "$(wc -l <"${scratch}/calls")" -eq 1 ] || fail 'the helper must call curl exactly once'
}

# The number that follows option $1 in the recorded arguments.
value() {
  awk -v option="$1" 'found { print; exit } $0 == option { found = 1 }' "${scratch}/arguments"
}

actual_digest="$(printf 'tool' | { sha256sum 2>/dev/null || shasum -a 256; } | cut -d ' ' -f 1)"
download 0 "${actual_digest}"
[ "${status}" -eq 0 ] || fail 'a good download must pass'
[ ! -s "${scratch}/stderr" ] || fail 'a good download must print nothing'
[ -f "${scratch}/tool" ] || fail 'a good download must keep its file'
[ $(($(value --retry) * $(value --retry-delay))) -ge 45 ] || fail 'retries must last at least 45 seconds'
[ "$(value --retry-max-time)" -le 300 ] || fail 'retries must stop within 300 seconds'
[ "$(value --max-filesize)" -eq 1000 ] || fail 'further arguments must reach curl'
for option in --fail --location --retry-all-errors --max-time --connect-timeout; do
  grep -qxF -- "${option}" "${scratch}/arguments" || fail "curl must get ${option}"
done
[ "$(value --proto)$(value --proto-redir)" = '=https=https' ] || fail 'only HTTPS is allowed'

download 22 "${actual_digest}"
[ "${status}" -eq 22 ] || fail 'a lost download must fail with the status of curl'
grep -qF "could not download ${address}" "${scratch}/stderr" || fail 'a lost download must name its address'
[ ! -e "${scratch}/tool" ] || fail 'a lost download must leave no file'

download 0 "${other_digest}"
[ "${status}" -eq 1 ] || fail 'a file with another digest must fail'
grep -qF "${address} has digest" "${scratch}/stderr" || fail 'a wrong digest must name its address'
[ ! -e "${scratch}/tool" ] || fail 'a file with another digest must not stay'

# A caller's own `set -e` must stop on a lost download.
if bash -c 'set -euo pipefail; source "$1"; curl() { return 22; }; pinned_download "$2" x "$3"; echo reached' _ \
  "${library}" "${address}" "${scratch}/tool" >"${scratch}/stdout" 2>/dev/null; then
  fail 'a lost download must stop its test'
fi
[ ! -s "${scratch}/stdout" ] || fail 'a test must not continue without its file'

# Every test downloads from the internet through the helper. A command can span
# lines. The two excluded tests only quote a download that another check must refuse.
unguarded="$(
  for test in "${root_dir}"/scripts/tests/test-*.sh; do
    sed -e ':join' -e '/\\$/{N;s/\\\n//;b join' -e '}' "${test}" |
      grep -E "^[^#]*(^|[[:space:]])(curl|wget)[[:space:]].*(--proto '?=https|https://)" | sed "s|^|${test##*/}: |" || true
  done | grep -vE '^test-(github-broker-independence|setup-talosctl)\.sh: ' || true
)"
[ -z "${unguarded}" ] || fail "download files with pinned_download: ${unguarded}"
printf 'PASS: downloads are retried for 50 seconds, and a lost one fails its test by address\n'
