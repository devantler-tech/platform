#!/usr/bin/env bash
set -euo pipefail

kubectl --kubeconfig "$KUBECONFIG" --context "$KUBE_CONTEXT" --namespace testkube \
  apply -f tests/testkube/workflows/authorization-contracts.yaml

results=$(bash tests/testkube/run-checked-workflow.sh platform-authorization-contracts)
report=$(find "$results" -name authorization-contracts.log -type f -print -quit)
test -s "$report"
grep -Fx 'PASS: all authorization contracts and refusal controls completed' "$report"
