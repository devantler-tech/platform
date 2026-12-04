#!/usr/bin/env bash
set -euo pipefail

kubectl --kubeconfig "$KUBECONFIG" --context "$KUBE_CONTEXT" --namespace testkube \
  apply -f tests/testkube/workflows/policy-placement.yaml

results=$(bash tests/testkube/run-checked-workflow.sh platform-policy-placement)
report=$(find "$results" -name policy-placement.log -type f -print -quit)
test -s "$report"
grep -Fx 'PASS: all placement and workload admission policy assertions completed' "$report"
