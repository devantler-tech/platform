#!/usr/bin/env bash
set -euo pipefail

kubectl --kubeconfig "$KUBECONFIG" --context "$KUBE_CONTEXT" --namespace testkube \
  apply -f tests/testkube/workflows/policy-tenant.yaml

results=$(bash tests/testkube/run-checked-workflow.sh platform-policy-tenant)
report=$(find "$results" -name policy-tenant.log -type f -print -quit)
test -s "$report"
grep -Fx 'PASS: all tenant admission and isolation policy assertions completed' "$report"
