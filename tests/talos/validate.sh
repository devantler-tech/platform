#!/usr/bin/env bash
set -euo pipefail

shellcheck scripts/tests/test-talos-apparmor-lsm.sh scripts/tests/test-talos-apparmor-lsm-regressions.sh
bash scripts/tests/test-talos-apparmor-lsm-regressions.sh

shellcheck scripts/tests/test-talos-drain-budget.sh
bash scripts/tests/test-talos-drain-budget.sh

shellcheck scripts/register-talos-factory-schematic.sh scripts/tests/test-talos-factory-schematic-registration.sh
bash scripts/tests/test-talos-factory-schematic-registration.sh

shellcheck scripts/verify-talos-schematic-readback.sh scripts/tests/test-talos-schematic-readback.sh
bash scripts/tests/test-talos-schematic-readback.sh

shellcheck scripts/verify-kubelet-config-readback.sh scripts/tests/test-kubelet-config-readback.sh
bash scripts/tests/test-kubelet-config-readback.sh

shellcheck scripts/tests/test-talos-render-kernel-args.sh tests/talos/render-overlays.sh
bash scripts/tests/test-talos-render-kernel-args.sh

shellcheck scripts/render-talos-storage-pool-layout.sh scripts/preview-prod-talos-pool-layout.sh scripts/tests/test-talos-storage-pool-preview.sh
bash scripts/tests/test-talos-storage-pool-preview.sh

bash tests/talos/render-overlays.sh
