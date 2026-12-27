#!/usr/bin/env bash
# Run one signing command, and run it again when a signing service was briefly away (#7710).
#
#   retry-signing.sh cosign sign --yes "${IMAGE}@${DIGEST}"
#
# Signing asks GitHub for an identity, Fulcio for a certificate, Rekor for a log
# entry and the registry to store the result. One short outage in any of them
# used to stop a whole deployment.
#
# Only a server error, a timeout or a lost connection is repeated. Everything
# else, such as a refused identity or a missing permission, fails at once.
# Repeating is safe: it signs the same digest again. This never decides whether a
# signature is good. The caller still verifies what the registry holds.
set -euo pipefail

if [[ "${1-}" != cosign || ! "${2-}" =~ ^(sign|attest)$ ]]; then
  echo "usage: retry-signing.sh cosign <sign|attest> [arguments]" >&2
  exit 2
fi

attempts=4
delay="${SIGNING_RETRY_DELAY_SECONDS:-5}"
transient='status(:| code:?)? ?5[0-9]{2}([^0-9]|$)|50[0234] (Internal Server Error|Bad Gateway|Service Unavailable|Gateway Time-?out)|i/o timeout|TLS handshake timeout|connection (reset|refused)|unexpected EOF|context deadline exceeded|Client\.Timeout exceeded'

errors="$(mktemp "${RUNNER_TEMP:-/tmp}/retry-signing.XXXXXX")"
trap 'rm -f -- "${errors}"' EXIT

for ((attempt = 1; ; attempt++)); do
  status=0
  "$@" 2>"${errors}" || status=$?
  cat "${errors}" >&2
  if ((status == 0)); then
    exit 0
  fi
  if ((attempt == attempts)) || ! grep -qE -- "${transient}" "${errors}"; then
    exit "${status}"
  fi
  echo "::warning::A signing service did not answer (attempt ${attempt} of ${attempts}). Trying again in ${delay} seconds."
  sleep "${delay}"
  delay=$((delay * 3))
done
