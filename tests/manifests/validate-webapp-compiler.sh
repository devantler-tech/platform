#!/usr/bin/env bash
set -euo pipefail

go_version=$(awk '$1 == "go" {print $2; exit}' scripts/tests/webapp-compiler/go.mod)
[[ "$go_version" =~ ^[0-9]+\.[0-9]+\.[0-9]+$ ]]
export GOTOOLCHAIN="go$go_version"
export KRO_API_BASE="$1"

shellcheck scripts/validate-webapp-inputs.sh scripts/tests/test-webapp-inputs.sh
bash scripts/tests/test-webapp-inputs.sh
bash scripts/tests/test-webapp-compiler.sh
shellcheck scripts/tests/test-webapp-compiled-scan.sh
bash scripts/tests/test-webapp-compiled-scan.sh
echo 'PASS: WebApp inputs, compiler controls, and compiled workload findings verified'
