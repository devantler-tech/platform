#!/usr/bin/env bash
set -euo pipefail

kubectl --kubeconfig "$KUBECONFIG" --context "$KUBE_CONTEXT" --namespace testkube \
  apply -f tests/testkube/workflows/go-regressions.yaml

results="$RUNNER_TEMP/testkube-results/platform-go-race-coverage"
mkdir -p "$results"
testkube run testworkflow platform-go-regressions --watch --tag "git-sha=$GITHUB_SHA" \
  --config "revision=$GITHUB_SHA" --config "expectedRevision=$GITHUB_SHA" \
  --config "stagedPackages=${TESTKUBE_STAGED_GO_PACKAGES:-false}" \
  --config "mode=race-coverage" --download-artifacts --download-dir "$results" |
  tee "$results/console.log"
revision="$(find "$results" -name revision.txt -type f -print -quit)"
profile="$(find "$results" -name coverage.txt -type f -print -quit)"
cobertura="$(find "$results" -name coverage.cobertura.xml -type f -print -quit)"
summary="$(find "$results" -name coverage-summary.txt -type f -print -quit)"
report="$(find "$results" -name go.jsonl -type f -print -quit)"
test -n "$revision"
test "$(cat "$revision")" = "$GITHUB_SHA"
test -s "$profile"
test "$(head -n 1 "$profile")" = 'mode: atomic'
test -s "$cobertura"
grep -Fq '<coverage ' "$cobertura"
grep -Eq '^total:[[:space:]]+\(statements\)[[:space:]]+[1-9][0-9]*(\.[0-9]+)?%$' "$summary"
jq -se 'any(.[]; .Action == "pass" and .Package != null and .Test == null) and
  all(.[]; .Action != "fail")' "$report"
if [[ -n "${GITHUB_OUTPUT:-}" ]]; then
  printf 'coverage-file=%s\n' "$cobertura" >>"$GITHUB_OUTPUT"
fi
