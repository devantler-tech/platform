#!/usr/bin/env bash
set -euo pipefail

root=$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)
context=$1
[[ "$context" == kind-webapp-* && -s "${KUBECONFIG:-}" ]]
test "$(kubectl --kubeconfig "$KUBECONFIG" config current-context)" = "$context"
test "$(git -C "$root" rev-parse --verify HEAD)" = "$GITHUB_SHA"

results="$RUNNER_TEMP/testkube-results/webapp-e2e"
mkdir -p "$results"
helm upgrade --install testkube \
  oci://us-east1-docker.pkg.dev/testkube-cloud-372110/testkube/testkube@sha256:f514a88d4bdc157871912e36df300f080cd4587175d51382f111f6973acb7e7d \
  --kubeconfig "$KUBECONFIG" --kube-context "$context" \
  --namespace testkube --create-namespace --wait --timeout 5m \
  --values "$root/tests/testkube/runner-values.yaml" 2>&1 | tee "$results/runner.log"
kubectl --kubeconfig "$KUBECONFIG" --context "$context" --namespace testkube \
  apply -f "$root/tests/testkube/workflows/webapp-e2e.yaml"
testkube run testworkflow platform-webapp-e2e --namespace testkube --watch --tag "git-sha=$GITHUB_SHA" \
  --config "revision=$GITHUB_SHA" --config "expectedRevision=$GITHUB_SHA" \
  --download-artifacts --download-dir "$results" 2>&1 | tee "$results/console.log"

revision=$(find "$results" -name revision.txt -type f -print -quit)
report=$(find "$results" -name webapp-http.log -type f -print -quit)
test -n "$revision"
test "$(cat "$revision")" = "$GITHUB_SHA"
test -n "$report"
grep -Fxq 'PASS: the deployed WebApp answers through its Service' "$report"
grep -Fxq 'PASS: /company/ renders the fixture disclosure' "$report"
grep -Fxq 'PASS: /da/company/ renders the fixture disclosure' "$report"
grep -Fxq 'PASS: the private path is unavailable through the public WebApp Service' "$report"
