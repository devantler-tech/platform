#!/usr/bin/env bash
set -euo pipefail

kubectl --kubeconfig "$KUBECONFIG" --context "$KUBE_CONTEXT" --namespace testkube \
  apply -f tests/testkube/workflows/policy-storage.yaml

results=$(bash tests/testkube/run-checked-workflow.sh platform-policy-storage)
report=$(find "$results" -name policy-storage.log -type f -print -quit)
test -n "$report"
grep -Fx 'PASS: all storage policy assertions completed' "$report"
