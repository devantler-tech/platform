#!/usr/bin/env bash
set -euo pipefail

scripts_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
fixture="$(mktemp -d)"
trap 'rm -rf -- "$fixture"' EXIT

fail() {
  printf 'FAIL: %s\n' "$*" >&2
  exit 1
}

expect_failure() {
  local description="$1"
  if output="$(bash "$validator" 2>&1)"; then
    fail "validator accepted $description"
  fi
}

unset GIT_DIR GIT_WORK_TREE GIT_COMMON_DIR GIT_INDEX_FILE GIT_OBJECT_DIRECTORY GIT_ALTERNATE_OBJECT_DIRECTORIES
git init -q --template= "$fixture"
validator="$fixture/scripts/check-external-reader-paths.sh"
catalog="$fixture/scripts/external-reader-paths.txt"
reader=example-reader
file=docs/example.yaml
directory=k8s/bases/shared
mkdir -p "$fixture/scripts" "$fixture/docs" "$fixture/$directory/nested"
cp -- "$scripts_dir/check-external-reader-paths.sh" "$validator"
touch "$fixture/$file" "$fixture/$directory/nested/layer.yaml"
git -C "$fixture" add -- "$file" "$directory/nested/layer.yaml"

printf '# Fixture reader paths\n\n%s %s\n%s\t%s\n' "$reader" "$file" "$reader" "$directory" >"$catalog"
if ! output="$(bash "$validator" 2>&1)"; then
  printf '%s\n' "$output" >&2
  fail 'tracked file and directory should pass'
fi

# Leave an untracked copy behind after staging the move.
git -C "$fixture" mv -- "$file" docs/renamed-example.yaml
touch "$fixture/$file"
expect_failure 'a path moved in the index'
if ! grep -F -- "devantler-tech/$reader" <<<"$output" | grep -F -- "$file" >/dev/null; then
  printf '%s\n' "$output" >&2
  fail 'moved-path diagnostic should identify the reader and path'
fi

: >"$catalog"
expect_failure 'an empty catalog'
printf '# No reader paths\n\n' >"$catalog"
expect_failure 'a catalog with only comments and blank lines'

printf '%s %s\n%s\n' "$reader" "$directory" "$reader" >"$catalog"
expect_failure 'a catalog row with a missing path'

printf '%s %s unexpected\n' "$reader" "$directory" >"$catalog"
expect_failure 'a catalog row with a third field'

printf 'External reader path fixtures passed.\n'
