#!/usr/bin/env bash
set -euo pipefail

kubectl --kubeconfig "$KUBECONFIG" --context "$KUBE_CONTEXT" --namespace testkube \
  apply -f tests/testkube/workflows/repository-supply-chain-contracts.yaml

results=$(bash tests/testkube/run-checked-workflow.sh platform-repository-supply-chain-contracts)
report=$(find "$results" -name repository-supply-chain-contracts.log -type f -print -quit)
test -s "$report"
grep -Fx 'PASS: all repository supply-chain contract assertions completed' "$report"
