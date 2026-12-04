#!/usr/bin/env bash
set -euo pipefail

kubectl --kubeconfig "$KUBECONFIG" --context "$KUBE_CONTEXT" --namespace testkube \
  apply -f tests/testkube/workflows/talos.yaml

for attempt in 1 2 3; do
  results="$RUNNER_TEMP/testkube-results/platform-talos-configuration/$attempt"
  mkdir -p "$results"
  log="$results/console.log"
  if testkube run testworkflow platform-talos-configuration --watch --tag "git-sha=$GITHUB_SHA" \
    --config "revision=$GITHUB_SHA" --config "expectedRevision=$GITHUB_SHA" \
    --download-artifacts --download-dir "$results" 2>&1 | tee "$log"; then
    break
  fi
  if [[ "$attempt" == 3 ]] || ! grep -Fq 'cannot enqueue execution' "$log" ||
    ! grep -Fq 'HTTP status 500' "$log"; then
    exit 1
  fi
  sleep "$((attempt * 5))"
done
revision="$(find "$results" -name revision.txt -type f -print -quit)"
report="$(find "$results" -name talos-configuration.log -type f -print -quit)"
test -n "$revision"
test "$(cat "$revision")" = "$GITHUB_SHA"
test -n "$report"
for overlay in talos talos-local; do
  for role in control-planes workers; do
    grep -F "$overlay/$role: rendered + validated" "$report"
    grep -Fx "PASS: actual CI caller rejects invalid $overlay/$role patch" "$report"
  done
done
