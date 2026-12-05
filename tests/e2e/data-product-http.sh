#!/usr/bin/env bash
set -euo pipefail
umask 077

dir="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
domain=$1
expected_releases=$2
expected_publisher=$3
[[ "$domain" == platform.devantler.tech ]]
[[ "$expected_releases" =~ ^(true|false)$ && "$expected_publisher" =~ ^(true|false)$ ]]

scratch=$(mktemp -d)
trap 'rm -rf -- "$scratch"' EXIT
readonly deadline=$((SECONDS + 90)) fetch_seconds=9

fail() {
  printf 'FAIL: public data product checks ended with %s\n' "$1" >&2
  if [[ -s "$scratch/public-failure" ]]; then
    # The shared probe writes a fixed check name, cause, and numeric statuses.
    cat "$scratch/public-failure" >&2
  fi
  exit 1
}

remaining() {
  left=$((deadline - SECONDS))
  ((left > 0)) || fail deadline_exceeded
}

# shellcheck source=tests/e2e/data-product-http.lib.sh
source "$dir/data-product-http.lib.sh"
public_checks || fail public_contract_incomplete
printf 'PASS: public Harbour observations, KSail releases (enabled=%s), and Publisher Review (enabled=%s)\n' \
  "$expected_releases" "$expected_publisher"
