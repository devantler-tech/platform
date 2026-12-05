#!/usr/bin/env bash
set -euo pipefail

kubectl --kubeconfig "$KUBECONFIG" --context "$KUBE_CONTEXT" --namespace testkube \
  apply -f tests/testkube/workflows/

for attempt in 1 2 3; do
  results="$RUNNER_TEMP/testkube-results/rejected/$attempt"
  mkdir -p "$results"
  log="$results/console.log"
  if testkube run testworkflow platform-smtp-regressions --watch --tag "git-sha=$GITHUB_SHA" \
    --config "revision=$GITHUB_SHA" --config "expectedRevision=0000000000000000000000000000000000000000" \
    --download-artifacts --download-dir "$results" >"$log" 2>&1; then
    cat "$log"
    echo "::error::Testkube accepted the wrong revision"
    exit 1
  fi
  cat "$log"
  if grep -Fq 'Testkube checked out a different Platform revision than requested' "$log"; then
    break
  fi
  # The API can become ready before the execution queue accepts jobs.
  if [[ "$attempt" == 3 ]] || ! grep -Fq 'cannot enqueue execution' "$log" ||
    ! grep -Fq 'HTTP status 500' "$log"; then
    exit 1
  fi
  sleep "$((attempt * 5))"
done

results="$RUNNER_TEMP/testkube-results/accepted"
mkdir -p "$results"
testkube run testworkflow platform-smtp-regressions --watch --tag "git-sha=$GITHUB_SHA" \
  --config "revision=$GITHUB_SHA" --config "expectedRevision=$GITHUB_SHA" \
  --download-artifacts --download-dir "$results" | tee "$results/console.log"
revision="$(find "$results" -name revision.txt -type f -print -quit)"
report="$(find "$results" -name smtp.jsonl -type f -print -quit)"
test -n "$revision"
test -n "$report"
test "$(cat "$revision")" = "$GITHUB_SHA"
jq -se 'any(.[]; .Action == "pass" and .Package == "github.com/emersion/go-smtp" and (.Test | not))' "$report"

for suite in platform-go-module-guards platform-go-regressions; do
  results="$RUNNER_TEMP/testkube-results/$suite"
  mkdir -p "$results"
  testkube run testworkflow "$suite" --watch --tag "git-sha=$GITHUB_SHA" \
    --config "revision=$GITHUB_SHA" --config "expectedRevision=$GITHUB_SHA" \
    --download-artifacts --download-dir "$results" | tee "$results/console.log"
  revision="$(find "$results" -name revision.txt -type f -print -quit)"
  test -n "$revision"
  test "$(cat "$revision")" = "$GITHUB_SHA"
done
module_log="$(find "$RUNNER_TEMP/testkube-results/platform-go-module-guards" -name module-guards.log -type f -print -quit)"
test -n "$module_log"
grep -E '^CHECKED [0-9]+ tidy Go modules$' "$module_log"
grep -F 'PASS: root pin/replacement, exact upstream identity' "$module_log"
go_report="$(find "$RUNNER_TEMP/testkube-results/platform-go-regressions" -name go.jsonl -type f -print -quit)"
test -n "$go_report"
jq -Rne 'any(inputs; (try fromjson catch null) |
  .Action == "pass" and .Test == "TestPinnedImageProbe" and
  .Package == "github.com/devantler-tech/platform/scripts/prove-longhorn-ui-readonly")' "$go_report"
