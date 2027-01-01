#!/usr/bin/env bash
# Publish a build under its immutable release tag, with a bounded retry for
# registry upload failures. The caller still verifies and signs the result.
set -euo pipefail

context="${1:?provide the build context}"
shift
reference="${IMAGE:?}:${IMAGE_TAG:?}"
source="${GITHUB_SERVER_URL:?}/${GITHUB_REPOSITORY:?}"
revision="${GITHUB_SHA:?}"
output="${GITHUB_OUTPUT:?}"
scratch="$(mktemp -d "${RUNNER_TEMP:-/tmp}/image-push.XXXXXX")"
log="${scratch}/build.log"
metadata="${scratch}/metadata.json"
trap 'rm -f -- "${log}" "${metadata}"; rmdir -- "${scratch}"' EXIT

retryable_push() {
  # Buildx can print a list of failed layers under its final error. Consider
  # only that error for this tag, and require every listed reason to be retryable.
  awk -v ref="${reference}" '
    function temporary(line) {
      if (tolower(line) ~ /unauthori[sz]ed|denied|forbidden|insufficient_scope|authentication required/) return 0
      return line ~ /blob unknown to registry|status( code)?[: ]+5[0-9][0-9]([^0-9]|$)|50[0234] (Internal Server Error|Bad Gateway|Service Unavailable|Gateway Time-?out)|i\/o timeout|TLS handshake timeout|connection (reset|refused)|unexpected EOF|context deadline exceeded|Client\.Timeout exceeded/
    }
    /^ERROR: failed to (build|solve): / {
      prefix = "failed to push " ref ": "
      summary = $0
      sub(/^ERROR: failed to (build|solve): /, "", summary)
      sub(/^failed to solve: /, "", summary)
      reason = index(summary, prefix) == 1 ? substr(summary, length(prefix) + 1) : ""
      listed = reason == "errors:"
      good = temporary(reason)
      bad = 0
      next
    }
    listed && NF {
      if (temporary($0)) good = 1
      else bad = 1
    }
    END { exit !(good && !bad) }
  ' "${log}"
}

for attempt in 1 2 3; do
  rm -f -- "${metadata}"
  if docker buildx build --progress=plain --platform linux/amd64 --push \
    --tag "${reference}" --provenance=mode=max --sbom=true \
    --label "org.opencontainers.image.source=${source}" \
    --label "org.opencontainers.image.revision=${revision}" \
    --label "org.opencontainers.image.version=${IMAGE_TAG}" \
    --metadata-file "${metadata}" "$@" "${context}" 2>&1 | tee "${log}"; then
    if ! digest="$(jq -ers 'select(length == 1) | .[0]["containerimage.digest"] | strings | select(test("^sha256:[0-9a-f]{64}$"))' "${metadata}")"; then
      echo 'Buildx succeeded without a valid image digest' >&2
      exit 1
    fi
    printf 'digest=%s\n' "${digest}" >>"${output}"
    exit 0
  else
    statuses=("${PIPESTATUS[@]}")
  fi
  if ((statuses[1] != 0)); then
    exit "${statuses[1]}"
  fi
  if ((attempt == 3)) || ! retryable_push; then
    exit "${statuses[0]}"
  fi
  delay=$((attempt * 5))
  echo "::warning::Image upload failed temporarily on attempt ${attempt} of 3. Retrying in ${delay} seconds."
  sleep "${delay}"
done
