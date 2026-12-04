#!/usr/bin/env bash
set -euo pipefail

kyverno test ./tests
shellcheck scripts/validate-kyverno-fixture-evaluation.sh scripts/tests/test-validate-kyverno-fixture-evaluation.sh
bash scripts/tests/test-validate-kyverno-fixture-evaluation.sh
bash scripts/validate-kyverno-fixture-evaluation.sh tests
# platform#6270: the CI-identity binding policy over every rendered prod layer.
shellcheck scripts/guard-ci-identity-bindings.sh scripts/tests/test-guard-ci-identity-bindings.sh
bash scripts/tests/test-guard-ci-identity-bindings.sh
shellcheck scripts/tests/test-helm-release-mutation-scope.sh
bash scripts/tests/test-helm-release-mutation-scope.sh
