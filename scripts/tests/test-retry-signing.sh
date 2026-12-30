#!/usr/bin/env bash
# Offline tests for .github/scripts/retry-signing.sh (#7710).
#
# cosign is replaced by a fake that fails a set number of times with a recorded
# message, so each case asserts how often it ran and what the caller got back.
set -euo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
retry="${root}/.github/scripts/retry-signing.sh"
action="${root}/.github/actions/deploy-prod/publish-platform-manifests/action.yml"
scratch="$(mktemp -d "${TMPDIR:-/tmp}/test-retry-signing.XXXXXX")"
trap 'rm -rf "${scratch}"' EXIT
mkdir "${scratch}/bin"
export CALLS="${scratch}/calls" PATH="${scratch}/bin:${PATH}" RUNNER_TEMP="${scratch}" SIGNING_RETRY_DELAY_SECONDS=0

cat >"${scratch}/bin/cosign" <<'SH'
#!/usr/bin/env bash
printf '%s\n' "$*" >>"${CALLS}"
if (($(wc -l <"${CALLS}") <= FAILURES)); then
  printf 'Error: %s\n' "${MESSAGE}" >&2
  exit 7
fi
echo signed
SH
chmod +x "${scratch}/bin/cosign"

failures=0
# expect <name> <failures before success> <message> <expected runs> <expected exit>
expect() {
  local name="$1" status=0 runs
  : >"${CALLS}"
  FAILURES="$2" MESSAGE="$3" "${retry}" cosign sign --yes --recursive "example.invalid/a@sha256:1" >"${scratch}/out" 2>"${scratch}/err" || status=$?
  runs="$(wc -l <"${CALLS}" | tr -d ' ')"
  if [[ "${runs}" == "$4" && "${status}" == "$5" && "$(sort -u "${CALLS}")" == "sign --yes --recursive example.invalid/a@sha256:1" ]] &&
    { [[ "$2" == 0 ]] || grep -qF -- "$3" "${scratch}/err"; }; then
    echo "ok ${name}"
  else
    echo "FAIL ${name}: ran ${runs} times and exited ${status}, expected $4 and $5"
    failures=$((failures + 1))
  fi
}

# The message that stopped a deployment on 27 December 2026.
gateway='signing digest: getting keypair and token: retrieving ID token: reading ID token: fetching ambient OIDC credentials: identity token request to provider github-actions failed with status 504 Gateway Timeout: "upstream request timeout"'

expect "a signature that works runs once" 0 "" 1 0
expect "a short outage is repeated" 1 "${gateway}" 2 0
expect "the last attempt can still succeed" 3 "${gateway}" 4 0
expect "a long outage fails with cosign's own exit code" 99 "${gateway}" 4 7
expect "the transparency log answers 502" 1 'error during POST https://rekor.sigstore.dev/api/v1/log/entries: 502 Bad Gateway' 2 0
expect "the registry answers 503" 1 'PUT https://ghcr.io/v2/a/manifests/b: unexpected status code 503 Service Unavailable' 2 0
expect "a request runs out of time" 1 'Post "https://fulcio.sigstore.dev/api/v2/signingCert": context deadline exceeded' 2 0
expect "a connection is lost" 1 'read tcp 10.0.0.1:443: connection reset by peer' 2 0
expect "a refused identity fails at once" 99 'error getting signer: 401 Unauthorized: There was an error processing the identity token' 1 7
expect "a missing permission fails at once" 99 'PUT https://ghcr.io/v2/a/manifests/b: DENIED: permission_denied: write_package' 1 7
expect "a refused request fails at once" 99 'identity token request to provider github-actions failed with status 403 Forbidden' 1 7
expect "digits in a digest are no server error" 99 'MANIFEST_UNKNOWN: sha256:5035045005020000 status 404' 1 7

for arguments in "" "cosign" "cosign verify a" "docker push a"; do
  : >"${CALLS}"
  status=0
  # shellcheck disable=SC2086 # Each case is a list of arguments.
  FAILURES=0 MESSAGE="" "${retry}" ${arguments} >/dev/null 2>&1 || status=$?
  if [[ "${status}" == 2 && ! -s "${CALLS}" ]]; then
    echo "ok only signing commands are accepted: '${arguments}'"
  else
    echo "FAIL '${arguments}' exited ${status}, expected 2 and no run"
    failures=$((failures + 1))
  fi
done

# Run the deployment's own step through one outage, with the reviewed digest.
yq -r '.runs.steps[] | select(.id == "cosign_sign").run' "${action}" >"${scratch}/step.sh"
: >"${CALLS}"
status=0
(cd "${root}" && FAILURES=1 MESSAGE="${gateway}" SUBJECT_NAME=example.invalid/m STAGING_DIGEST=sha256:2 bash "${scratch}/step.sh") >/dev/null 2>&1 || status=$?
if [[ "${status}" == 0 && "$(wc -l <"${CALLS}" | tr -d ' ')" == 2 && "$(sort -u "${CALLS}")" == "sign --yes --recursive example.invalid/m@sha256:2" ]]; then
  echo "ok the deployment survives a short outage while signing"
else
  echo "FAIL the deployment's signing step exited ${status} after $(wc -l <"${CALLS}" | tr -d ' ') runs"
  failures=$((failures + 1))
fi

((failures == 0)) || {
  echo "${failures} checks failed" >&2
  exit 1
}
