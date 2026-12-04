#!/usr/bin/env bash
set -euo pipefail

shellcheck scripts/tests/test-tenant-webapp-boundary.sh
bash scripts/tests/test-tenant-webapp-boundary.sh
# Reuse the same pinned native compiler build within this job.
shellcheck scripts/tests/test-arc-listener-admission.sh
bash scripts/tests/test-arc-listener-admission.sh
shellcheck scripts/tests/test-github-team-identity-admission.sh
bash scripts/tests/test-github-team-identity-admission.sh
shellcheck scripts/tests/test-restrict-tenant-secret-stores.sh
bash scripts/tests/test-restrict-tenant-secret-stores.sh
shellcheck scripts/tests/test-github-team-management-checks.sh
bash scripts/tests/test-github-team-management-checks.sh
shellcheck scripts/tests/test-tenant-controller-namespace-coverage.sh
bash scripts/tests/test-tenant-controller-namespace-coverage.sh
shellcheck scripts/tests/test-restrict-tenant-network-policies.sh
bash scripts/tests/test-restrict-tenant-network-policies.sh
shellcheck .github/scripts/fetch-cilium-deny-candidate.sh scripts/prove-cilium-default-deny.sh scripts/tests/test-fetch-cilium-deny-candidate.sh scripts/tests/test-prove-cilium-default-deny.sh
bash scripts/tests/test-fetch-cilium-deny-candidate.sh
bash scripts/tests/test-prove-cilium-default-deny.sh
shellcheck scripts/tests/test-add-default-deny-shape.sh
bash scripts/tests/test-add-default-deny-shape.sh
shellcheck scripts/tests/test-restrict-homepage-service-groups.sh
bash scripts/tests/test-restrict-homepage-service-groups.sh
shellcheck scripts/tests/test-tenant-route-hostname-boundary.sh
bash scripts/tests/test-tenant-route-hostname-boundary.sh
