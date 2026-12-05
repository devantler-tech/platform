#!/usr/bin/env bash
set -euo pipefail

shellcheck scripts/tests/test-policy-ci-job.sh
bash scripts/tests/test-policy-ci-job.sh

shellcheck scripts/tests/test-webapp-compiler.sh scripts/tests/test-webapp-compiler-wiring.sh
bash scripts/tests/test-webapp-compiler-wiring.sh

go test ./scripts/validate-merge-group-heal
go run ./scripts/validate-merge-group-heal .github/workflows/ci.yaml
go run ./scripts/validate-merge-group-heal --deploy-only .github/workflows/cd.yaml
shellcheck scripts/verify-prod-recovery-source.sh scripts/tests/test-prod-recovery-source.sh scripts/tests/test-prod-recovery-source-wiring.sh
bash scripts/tests/test-prod-recovery-source.sh
bash scripts/tests/test-prod-recovery-source-wiring.sh
shellcheck scripts/merge-group-evicted.sh scripts/tests/test-merge-group-evicted.sh
bash scripts/tests/test-merge-group-evicted.sh
shellcheck scripts/check-flux-orphaned-objects.sh scripts/tests/test-check-flux-orphaned-objects.sh
bash scripts/tests/test-check-flux-orphaned-objects.sh

shellcheck scripts/guard-deploy-waits-for-merge-group-validators.sh scripts/tests/test-guard-deploy-waits-for-merge-group-validators.sh
bash scripts/guard-deploy-waits-for-merge-group-validators.sh .github/workflows/ci.yaml
bash scripts/tests/test-guard-deploy-waits-for-merge-group-validators.sh

shellcheck scripts/required-merge-workflows.sh scripts/tests/test-required-merge-workflows.sh
bash scripts/tests/test-required-merge-workflows.sh
