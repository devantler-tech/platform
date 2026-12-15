#!/usr/bin/env bash

# Download a chart with the arguments of `helm pull`, trying three times: a
# release download can redirect to a storage address whose token has already
# expired, and a new request gets a new address. Only the download is retried.
# Attempts are HELM_PULL_RETRY_DELAY seconds apart (default 5).
helm_pull() {
  local attempt status=0
  for attempt in 1 2 3; do
    status=0
    helm pull "$@" || status=$?
    [ "$status" -ne 0 ] || return 0
    [ "$attempt" -eq 3 ] || sleep "${HELM_PULL_RETRY_DELAY:-5}"
  done
  printf 'FAIL: chart %s was not downloaded in 3 attempts\n' "${1:-}" >&2
  return "$status"
}
