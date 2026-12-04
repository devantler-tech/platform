#!/usr/bin/env bash
set -euo pipefail

shellcheck scripts/scan-rgd-templates.sh scripts/tests/test-rgd-template-static-scan.sh
bash scripts/tests/test-rgd-template-static-scan.sh
