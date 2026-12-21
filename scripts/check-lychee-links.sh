#!/usr/bin/env bash
# Keep the existing Lychee file selection and distinguish availability from broken links.
set -euo pipefail

case "${1:-}" in
  --help | --version) exec lychee "$@" ;;
esac

report=$(mktemp)
trap 'rm -f -- "$report"' EXIT

status=0
lychee "$@" >"$report" || status=$?
case "$status" in
  0 | 2) ;;
  *)
    printf 'Lychee failed before reporting link results (exit %s)\n' "$status" >&2
    exit "$status"
    ;;
esac

script_dir=$(cd -- "$(dirname -- "$0")" && pwd)
# Both MegaLinter images ship Go. Build the standard-library parser using the
# installed compiler without loading the Platform module or downloading tools.
GOWORK=off GO111MODULE=off GOTOOLCHAIN=local go run "$script_dir/check-lychee-links/main.go" "$status" "$report"
