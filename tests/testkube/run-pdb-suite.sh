#!/usr/bin/env bash
set -euo pipefail

[[ "$BASE_SHA" =~ ^[a-f0-9]{40}$ ]]
kubectl --kubeconfig "$KUBECONFIG" --context "$KUBE_CONTEXT" --namespace testkube \
  apply -f tests/testkube/templates/verify-revision.yaml -f tests/testkube/workflows/pdb-selectors.yaml

results=$(bash tests/testkube/run-checked-workflow.sh platform-pdb-selectors --config "baseRevision=$BASE_SHA")
base=$(find "$results" -name base.txt -type f -print -quit)
report=$(find "$results" -name pdb-selectors.log -type f -print -quit)
test -n "$base"
test "$(cat "$base")" = "$BASE_SHA"
test -n "$report"
grep -E '^[1-9][0-9]* assertion\(s\), 0 failure\(s\)$' "$report"
grep -Fx 'PASS: PodDisruptionBudget selectors verified against the recorded base' "$report"
