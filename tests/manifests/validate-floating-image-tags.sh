#!/usr/bin/env bash
set -euo pipefail

shellcheck scripts/guard-floating-image-tags.sh scripts/tests/test-guard-floating-image-tags.sh
bash scripts/guard-floating-image-tags.sh k8s
bash scripts/tests/test-guard-floating-image-tags.sh
