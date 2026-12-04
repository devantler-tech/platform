#!/usr/bin/env bash
set -euo pipefail

kubectl --kubeconfig "$KUBECONFIG" --context "$KUBE_CONTEXT" --namespace testkube \
  apply -f tests/testkube/workflows/policy-observability.yaml

results=$(bash tests/testkube/run-checked-workflow.sh platform-policy-observability)
report=$(find "$results" -name policy-observability.log -type f -print -quit)
test -s "$report"
grep -Fx 'PASS: all observability and controller policy assertions completed' "$report"
