#!/usr/bin/env bash
set -euo pipefail

# -x: the inventory script now sources scripts/registry-auth-lib.sh, and without it
# SC1091 is reported and the run exits 1 on a script that is otherwise clean.
shellcheck -x scripts/inventory-first-party-image-signatures.sh
shellcheck scripts/tests/test-inventory-first-party-image-signatures.sh
bash scripts/tests/test-inventory-first-party-image-signatures.sh
# The credential lookup the probe uses to tell "unreadable" from "unsigned" apart. Pure
# file parsing against fixtures — no registry and no credential of ours is involved.
shellcheck -x scripts/registry-auth-lib.sh
shellcheck -x scripts/tests/test-registry-auth-lib.sh
bash scripts/tests/test-registry-auth-lib.sh

shellcheck scripts/guard-unsigned-probe-image-publisher.sh
shellcheck scripts/tests/test-guard-unsigned-probe-image-publisher.sh
shellcheck scripts/verify-image-unsigned.sh
shellcheck scripts/tests/test-verify-image-unsigned.sh
bash scripts/guard-unsigned-probe-image-publisher.sh .
bash scripts/tests/test-guard-unsigned-probe-image-publisher.sh
bash scripts/tests/test-verify-image-unsigned.sh

go test ./scripts/collect-first-party-packages
shellcheck scripts/check-first-party-package-signatures.sh
shellcheck scripts/tests/test-check-first-party-package-signatures.sh
bash scripts/tests/test-check-first-party-package-signatures.sh
shellcheck scripts/check-upbound-package-signatures.sh
shellcheck scripts/tests/test-check-upbound-package-signatures.sh
bash scripts/tests/test-check-upbound-package-signatures.sh

go test ./scripts/tests/oci-chart-sources
shellcheck -x scripts/guard-oci-repository-verify.sh
shellcheck scripts/tests/test-guard-oci-repository-verify.sh
shellcheck scripts/tenant-source-constructors.lib.sh scripts/tests/test-tenant-source-constructors.sh
bash scripts/tests/test-tenant-source-constructors.sh
bash scripts/tests/test-guard-oci-repository-verify.sh
./scripts/guard-oci-repository-verify.sh

shellcheck scripts/validate-image-verifier-liveness.sh scripts/tests/test-validate-image-verifier-liveness.sh
shellcheck scripts/tests/test-validate-image-verifier-liveness-workflow.sh
bash scripts/tests/test-validate-image-verifier-liveness.sh
bash scripts/tests/test-validate-image-verifier-liveness-workflow.sh
