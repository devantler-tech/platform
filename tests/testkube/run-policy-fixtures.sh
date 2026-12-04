#!/usr/bin/env bash
set -euo pipefail

kubectl --kubeconfig "$KUBECONFIG" --context "$KUBE_CONTEXT" --namespace testkube \
  apply -f tests/testkube/workflows/policy-fixtures.yaml

results=$(bash tests/testkube/run-checked-workflow.sh platform-policy-fixtures)
report=$(find "$results" -name policy-fixtures.log -type f -print -quit)
test -n "$report"
grep -E '^Test Summary: [1-9][0-9]* tests passed and 0 tests failed' "$report"
grep -E '^All [1-9][0-9]* kyverno test files evaluate every rule they name\.$' "$report"
