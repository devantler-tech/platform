#!/usr/bin/env bash
set -euo pipefail

kubectl --kubeconfig "$KUBECONFIG" --context "$KUBE_CONTEXT" --namespace testkube \
  apply -f tests/testkube/workflows/repository-workflow-contracts.yaml

results=$(bash tests/testkube/run-checked-workflow.sh platform-repository-workflow-contracts)
report=$(find "$results" -name repository-workflow-contracts.log -type f -print -quit)
test -s "$report"
grep -Fx 'PASS: all repository workflow contract assertions completed' "$report"
