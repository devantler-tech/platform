#!/usr/bin/env bash
set -euo pipefail

repo_root=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd)
catalog="$repo_root/scripts/external-reader-paths.txt"
row_pattern='^[[:blank:]]*([A-Za-z0-9._-]+)[[:blank:]]+([A-Za-z0-9._/-]+)[[:blank:]]*$'
ignored_line='^[[:blank:]]*(#.*)?$'
checked=0
failed=0
line_number=0

while IFS= read -r line || [[ -n "$line" ]]; do
  line_number=$((line_number + 1))
  if [[ "$line" =~ $ignored_line ]]; then
    continue
  fi
  if [[ ! "$line" =~ $row_pattern ]]; then
    printf 'Invalid reader and path on catalog line %d\n' "$line_number" >&2
    failed=1
    continue
  fi
  reader=${BASH_REMATCH[1]}
  path=${BASH_REMATCH[2]}
  case "/$path/" in
    *'//'* | *'/./'* | *'/../'*)
      printf 'Invalid repository path for %s on catalog line %d\n' "$reader" "$line_number" >&2
      failed=1
      continue
      ;;
  esac

  checked=$((checked + 1))
  if [[ ! -e "$repo_root/$path" ]] ||
    ! git -C "$repo_root" --literal-pathspecs ls-files --error-unmatch -- "$path" >/dev/null 2>&1; then
    printf 'Missing tracked path %s, read by devantler-tech/%s\n' "$path" "$reader" >&2
    failed=1
  fi
done <"$catalog"

if ((checked == 0)); then
  printf 'No external reader paths to validate\n' >&2
  exit 1
fi
if ((failed != 0)); then
  exit 1
fi
printf 'Verified %d reader and path entries\n' "$checked"
