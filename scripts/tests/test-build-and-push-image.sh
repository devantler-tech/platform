#!/usr/bin/env bash
# Offline tests for the Buildx publishing retry and digest output (#9235).
set -euo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
scratch="$(mktemp -d "${TMPDIR:-/tmp}/test-build-and-push-image.XXXXXX")"
trap 'rm -rf "${scratch}"' EXIT
export PATH="${scratch}/bin:${PATH}" RUNNER_TEMP="${scratch}/runner temp"
export IMAGE=example.invalid/a IMAGE_TAG=tag GITHUB_SERVER_URL=https://github.example.invalid
export GITHUB_REPOSITORY=example/platform GITHUB_SHA=0123456789abcdef0123456789abcdef01234567
export GITHUB_OUTPUT="${scratch}/github output" BUILD_CONTEXT="${scratch}/build context"
export FAKE_EVENTS="${scratch}/events"
mkdir "${scratch}/bin" "${RUNNER_TEMP}" "${BUILD_CONTEXT}"

digest=sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef
old_digest=sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa
export FAILED_METADATA
FAILED_METADATA="{\"containerimage.digest\":\"${old_digest}\"}"
valid_metadata="{\"containerimage.digest\":\"${digest}\",\"containerimage.config.digest\":\"${old_digest}\"}"
extra_flags=(--file "${BUILD_CONTEXT}/Dockerfile" --target harness --build-arg 'GREETING=hello world')
printf '%s\n' "${extra_flags[@]}" >"${scratch}/expected-extra-flags"
printf '%s\n' --push --platform=linux/amd64 --provenance=mode=max --sbom=true \
  "--tag=${IMAGE}:${IMAGE_TAG}" \
  "--label=org.opencontainers.image.source=${GITHUB_SERVER_URL}/${GITHUB_REPOSITORY}" \
  "--label=org.opencontainers.image.revision=${GITHUB_SHA}" \
  "--label=org.opencontainers.image.version=${IMAGE_TAG}" \
  | sort >"${scratch}/expected-build-flags"

cat >"${scratch}/bin/docker" <<'SH'
#!/usr/bin/env bash
set -euo pipefail
printf 'build\n' >>"${FAKE_EVENTS}"
attempt="$(grep -c '^build$' "${FAKE_EVENTS}")"
build_flags="${FAKE_EVENTS}.${attempt}.build-flags"
extra_flags="${FAKE_EVENTS}.${attempt}.extra-flags"
: >"${build_flags}"
: >"${extra_flags}"
[[ $# -ge 3 && "$1" == buildx && "$2" == build && "${!#}" == "${BUILD_CONTEXT}" ]] || {
  printf 'Expected docker buildx build with context last, got %q\n' "$@" >&2
  exit 97
}
shift 2
metadata=''
while (( $# > 1 )); do
  case "$1" in
    --metadata-file)
      [[ -z "${metadata}" ]] || exit 97
      metadata="$2"
      shift 2
      ;;
    --label|--platform|--tag)
      printf '%s=%s\n' "$1" "$2" >>"${build_flags}"
      shift 2
      ;;
    --file|--target|--build-arg)
      printf '%s\n' "$1" "$2" >>"${extra_flags}"
      shift 2
      ;;
    --progress=plain)
      shift
      ;;
    *)
      printf '%s\n' "$1" >>"${build_flags}"
      shift
      ;;
  esac
