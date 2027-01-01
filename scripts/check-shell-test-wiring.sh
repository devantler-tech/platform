#!/usr/bin/env bash
# Keep tracked shell test entry points wired to a workflow or another script.
set -euo pipefail
cd "$(dirname "${BASH_SOURCE[0]}")/.."

tests=$(git ls-files -- ':(glob)scripts/tests/test-*.sh')
if [[ -z "$tests" ]]; then
  printf 'No tracked shell tests found.\n' >&2
  exit 2
fi

# Count command lines. File filters, comments and ShellCheck mentions do not run a test.
callers=$(git grep -n --no-column --no-color -I -e 'scripts/tests/test-' -- \
  ':(glob).github/workflows/*.*ml' ':(glob).github/actions/**/*.*ml' ':(glob)scripts/**/*.sh' |
  awk -v apostrophe="'" '
    {
      separator = index($0, ":")
      caller = substr($0, 1, separator - 1)
      line = substr($0, separator + 1)
      sub(/^[0-9]+:/, "", line)
      sub(/^[[:space:]]*/, "", line)
      sub(/^(-[[:space:]]+)?run:[[:space:]]*/, "", line)
      sub(/^if[[:space:]]+/, "", line)
      while (sub(/^[[:alpha:]_][[:alnum:]_]*=("[^"]*"|[^[:space:]]+)[[:space:]]+/, "", line)) {}
      sub(/^(bash|sh)[[:space:]]+/, "", line)
      sub("^[\"" apostrophe "]", "", line)
      sub(/^(\.\/|\$([[:alpha:]_][[:alnum:]_]*|\{[[:alpha:]_][[:alnum:]_]*\})\/)/, "", line)
      if (match(line, /^scripts\/tests\/test-[[:alnum:]_.-]+[.]sh/)) {
        target = substr(line, 1, RLENGTH)
        after = substr(line, RLENGTH + 1, 1)
        if (caller != target && (after == "" || after == apostrophe || after ~ /[[:space:]";|&)]/)) print target
      }
    }')

result=0
while IFS= read -r test; do
  case "$test" in
    # The client-work trial has its own documented manual environment.
    scripts/tests/test-client-work-egress.sh | scripts/tests/test-client-work-guest.sh | scripts/tests/test-client-work-portal.sh) continue ;;
    # Existing manual checks of the queue timing report and public link report.
    scripts/tests/test-production-queue-timing.sh | scripts/tests/test-public-link-availability.sh) continue ;;
  esac
  if ! grep -Fxq -- "$test" <<<"$callers"; then
    printf 'No workflow or script launches %s\n' "$test" >&2
    result=1
  fi
done <<<"$tests"
exit "$result"
