#!/usr/bin/env bash
# Shared assertions for the tests that render Cilium's HelmRelease.

fail() {
  printf 'FAIL: %s\n' "$1" >&2
  exit 1
}

extract_cilium_release() {
  awk '
    function reset_document() {
      document = ""
      is_helm_release = 0
      is_cilium = 0
    }

    function emit_if_cilium() {
      if (!found && is_helm_release && is_cilium) {
        printf "%s", document
        found = 1
      }
      reset_document()
    }

    BEGIN { reset_document() }
    /^---[[:space:]]*$/ { emit_if_cilium(); next }
    {
      if (!found) {
        document = document $0 ORS
        if ($0 ~ /^kind:[[:space:]]*HelmRelease[[:space:]]*$/) {
          is_helm_release = 1
        }
        if ($0 ~ /^  name:[[:space:]]*cilium[[:space:]]*$/) {
          is_cilium = 1
        }
      }
    }
    END {
      if (!found) {
        emit_if_cilium()
      }
      if (!found) {
        exit 1
      }
    }
  '
}

require_text() {
  local haystack="$1"
  local needle="$2"
  local description="$3"

  grep -Fq -- "$needle" <<<"${haystack}" || fail "${description}"
}

reject_text() {
  local haystack="$1"
  local needle="$2"
  local description="$3"

  if grep -Fq -- "$needle" <<<"${haystack}"; then
    fail "${description}"
  fi
}

assert_cilium_extractor_drains_render() {
  local extractor_probe
  extractor_probe="$(
    {
      printf '%s\n' \
        'apiVersion: helm.toolkit.fluxcd.io/v2' \
        'kind: HelmRelease' \
        'metadata:' \
        '  name: cilium' \
        '---'
      for ((line = 0; line < 10000; line++)); do
        printf '# trailing render content %05d\n' "${line}"
      done
    } | extract_cilium_release
  )" || fail 'the Cilium release extractor must consume the complete render stream'
  require_text \
    "${extractor_probe}" \
    'kind: HelmRelease' \
    'the Cilium release extractor must return the matching document'
}

if [[ "${BASH_SOURCE[0]}" == "$0" ]]; then
  set -euo pipefail
  assert_cilium_extractor_drains_render
fi