done
[[ $# == 1 && -n "${metadata}" ]] || exit 97

printf '#1 building image\n'
if (( attempt <= FAILURES )); then
  printf '%s\n' "${FAILED_METADATA}" >"${metadata}"
  printf '%s\n' "${DOCKER_ERROR}" >&2
  exit 7
fi
if [[ -n "${SUCCESS_METADATA}" ]]; then
  printf '%s\n' "${SUCCESS_METADATA}" >"${metadata}"
fi
SH

cat >"${scratch}/bin/sleep" <<'SH'
#!/usr/bin/env bash
[[ $# == 1 && "$1" =~ ^[1-9][0-9]*$ ]] || exit 97
printf 'sleep\n' >>"${FAKE_EVENTS}"
SH
chmod +x "${scratch}/bin/docker" "${scratch}/bin/sleep"

check_attempts() {
  local runs="$1" attempt
  for (( attempt = 1; attempt <= runs; attempt++ )); do
    if (( attempt > 1 )); then
      printf 'sleep\n'
    fi
    printf 'build\n'
  done >"${scratch}/expected-events"
  diff -u "${scratch}/expected-events" "${FAKE_EVENTS}" || return 1
  for (( attempt = 1; attempt <= runs; attempt++ )); do
    diff -u "${scratch}/expected-build-flags" <(sort "${FAKE_EVENTS}.${attempt}.build-flags") || return 1
    diff -u "${scratch}/expected-extra-flags" "${FAKE_EVENTS}.${attempt}.extra-flags" || return 1
  done
}

failures=0
# expect <name> <failures before success> <error> <runs> <exit> <success metadata> [digest]
expect() {
  local name="$1" expected_status="$5" expected_digest="${7:-}" status=0
  : >"${FAKE_EVENTS}"
  printf 'existing=preserved\n' >"${GITHUB_OUTPUT}"
  cp "${GITHUB_OUTPUT}" "${scratch}/expected-output"
  if [[ -n "${expected_digest}" ]]; then
    printf 'digest=%s\n' "${expected_digest}" >>"${scratch}/expected-output"
  fi
  FAILURES="$2" DOCKER_ERROR="$3" SUCCESS_METADATA="$6" \
    bash "${root}/.github/scripts/build-and-push-image.sh" "${BUILD_CONTEXT}" "${extra_flags[@]}" \
    >"${scratch}/log" 2>&1 || status=$?
  if [[ "${status}" == "${expected_status}" ]] && check_attempts "$4" &&
    diff -u "${scratch}/expected-output" "${GITHUB_OUTPUT}" &&
    grep -qFx '#1 building image' "${scratch}/log" &&
    [[ "$(<"${scratch}/log")" == *"$3"* ]]; then
    echo "ok ${name}"
  else
    printf 'FAIL %s (exit %s, expected %s)\n' "${name}" "${status}" "${expected_status}" >&2
    cat "${scratch}/log" >&2
    failures=$((failures + 1))
  fi
}

push_error='ERROR: failed to build: failed to solve: failed to push example.invalid/a:tag:'
blob_unknown="${push_error} blob unknown to registry"
http_503="${push_error} unexpected status from PUT request to https://example.invalid/v2/a/blobs/uploads/id: 503 Service Unavailable"
disconnected="${push_error} read tcp 192.0.2.1:443: connection reset by peer"
denied="${push_error} denied: permission_denied: write_package"
build_error='ERROR: failed to build: failed to solve: process "/bin/sh -c echo failed to push example.invalid/a:tag: blob unknown to registry && exit 1" did not complete successfully: exit code: 1'
printf -v layer_errors '%s errors:\nunknown: blob unknown to registry - %s\nunknown: blob unknown to registry - %s' \
  "${push_error}" "${digest}" "${old_digest}"
printf -v mixed_errors '%s errors:\nunknown: blob unknown to registry - %s\ndenied: permission_denied: write_package' \
  "${push_error}" "${digest}"

expect 'a first-attempt push exports the image digest' 0 '' 1 0 "${valid_metadata}" "${digest}"
expect 'an unknown registry blob retries' 1 "${blob_unknown}" 2 0 "${valid_metadata}" "${digest}"
expect 'a registry 503 allows success on the last attempt' 2 "${http_503}" 3 0 "${valid_metadata}" "${digest}"
expect 'a lost push connection retries' 1 "${disconnected}" 2 0 "${valid_metadata}" "${digest}"
expect 'multiple unknown registry blobs retry' 1 "${layer_errors}" 2 0 "${valid_metadata}" "${digest}"
expect 'a permanent push denial fails immediately' 99 "${denied}" 1 7 ''
expect 'a denial in a list of layer errors fails immediately' 99 "${mixed_errors}" 1 7 ''
expect 'a build step quoting a transient push error fails immediately' 99 "${build_error}" 1 7 ''
expect 'a persistent outage returns the Docker exit status' 99 "${blob_unknown}" 3 7 ''
expect 'a failed attempt cannot supply the digest for a later attempt' 1 "${blob_unknown}" 2 1 ''
expect 'a fresh build without metadata fails' 0 '' 1 1 ''
expect 'malformed metadata fails' 0 '' 1 1 '{'
expect 'metadata with an invalid digest fails' 0 '' 1 1 '{"containerimage.digest":"sha256:123"}'

(( failures == 0 ))
