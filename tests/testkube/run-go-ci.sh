#!/usr/bin/env bash
set -euo pipefail

kubectl --kubeconfig "$KUBECONFIG" --context "$KUBE_CONTEXT" --namespace testkube \
  apply -f tests/testkube/workflows/go-regressions.yaml

results="$RUNNER_TEMP/testkube-results/platform-go-regressions"
mkdir -p "$results"
testkube run testworkflow platform-go-regressions --watch --tag "git-sha=$GITHUB_SHA" \
  --config "revision=$GITHUB_SHA" --config "expectedRevision=$GITHUB_SHA" \
  --config "stagedPackages=${TESTKUBE_STAGED_GO_PACKAGES:-false}" \
  --download-artifacts --download-dir "$results" | tee "$results/console.log"
revision="$(find "$results" -name revision.txt -type f -print -quit)"
report="$(find "$results" -name go.jsonl -type f -print -quit)"
test -n "$revision"
test "$(cat "$revision")" = "$GITHUB_SHA"
jq -se '
  any(.[]; .Action == "pass" and .Package != null and .Test == null) and
  any(.[]; .Action == "pass" and .Test == "TestPinnedImageProbe" and
    .Package == "github.com/devantler-tech/platform/scripts/prove-longhorn-ui-readonly") and
  all(.[]; .Action != "fail")
' "$report"
