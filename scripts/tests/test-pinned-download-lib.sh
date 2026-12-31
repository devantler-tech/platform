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
# Copies kept on this machine must not decide the test.
export PINNED_DOWNLOADS_KEPT="${scratch}/kept"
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

# A kept copy replaces the download, and still needs the reviewed digest (#8781).
mkdir "${PINNED_DOWNLOADS_KEPT}"
printf 'tool' >"${PINNED_DOWNLOADS_KEPT}/${actual_digest}"
printf 'changed' >"${PINNED_DOWNLOADS_KEPT}/${other_digest}"
# Every address is down: only the kept copy can make this pass.
curl_status=22
: >"${scratch}/calls"
pinned_download "${address}" "${actual_digest}" "${scratch}/tool" 2>"${scratch}/stderr" ||
  fail 'a kept copy must work while its address is down'
[ "$(cat "${scratch}/tool")" = tool ] || fail 'the kept copy must reach the output'
grep -qF "Using the kept copy of ${address}" "${scratch}/stderr" || fail 'the log must name a kept copy'
if pinned_download "${address}" "${other_digest}" "${scratch}/tool" 2>"${scratch}/stderr"; then
  fail 'a changed kept copy must fail the check'
fi
grep -qF "${address} has digest" "${scratch}/stderr" || fail 'a changed kept copy must name its address'
[ ! -e "${scratch}/tool" ] || fail 'a changed kept copy must not stay'
[ ! -s "${scratch}/calls" ] || fail 'a kept copy must not be downloaded'

# BuildKit cannot reach the runner cache. The test stages verified inputs and
# preserves the Dockerfile destinations and modes without a remote instruction.
# shellcheck source=/dev/null
source "${root_dir}/scripts/tests/lib/native-mail-assets.shlib"
assets="${scratch}/docker-build"
mkdir "${assets}"
printf 'FROM scratch\nADD --chmod=0444 --checksum=sha256:%s %s /target\n' \
  "${actual_digest}" "${address}" >"${scratch}/Dockerfile"
stage_native_mail_assets "${scratch}/Dockerfile" "${assets}" >"${assets}/Dockerfile" 2>"${scratch}/stderr" ||
  fail 'a native mail build must stage a kept asset while its address is down'
grep -qxF "COPY --chmod=0444 pinned-mail-assets/${actual_digest} /target" "${assets}/Dockerfile" ||
  fail 'the native mail context must copy the verified file to its original target and mode'
[ "$(cat "${assets}/pinned-mail-assets/${actual_digest}")" = tool ] || fail 'the exact file must reach the build context'
[ ! -s "${scratch}/calls" ] || fail 'Docker build staging must not issue a cached request'
mkdir "${scratch}/invalid-add"
printf '  add %s /target\n' "${address}" >"${scratch}/Dockerfile"
if stage_native_mail_assets "${scratch}/Dockerfile" "${scratch}/invalid-add" 2>"${scratch}/stderr"; then
  fail 'an unpinned remote ADD must not reach BuildKit'
fi

rm -r "${PINNED_DOWNLOADS_KEPT}"

# Main keeps each listed file under its digest, and keeps nothing after a lost download.
list="${root_dir}/scripts/tests/pinned-downloads.txt"
printf '# a comment\n\n%s %s\n' "${actual_digest}" "${address}" >"${scratch}/list"
mkdir "${scratch}/bin"
# shellcheck disable=SC2016 # the stub expands these itself.
printf '%s\n' '#!/usr/bin/env bash' 'while [ "$1" != --output ]; do shift; done' \
  '[ -z "${CURL_DOWN:-}" ] || exit 22' 'printf tool >"$2"' >"${scratch}/bin/curl"
chmod +x "${scratch}/bin/curl"
# Keep the listed files in the directory $1, with the stub as curl.
keep() {
  PATH="${scratch}/bin:${PATH}" bash -c 'set -euo pipefail; source "$1"; keep_pinned_downloads "$2" "$3"' _ \
    "${library}" "${scratch}/list" "$1" 2>/dev/null
}
keep "${scratch}/keep" || fail 'the listed files must be kept'
[ "$(ls "${scratch}/keep")" = "${actual_digest}" ] || fail 'a kept file must be named by its digest'
if CURL_DOWN=1 keep "${scratch}/lost"; then fail 'a lost download must stop the keeping'; fi
[ -z "$(ls "${scratch}/lost")" ] || fail 'a lost download must keep nothing'

