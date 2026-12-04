#!/usr/bin/env bash
set -euo pipefail

{
  printf 'KUBECONFIG=%s/platform-testkube/kubeconfig\n' "$RUNNER_TEMP"
  printf 'KSAIL_CONFIG=%s/platform-testkube/ksail.yaml\n' "$RUNNER_TEMP"
} >> "$GITHUB_ENV"

bash .github/scripts/setup-ksail.sh
