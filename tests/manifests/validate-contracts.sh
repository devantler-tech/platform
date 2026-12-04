#!/usr/bin/env bash
set -euo pipefail

shellcheck scripts/tests/test-coroot-application-health-reconciler.sh
bash scripts/tests/test-coroot-application-health-reconciler.sh

shellcheck scripts/tests/test-ksail-operator-startup-order.sh
bash scripts/tests/test-ksail-operator-startup-order.sh

shellcheck scripts/tests/test-openbao-standby-canary.sh scripts/tests/test-openbao-strategy-transition.sh
bash scripts/tests/test-openbao-standby-canary.sh

bash scripts/tests/test-crossplane-egress-policy.sh

shellcheck scripts/tests/test-kyverno-auth-reviews.sh
bash scripts/tests/test-kyverno-auth-reviews.sh

bash scripts/guard-kubescape-scan-scope.sh
bash scripts/tests/test-guard-kubescape-scan-scope.sh
