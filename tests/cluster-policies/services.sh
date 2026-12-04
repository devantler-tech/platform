#!/usr/bin/env bash
set -euo pipefail

shellcheck scripts/tests/test-actual-budget-auth-route.sh
bash scripts/tests/test-actual-budget-auth-route.sh
shellcheck scripts/tests/test-umami-sso-dashboard-route.sh
bash scripts/tests/test-umami-sso-dashboard-route.sh
shellcheck scripts/tests/test-data-product-controller-trial.sh
bash scripts/tests/test-data-product-controller-trial.sh
shellcheck scripts/tests/test-data-product-publisher-host.sh
bash scripts/tests/test-data-product-publisher-host.sh
shellcheck -x scripts/verify-data-product-rollout.sh scripts/tests/test-data-product-rollout.sh scripts/tests/lib/fixture-workers.lib.sh scripts/tests/test-fixture-workers.sh
bash scripts/tests/test-fixture-workers.sh
bash scripts/tests/test-data-product-rollout.sh
shellcheck scripts/tests/test-data-product-runtime-digests.sh
bash scripts/tests/test-data-product-runtime-digests.sh
shellcheck scripts/tests/test-oauth2-proxy-sso-redirects.sh
bash scripts/tests/test-oauth2-proxy-sso-redirects.sh
shellcheck scripts/tests/test-customer-login-navigation.sh
bash scripts/tests/test-customer-login-navigation.sh
shellcheck scripts/tests/test-umami-tracking-probe.sh
bash scripts/tests/test-umami-tracking-probe.sh
shellcheck scripts/verify-umami-tracking.sh
