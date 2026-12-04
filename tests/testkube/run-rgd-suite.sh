#!/usr/bin/env bash
set -euo pipefail

kubectl --kubeconfig "$KUBECONFIG" --context "$KUBE_CONTEXT" --namespace testkube \
  apply -f tests/testkube/workflows/rgd-templates.yaml

results=$(bash tests/testkube/run-checked-workflow.sh platform-rgd-templates)
report=$(find "$results" -name rgd-templates.log -type f -print -quit)
test -n "$report"
grep -Fx 'PASS: committed RGD graphs and instances pass; graph, substitution, and workload regressions fail.' "$report"
