#!/usr/bin/env bash
set -euo pipefail

# Preserve both the verdict and the ledger diagnostic when the static checks fail.
status=0
go test ./scripts/validate-eks-ci-role-policy || status=1
go run ./scripts/validate-eks-ci-role-policy . || status=1
if ((status != 0)); then
  exit "$status"
fi

shellcheck scripts/tests/test-isolated-chart-namespace-rules.sh
timeout 10m bash scripts/tests/test-isolated-chart-namespace-rules.sh

shellcheck scripts/tests/test-production-authorization-rules.sh
bash scripts/tests/test-production-authorization-rules.sh

shellcheck scripts/tests/test-actual-budget-user-namespaces.sh
timeout 5m bash scripts/tests/test-actual-budget-user-namespaces.sh

timeout 10m ksail --config ksail.prod.yaml workload validate
