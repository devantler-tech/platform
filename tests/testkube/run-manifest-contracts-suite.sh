#!/usr/bin/env bash
set -euo pipefail

kubectl --kubeconfig "$KUBECONFIG" --context "$KUBE_CONTEXT" --namespace testkube \
  apply -f tests/testkube/workflows/manifest-contracts.yaml

results=$(bash tests/testkube/run-checked-workflow.sh platform-manifest-contracts)
report=$(find "$results" -name manifest-contracts.log -type f -print -quit)
test -s "$report"
grep -Fx 'PASS: all manifest contracts and refusal controls completed' "$report"
