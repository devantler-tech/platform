#!/usr/bin/env bash
set -euo pipefail

kubectl --kubeconfig "$KUBECONFIG" --context "$KUBE_CONTEXT" --namespace testkube \
  apply -f tests/testkube/workflows/talos-kubernetes-compatibility.yaml

results=$(bash tests/testkube/run-checked-workflow.sh platform-talos-kubernetes-compatibility)
report=$(find "$results" -name talos-kubernetes-compatibility.log -type f -print -quit)
test -s "$report"
grep -Fx 'PASS: Kubernetes version is compatible with the pinned Talos release' "$report"
