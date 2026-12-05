#!/usr/bin/env bash
set -euo pipefail

kubectl --kubeconfig "$KUBECONFIG" --context "$KUBE_CONTEXT" --namespace testkube \
  apply -f tests/testkube/templates/verify-revision.yaml -f tests/testkube/workflows/floating-image-tags.yaml

results=$(bash tests/testkube/run-checked-workflow.sh platform-floating-image-tags)
report=$(find "$results" -name floating-image-tags.log -type f -print -quit)
test -n "$report"
grep -E '^all [1-9][0-9]* assertion\(s\) passed$' "$report"
