#!/usr/bin/env bash
set -euo pipefail

kubectl --kubeconfig "$KUBECONFIG" --context "$KUBE_CONTEXT" --namespace testkube \
  apply -f tests/testkube/workflows/talos.yaml

results=$(bash tests/testkube/run-checked-workflow.sh platform-talos-configuration)
report="$(find "$results" -name talos-configuration.log -type f -print -quit)"
test -n "$report"
for overlay in talos talos-local; do
  for role in control-planes workers; do
    grep -F "$overlay/$role: rendered + validated" "$report"
    grep -Fx "PASS: actual CI caller rejects invalid $overlay/$role patch" "$report"
  done
done
