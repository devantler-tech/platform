#!/usr/bin/env bash
set -euo pipefail

kubectl --kubeconfig "$KUBECONFIG" --context "$KUBE_CONTEXT" --namespace testkube \
  apply -f tests/testkube/workflows/policy-services.yaml

results=$(bash tests/testkube/run-checked-workflow.sh platform-policy-services)
policy_report=$(find "$results" -name policy-services.log -type f -print -quit)
probe_report=$(find "$results" -name contract-probe-image.jsonl -type f -print -quit)
test -s "$policy_report"
test -s "$probe_report"
grep -Fx 'PASS: all service policy assertions completed' "$policy_report"
jq -es 'any(.[]; .Action == "pass" and .Test == "TestPublishedProbeImage")' "$probe_report"
