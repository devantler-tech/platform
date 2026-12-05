#!/usr/bin/env bash
set -euo pipefail

[[ -s "${KUBECONFIG:-}" ]] || exit 0
results="$RUNNER_TEMP/testkube-results"
mkdir -p "$results"
cluster=(kubectl --kubeconfig "$KUBECONFIG" --context "$KUBE_CONTEXT" --namespace testkube)
"${cluster[@]}" get deployments,statefulsets,pods,jobs,persistentvolumeclaims,events -o wide |
  tee "$results/runner-status.txt"
# Counts identify the part of the controller that refused the execution without
# exposing arbitrary server messages or connection strings in public artifacts.
"${cluster[@]}" logs deployment/testkube-api-server --tail=250 |
  awk '
    /cannot enqueue execution|registering next exec sequence number/ { rejected++ }
    /SQLSTATE|failed to connect|relation .* does not exist/ { database++ }
    /nats:|NATS.*error/ { queue++ }
    /definition.invalid|Cannot process the workflow specification/ { definition++ }
    END { printf "enqueue=%d database=%d queue=%d definition=%d\n", rejected, database, queue, definition }
  ' | tee "$results/scheduling-summary.txt"
