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
for option in --fail --location --retry-all-errors --max-time --connect-timeout --speed-time; do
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

# A missing digest must fail before anything is downloaded, also in bash 3.2 with a trap.
status=0
bash -c 'set -Eeuo pipefail; trap true EXIT; source "$1"; pinned_download "$2" "" "$3"; echo reached' _ \
  "${library}" "${address}" "${scratch}/tool" >"${scratch}/stdout" 2>/dev/null || status=$?
[ "${status}" -eq 2 ] || fail 'a missing digest must fail'
[ ! -s "${scratch}/stdout" ] || fail 'a test must not continue without a digest'

# A caller's own `set -e` must stop on a lost download.
if bash -c 'set -euo pipefail; source "$1"; curl() { return 22; }; pinned_download "$2" x "$3"; echo reached' _ \
  "${library}" "${address}" "${scratch}/tool" >"${scratch}/stdout" 2>/dev/null; then
  fail 'a lost download must stop its test'
fi
[ ! -s "${scratch}/stdout" ] || fail 'a test must not continue without its file'

# shellcheck disable=SC2329 # docker_download calls this stub.
# Stand in for docker: fail with ${docker_error} until run ${docker_good_run}.
docker() {
  printf 'call\n' >>"${scratch}/calls"
  if [ "$(wc -l <"${scratch}/calls")" -ge "${docker_good_run}" ]; then
    echo built
    return 0
  fi
  printf '%s\n' "${docker_error}" >&2
  return 17
}

# Run a build that fails with message $1 until run $2. It must take $3 runs and
# end with status $4.
docker_case() {
  docker_error="$1" docker_good_run="$2" status=0
  : >"${scratch}/calls"
  DOCKER_DOWNLOAD_RETRY_DELAY=0 docker_download build . >"${scratch}/stdout" 2>"${scratch}/stderr" || status=$?
  [ "$(wc -l <"${scratch}/calls")" -eq "$3" ] || fail "docker must run $3 time(s) for: $1"
  [ "${status}" -eq "$4" ] || fail "docker must end with status $4 for: $1"
  [ "${status}" -eq 0 ] || grep -qF -- "$1" "${scratch}/stderr" || fail "the log must show: $1"
}

docker_case '' 1 1 0
[ "$(cat "${scratch}/stdout")" = built ] || fail 'a good build must print its output'
while IFS= read -r message; do
  docker_case "${message}" 3 3 0
done <<'LOST'
ERROR: failed to solve: failed to load cache key: invalid response status 503
unexpected status from GET request to https://x.invalid/v2/a: 502 Bad Gateway
received unexpected HTTP status: 500 Internal Server Error
toomanyrequests: retry-after: 1ms
net/http: TLS handshake timeout
dial tcp: lookup x.invalid: no such host
read tcp 10.0.0.1:1->10.0.0.2:443: read: connection reset by peer
LOST
docker_case 'invalid response status 503' 9 4 17
while IFS= read -r message; do
  docker_case "${message}" 9 1 17
done <<'FINAL'
ERROR: failed to solve: digest mismatch for https://x.invalid/a: sha256:0 (expected: sha256:1) after status 503
failed to solve: process "/bin/sh -c false" did not complete successfully: exit code: 1
invalid response status 404
Error response from daemon: manifest unknown
FINAL

# Tests must pull and build images with the helper, because both download.
unguarded="$(grep -rnE '^[^#]*(^|[^_[:alnum:]])docker (pull|build) ' "${root_dir}/scripts/tests" --include='*.sh' |
  grep -vE '/test-pinned-download-lib\.sh:|docker build --network none' || true)"
[ -z "${unguarded}" ] || fail "use docker_download: ${unguarded}"

# Print the commands in the shell files under $1 that download from the internet
# without the helper: curl or wget with an https address, an HTTPS-only rule, or
# permission to follow redirects. Commands can span lines. Calls to a
# test's own local server have none of these.
direct_downloads() {
  find "$1" -type f \( -name '*.sh' -o -name '*.shlib' \) ! -name pinned-download.shlib \
    ! -name test-pinned-download-lib.sh | sort | while IFS= read -r file; do
    awk -v file="${file#"$1"/}" '
      { line = line $0 }
      /\\$/ { sub(/\\$/, " ", line); next }
      { if (line !~ /^[[:space:]]*#/) print file ": " line; line = "" }
    ' "${file}"
  done | grep -E ':(.*[^[:alnum:]_./-])?(curl|wget)[[:space:]]' |
    grep -E 'https://|--proto(-redir)?[ =]["'"'"']?=https|--location|[[:space:]]-[[:alpha:]]*L' || true
}

# The scan must find each way to write a download, and leave local calls alone.
mkdir -p "${scratch}/planted/lib" "${scratch}/local"
planted=0
while IFS= read -r command; do
  planted=$((planted + 1))
  printf '%s\n' "${command}" >"${scratch}/planted/lib/${planted}.sh"
  [ -n "$(direct_downloads "${scratch}/planted")" ] || fail "the scan misses: ${command}"
  rm "${scratch}/planted/lib/${planted}.sh"
done <<'PLANTED'
curl --fail "https://x.invalid/a" -o a
curl -fsSL "$url" -o a
curl --proto "=https" "$url" -o a
curl --proto '=https' "$url" -o a
x="$(curl -fs https://x.invalid/a)"
echo ${#a}; curl -fs https://x.invalid/a
if ! wget -q https://x.invalid/a; then
PLANTED
[ "${planted}" -eq 7 ] || fail 'the planted downloads were not read'
printf 'curl --fail %s\n  "https://x.invalid/a" -o a\n' "\\" >"${scratch}/planted/lines.sh"
[ -n "$(direct_downloads "${scratch}/planted")" ] || fail 'the scan misses a command that spans lines'
printf '%s\n' '# curl https://x.invalid/a' 'curl -sS --max-time 5 "http://127.0.0.1:8080/a"' \
  'curl --proto "=http" http://127.0.0.1:8080/jmap' >"${scratch}/local/a.sh"
[ -z "$(direct_downloads "${scratch}/local")" ] || fail 'the scan must leave local calls alone'

# The excluded tests only quote a download that another check must refuse.
unguarded="$(direct_downloads "${root_dir}/scripts/tests" |
  grep -vE '^test-(github-broker-independence|setup-talosctl)\.sh: ' || true)"
[ -z "${unguarded}" ] || fail "download files with pinned_download: ${unguarded}"
printf 'PASS: downloads are retried for 50 seconds, and a lost one fails its test by address\n'