# Every listed digest is one that a test still uses, so a new pin cannot leave the old copy behind.
listed=0
while read -r digest listed_address; do
  case "${digest}" in '' | '#'*) continue ;; esac
  listed=$((listed + 1))
  [[ "${digest}" =~ ^[0-9a-f]{64}$ && "${listed_address}" == https://* ]] || fail "unreadable line in ${list}: ${digest}"
  users="$(grep -rlF -e "${digest}" "${root_dir}/scripts")"
  [ "$(wc -l <<<"${users}")" -gt 1 ] ||
    fail "no test uses ${listed_address} any more; update ${list}"
done <"${list}"
[ "${listed}" -gt 0 ] || fail "${list} lists nothing"

# Only main may write the copies: a pull request's own cache must never count.
save="$(grep -rl 'path: ~/.cache/platform-pinned-downloads' "${root_dir}/.github/workflows" |
  while IFS= read -r file; do yq -o=json '.' "${file}" | jq -r --arg file "${file##*/}" '.jobs | to_entries[] |
    .value as $job | $job.steps[]? | select(.with.path? == "~/.cache/platform-pinned-downloads") |
    select(.uses | startswith("actions/cache/restore@") | not) | "\($file) \($job.if // "")"'; done)"
[ "${save}" = "validate-main.yaml github.event_name == 'push' && github.ref == 'refs/heads/main'" ] ||
  fail "only the push to main may save the kept downloads, not: ${save}"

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

# Run a build that fails with message $1 until run $2. It must take $3 runs, end
# with status $4 and show the message.
docker_case() {
  docker_error="$1" docker_good_run="$2" status=0
  : >"${scratch}/calls"
  DOCKER_DOWNLOAD_RETRY_DELAY=0 docker_download build . >"${scratch}/stdout" 2>"${scratch}/stderr" || status=$?
  [ "$(wc -l <"${scratch}/calls")" -eq "$3" ] || fail "docker must run $3 time(s) for: $1"
  [ "${status}" -eq "$4" ] || fail "docker must end with status $4 for: $1"
  grep -qF -- "$1" "${scratch}/stderr" || fail "the log must show: $1"
}

status=0
docker_good_run=1
: >"${scratch}/calls"
[ "$(docker_download build . 2>"${scratch}/stderr")" = built ] || fail 'a good build must print its output'
[ ! -s "${scratch}/stderr" ] || fail 'a good build must print no error'
while IFS= read -r message; do
  docker_case "${message}" 3 3 0
done <<'LOST'
ERROR: failed to solve: failed to load cache key: invalid response status 503
unexpected status from GET request to https://x.invalid/v2/a: 502 Bad Gateway
unexpected HEAD status code https://x.invalid/v2/a: 503 Service Unavailable
received unexpected HTTP status: 500 Internal Server Error
error parsing HTTP 503 response body: invalid character
toomanyrequests: retry-after: 1ms
Get "https://x.invalid/v2/": EOF
short read: expected 9 bytes but got 0: unexpected EOF
net/http: TLS handshake timeout
net/http: request canceled (Client.Timeout exceeded while awaiting headers)
context deadline exceeded
dial tcp 10.0.0.2:443: i/o timeout
dial tcp 10.0.0.2:443: connect: connection refused
dial tcp 10.0.0.2:443: connect: connection timed out
read tcp 10.0.0.1:1->10.0.0.2:443: read: connection reset by peer
write tcp 10.0.0.1:1->10.0.0.2:443: write: broken pipe
use of closed network connection
http2: client connection lost
stream error: stream ID 1; INTERNAL_ERROR
http2: server sent GOAWAY and closed the connection
connect: network is unreachable
connect: no route to host
dial tcp: lookup x.invalid: no such host
lookup x.invalid on 10.0.0.3:53: server misbehaving
Temporary failure in name resolution
LOST
docker_case 'invalid response status 503' 9 3 17
while IFS= read -r message; do
  docker_case "${message}" 9 1 17
done <<'FINAL'
ERROR: failed to solve: digest mismatch for https://x.invalid/a: sha256:0 (expected: sha256:1) after status 503
unexpected commit digest sha256:0, expected sha256:1 after status 503
filesystem layer verification failed for digest sha256:0 after status 503
failed size validation: 1 != 2 after status 503
failed to solve: process "/bin/sh -c false" did not complete successfully: exit code: 1
invalid response status 404
Error response from daemon: manifest unknown
denied: requested access to the resource is denied
FINAL

# The last failure must show all of Docker's output, whether or not it was retried.
for message in 'invalid response status 503' 'exit code: 1'; do
  docker_error="step 1 of 2"$'\n'"ERROR: ${message}"$'\n'"Dockerfile:7" docker_good_run=9 status=0
  : >"${scratch}/calls"
  DOCKER_DOWNLOAD_RETRY_DELAY=0 docker_download build . >"${scratch}/stdout" 2>"${scratch}/stderr" || status=$?
  runs="$(wc -l <"${scratch}/calls" | tr -d ' ')"
  [ "$(tail -n 4 "${scratch}/stderr")" = "${docker_error}"$'\n'"FAIL: docker build ended with status 17 in run ${runs}" ] ||
    fail "the log must end with all output for: ${message}"
done

# Print every command in the shell files under $1 on one line, after its file name.
# The Coroot proof is left out: its workflow does not run when only the helper changes.
shell_commands() {
  find "$1" -type f \( -name '*.sh' -o -name '*.shlib' \) ! -name pinned-download.shlib \
    ! -name test-pinned-download-lib.sh ! -path '*/coroot-security-native/*' | sort | while IFS= read -r file; do
    awk -v file="${file#"$1"/}" '
      line == "" && /^[[:space:]]*#/ { next }
      { line = line $0 }
      /\\$/ { sub(/\\$/, " ", line); next }
      { print file ": " line; line = "" }
    ' "${file}"
  done
}

# Print the commands in the shell files under $1 that pull or build an image
# without the helper.
direct_images() {
  local option='([[:space:]]+-[^[:space:]]+([[:space:]]+[^-[:space:]][^[:space:]]*)?)*'
  shell_commands "$1" | grep -E "(^|[^_[:alnum:]])docker${option}([[:space:]]+(image|buildx|builder|compose)${option})?[[:space:]]+(pull|build)([[:space:];)]|\$)" || true
}
mkdir -p "${scratch}/images"
planted=0
while IFS= read -r command; do
  planted=$((planted + 1))
  printf '%s\n' "${command}" >"${scratch}/images/a.shlib"
  [ -n "$(direct_images "${scratch}/images")" ] || fail "the image scan misses: ${command}"
done <<'PLANTED'
docker pull "$image" >/dev/null
  docker  build --network none .
echo ${#a}; docker image pull x
if ! docker buildx build .; then
docker --context a pull x
docker --debug pull x
docker buildx --builder=b build .
docker buildx --builder b build .
docker compose -f a.yaml pull
(docker compose pull)
PLANTED
[ "${planted}" -eq 10 ] || fail 'the planted image commands were not read'
printf "docker %s\n  pull x\n" "\\" >"${scratch}/images/a.shlib"
[ -n "$(direct_images "${scratch}/images")" ] || fail "the image scan misses a command that spans lines"
printf '%s\n' "# Download the image \\" 'docker pull x' >"${scratch}/images/a.shlib"
[ -n "$(direct_images "${scratch}/images")" ] || fail 'the image scan misses a command after a comment'
printf '%s\n' '# docker pull x' 'docker_download pull x' 'docker run x' 'docker run --name a pull x' >"${scratch}/images/a.shlib"
[ -z "$(direct_images "${scratch}/images")" ] || fail 'the image scan must leave the helper alone'
unguarded="$(direct_images "${root_dir}/scripts/tests")"
[ -z "${unguarded}" ] || fail "use docker_download: ${unguarded}"

# Print the commands in the shell files under $1 that start or create a container
# and can download its image by themselves, without trying again. Tests download
# the image with docker_download first and say `--pull=never` here (#6065).
silent_pulls() {
  local option='([[:space:]]+-[^[:space:]]+([[:space:]]+[^-[:space:]][^[:space:]]*)?)*'
  shell_commands "$1" |
    grep -E "(: |[^_[:alnum:]'\"-])docker${option}([[:space:]]+container${option})?[[:space:]]+(run|create)([[:space:];)]|\$)" |
    grep -vE '[[:space:]](run|create)([[:space:]].*)?[[:space:]]--pull=never[[:space:]]' || true
}
planted=0
while IFS= read -r command; do
  planted=$((planted + 1))
  printf '%s\n' "${command}" >"${scratch}/images/a.shlib"
  [ -n "$(silent_pulls "${scratch}/images")" ] || fail "the container scan misses: ${command}"
done <<'PLANTED'
docker run --rm "$image"
container="$(docker create "$image")"
if ! docker  run "$image"; then
docker --context a run "$image"
docker container run "$image"
version() { docker run --pull missing "$image"; }
docker run --pull=always "$image"
PLANTED
[ "${planted}" -eq 7 ] || fail 'the planted container commands were not read'
printf "docker %s\n  run x\n" "\\" >"${scratch}/images/a.shlib"
[ -n "$(silent_pulls "${scratch}/images")" ] || fail 'the container scan misses a command that spans lines'
printf '%s\n' '# docker run x' 'docker run --pull=never x' 'docker run --rm --pull=never x' 'x="$(docker create --pull=never x)"' \
  "grep -qF 'docker create x' file" 'docker network create x' 'docker exec x run' >"${scratch}/images/a.shlib"
[ -z "$(silent_pulls "${scratch}/images")" ] || fail 'the container scan must leave these commands alone'
unguarded="$(silent_pulls "${root_dir}/scripts/tests")"
[ -z "${unguarded}" ] || fail "download the image with docker_download, then use --pull=never: ${unguarded}"
# The workflow that publishes the mail start-up image builds it outside the tests (#8845).
cp "${root_dir}/.github/workflows/publish-private-mail-bootstrap.yaml" "${scratch}/images/a.shlib"
unguarded="$(direct_images "${scratch}/images")"
[ -z "${unguarded}" ] || fail "use docker_download in publish-private-mail-bootstrap.yaml: ${unguarded}"

# Print the commands in the shell files under $1 that download from the internet
# without the helper: curl or wget with an https address, an HTTPS-only rule, or
# permission to follow redirects. Commands can span lines. Calls to a
# test's own local server have none of these.
direct_downloads() {
  find "$1" -type f \( -name '*.sh' -o -name '*.shlib' \) ! -name pinned-download.shlib \
    ! -name test-pinned-download-lib.sh | sort | while IFS= read -r file; do
    awk -v file="${file#"$1"/}" '
      line == "" && /^[[:space:]]*#/ { next }
      { line = line $0 }
      /\\$/ { sub(/\\$/, " ", line); next }
      { print file ": " line; line = "" }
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
printf '%s\n' "# Download the tool \\" 'curl -fsS https://x.invalid/a' >"${scratch}/planted/lines.sh"
[ -n "$(direct_downloads "${scratch}/planted")" ] || fail 'the scan misses a command after a comment'
printf '%s\n' '# curl https://x.invalid/a' 'curl -sS --max-time 5 "http://127.0.0.1:8080/a"' \
  'curl --proto "=http" http://127.0.0.1:8080/jmap' >"${scratch}/local/a.sh"
[ -z "$(direct_downloads "${scratch}/local")" ] || fail 'the scan must leave local calls alone'

# The excluded tests only quote a download that another check must refuse.
unguarded="$(direct_downloads "${root_dir}/scripts/tests" |
  grep -vE '^test-(github-broker-independence|setup-talosctl)\.sh: ' || true)"
[ -z "${unguarded}" ] || fail "download files with pinned_download: ${unguarded}"
printf 'PASS: downloads are retried for 50 seconds, and a lost one fails its test by address\n'
