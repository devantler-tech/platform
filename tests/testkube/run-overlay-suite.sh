#!/usr/bin/env bash
set -euo pipefail

kubectl --kubeconfig "$KUBECONFIG" --context "$KUBE_CONTEXT" --namespace testkube \
  apply -f tests/testkube/workflows/manifest-overlays.yaml

results=$(bash tests/testkube/run-checked-workflow.sh platform-manifest-overlays)
report=$(find "$results" -name overlay-validation.log -type f -print -quit)
test -n "$report"
grep -Fx 'PASS: local workload overlay' "$report"
grep -Fx 'PASS: production workload overlay' "$report"
