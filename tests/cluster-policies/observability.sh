#!/usr/bin/env bash
set -euo pipefail

shellcheck scripts/tests/test-audit-privileged-rbac.sh
bash scripts/tests/test-audit-privileged-rbac.sh
shellcheck scripts/tests/test-kyverno-umami-mutation-rbac.sh
bash scripts/tests/test-kyverno-umami-mutation-rbac.sh
shellcheck scripts/tests/test-kyverno-github-team-report-rbac.sh
bash scripts/tests/test-kyverno-github-team-report-rbac.sh
shellcheck scripts/tests/test-cilium-hubble-baseline-context.sh
bash scripts/tests/test-cilium-hubble-baseline-context.sh
shellcheck scripts/guard-coroot-baseline-context.sh scripts/tests/test-guard-coroot-baseline-context.sh
bash scripts/tests/test-guard-coroot-baseline-context.sh
shellcheck scripts/admit-coroot-baseline-context.sh scripts/tests/test-admit-coroot-baseline-context.sh
bash scripts/tests/test-admit-coroot-baseline-context.sh
