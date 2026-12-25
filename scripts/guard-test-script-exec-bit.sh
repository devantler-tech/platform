#!/usr/bin/env bash
# Root test scripts are entry points even when CI invokes them through Bash.
# Sourced libraries are tracked separately as non-executable .shlib files.
# Read the index to verify the modes that a fresh CI clone receives.
set -euo pipefail
repo_root="${1:-.}"
inventory="$(mktemp)"
trap 'rm -f "$inventory"' EXIT
git -C "$repo_root" ls-files --stage -z -- 'scripts/tests/*.sh' >"$inventory" || {
  echo '::error::cannot read tracked test entries' >&2
  exit 2
}
count=0
status=0
while IFS= read -r -d '' record; do
  path="${record#*$'\t'}"
  entry="${path#scripts/tests/}"
  [[ "$entry" != */* ]] || continue
  count=$((count + 1))
  metadata="${record%%$'\t'*}"
  if [[ ! "$metadata" =~ ^100755[[:space:]][0-9a-f]+[[:space:]]0$ ]]; then
    echo "::error::$path must be tracked 100755 at stage zero" >&2
    status=1
  fi
done <"$inventory"
if [[ "$count" == 0 ]]; then
  echo '::error::found no tracked root test entries; cannot verify execute bits' >&2
  exit 2
fi
[[ "$status" == 0 ]] || exit "$status"
if ! exec_policy="$(yq -r '
  .ERROR_ON_MISSING_EXEC_BIT == true and (has("BASH_EXEC_FILTER_REGEX_EXCLUDE") | not)
' "$repo_root/.mega-linter.yml")"; then
  echo '::error::cannot read the bash-exec policy' >&2
  exit 2
fi
if [[ "$exec_policy" != true ]]; then
  echo '::error::bash-exec must require executable bits without per-path exceptions' >&2
  exit 1
fi
git -C "$repo_root" ls-files --stage -z -- '*.shlib' >"$inventory" || {
  echo '::error::cannot read tracked shell libraries' >&2
  exit 2
}
while IFS= read -r -d '' record; do
  path="${record#*$'\t'}"
  metadata="${record%%$'\t'*}"
  if [[ ! "$metadata" =~ ^100644[[:space:]][0-9a-f]+[[:space:]]0$ ]] || [[ -x "$repo_root/$path" ]]; then
    echo "::error::$path must remain a non-executable tracked sourced library" >&2
    status=1
  fi
done <"$inventory"
[[ "$status" == 0 ]] || exit "$status"
printf 'Verified tracked execute bits on %s test entries.\n' "$count"
