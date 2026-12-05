#!/usr/bin/env bash
set -euo pipefail

kubectl --kubeconfig "$KUBECONFIG" --context "$KUBE_CONTEXT" --namespace testkube \
  apply -f tests/testkube/workflows/native-storage.yaml

results=$(bash tests/testkube/run-checked-workflow.sh platform-native-storage)
report=$(find "$results" -name native-storage.log -type f -print -quit)
test -s "$report"
grep -Fx 'PASS: all native storage and snapshot assertions completed' "$report"
