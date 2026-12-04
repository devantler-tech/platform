#!/usr/bin/env bash
set -euo pipefail

case "$GITHUB_EVENT_NAME" in
  pull_request | merge_group) base=$HELM_BASE_SHA ;;
  workflow_dispatch) base=$(git rev-parse --verify "${GITHUB_SHA}^1") ;;
  *) echo 'No Helm chart baseline is defined for this event' >&2; exit 2 ;;
esac
[[ "$base" =~ ^[0-9a-f]{40}$ ]]

kubectl --kubeconfig "$KUBECONFIG" --context "$KUBE_CONTEXT" --namespace testkube \
  apply -f tests/testkube/workflows/helm-postrender.yaml

results=$(bash tests/testkube/run-checked-workflow.sh platform-helm-postrender --config "baseRevision=$base")
recorded_base=$(find "$results" -name base.txt -type f -print -quit)
report=$(find "$results" -name helm-postrender.log -type f -print -quit)
test -s "$recorded_base"
test "$(cat "$recorded_base")" = "$base"
test -s "$report"
grep -Fx 'PASS: Helm post-renderer fixtures, Whoami chart, and changed releases verified' "$report"
