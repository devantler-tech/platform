#!/usr/bin/env bash
set -euo pipefail

shellcheck scripts/tests/test-webapp-container-security.sh
bash scripts/tests/test-webapp-container-security.sh
shellcheck scripts/tests/test-hcloud-volume-priority.sh
bash scripts/tests/test-hcloud-volume-priority.sh
shellcheck scripts/tests/test-tetragon-agent-priority.sh
bash scripts/tests/test-tetragon-agent-priority.sh
shellcheck scripts/tests/test-auto-vpa-generating-policy-exclusion.sh
bash scripts/tests/test-auto-vpa-generating-policy-exclusion.sh
shellcheck scripts/tests/test-auto-vpa-generating-policy-ownership.sh
bash scripts/tests/test-auto-vpa-generating-policy-ownership.sh
shellcheck scripts/tests/test-arc-controller-availability.sh
bash scripts/tests/test-arc-controller-availability.sh
shellcheck scripts/tests/test-provider-drc-pod-seccomp.sh
bash scripts/tests/test-provider-drc-pod-seccomp.sh
shellcheck scripts/tests/test-label-baseline-workers.sh
bash scripts/tests/test-label-baseline-workers.sh
shellcheck scripts/tests/test-longhorn-migration-replica-exclusion.sh
bash scripts/tests/test-longhorn-migration-replica-exclusion.sh
shellcheck scripts/tests/test-hcloud-baseline-worker-affinity.sh
bash scripts/tests/test-hcloud-baseline-worker-affinity.sh
