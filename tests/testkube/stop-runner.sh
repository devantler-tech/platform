#!/usr/bin/env bash
set -euo pipefail

if [[ -s "${KSAIL_CONFIG:-}" ]]; then
  ksail --config "$KSAIL_CONFIG" cluster delete --name platform-testkube --force --kubeconfig "$KUBECONFIG"
fi
