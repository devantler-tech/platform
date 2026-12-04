#!/usr/bin/env bash
set -euo pipefail

case "$GITHUB_EVENT_NAME" in
  pull_request)
    git check-ref-format "refs/heads/$PR_BASE_REF"
    git fetch --no-tags --quiet --depth=1 origin "+refs/heads/$PR_BASE_REF:refs/remotes/origin/$PR_BASE_REF"
    base=$(git rev-parse --verify "refs/remotes/origin/$PR_BASE_REF^{commit}")
    ;;
  merge_group)
    base=$MERGE_GROUP_BASE_SHA
    ;;
  workflow_dispatch)
    base=$(git rev-parse --verify "${GITHUB_SHA}^1")
    ;;
  *)
    echo 'No Tenant API baseline is defined for this event' >&2
    exit 2
    ;;
esac
[[ "$base" =~ ^[a-f0-9]{40}$ ]]

kubectl --kubeconfig "$KUBECONFIG" --context "$KUBE_CONTEXT" --namespace testkube \
  apply -f tests/testkube/workflows/webapp-compiler.yaml

results=$(bash tests/testkube/run-checked-workflow.sh platform-webapp-compiler --config "baseRevision=$base")
recorded_base=$(find "$results" -name base.txt -type f -print -quit)
report=$(find "$results" -name webapp-compiler.log -type f -print -quit)
test -n "$recorded_base"
test "$(cat "$recorded_base")" = "$base"
test -s "$report"
grep -Fx 'PASS: WebApp inputs, compiler controls, and compiled workload findings verified' "$report"
