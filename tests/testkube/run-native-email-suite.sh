#!/usr/bin/env bash
set -euo pipefail

kubectl --kubeconfig "$KUBECONFIG" --context "$KUBE_CONTEXT" --namespace testkube \
  apply -f tests/testkube/workflows/native-email.yaml

results=$(bash tests/testkube/run-checked-workflow.sh platform-native-email)
report=$(find "$results" -name native-email.log -type f -print -quit)
test -s "$report"
grep -Fx 'PASS: all native email and gateway assertions completed' "$report"
