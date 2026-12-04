#!/usr/bin/env bash
set -euo pipefail

kubectl --kubeconfig "$KUBECONFIG" --context "$KUBE_CONTEXT" --namespace testkube \
  apply -f tests/testkube/workflows/manifest-naming.yaml

results=$(bash tests/testkube/run-checked-workflow.sh platform-manifest-naming)
report=$(find "$results" -name naming.log -type f -print -quit)
test -n "$report"
grep -Fx 'All manifest naming conventions satisfied.' "$report"
grep -F '"k8s/BadName.yaml" [kebab-case]:' "$report"
