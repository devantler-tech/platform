#!/usr/bin/env bash
set -euo pipefail

workflow=$1
shift
for attempt in 1 2 3; do
  results="$RUNNER_TEMP/testkube-results/$workflow/$attempt"
  mkdir -p "$results"
  log="$results/console.log"
  if testkube run testworkflow "$workflow" --watch --tag "git-sha=$GITHUB_SHA" \
    --config "revision=$GITHUB_SHA" --config "expectedRevision=$GITHUB_SHA" \
    "$@" --download-artifacts --download-dir "$results" 2>&1 | tee "$log" >&2; then
    revision=$(find "$results" -name revision.txt -type f -print -quit)
    test -n "$revision"
    test "$(cat "$revision")" = "$GITHUB_SHA"
    printf '%s\n' "$results"
    exit 0
  fi

  # Testkube can report ready before its queue can accept executions.
  if [[ "$attempt" == 3 ]] || ! grep -Fq 'cannot enqueue execution' "$log" ||
    ! grep -Fq 'HTTP status 500' "$log"; then
    exit 1
  fi
  sleep "$((attempt * 5))"
done
