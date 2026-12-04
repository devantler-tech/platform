#!/usr/bin/env bash
set -euo pipefail

shellcheck scripts/tests/test-add-baseline-context.sh
bash scripts/tests/test-add-baseline-context.sh
shellcheck scripts/tests/test-longhorn-registrar-prestop-policy.sh
bash scripts/tests/test-longhorn-registrar-prestop-policy.sh
shellcheck scripts/tests/test-csi-sidecar-baseline-context.sh
bash scripts/tests/test-csi-sidecar-baseline-context.sh
shellcheck scripts/tests/test-longhorn-csi-plugin-baseline-context.sh
bash scripts/tests/test-longhorn-csi-plugin-baseline-context.sh
shellcheck scripts/tests/test-longhorn-engine-image-baseline-context.sh
bash scripts/tests/test-longhorn-engine-image-baseline-context.sh
shellcheck scripts/tests/test-longhorn-elastic-eviction-guard.sh
bash scripts/tests/test-longhorn-elastic-eviction-guard.sh
shellcheck scripts/guard-longhorn-ui-baseline-context.sh scripts/tests/test-guard-longhorn-ui-baseline-context.sh scripts/tests/test-longhorn-ui-baseline-context.sh
bash scripts/tests/test-guard-longhorn-ui-baseline-context.sh
bash scripts/tests/test-longhorn-ui-baseline-context.sh
