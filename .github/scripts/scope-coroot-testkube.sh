#!/usr/bin/env bash
set -euo pipefail

base=$1
head=$2
workflow=.github/workflows/validate-coroot-security-progress.yaml

# Only a successful comparison of the event's exact commits may skip the suite.
relevant=true
if [[ "$base" =~ ^[0-9a-f]{40}$ && "$head" =~ ^[0-9a-f]{40}$ ]] &&
  [[ $(git rev-parse --verify HEAD) == "$head" ]] &&
  git merge-base --is-ancestor "$base" "$head" &&
  filters=$(yq -Nr '.["on"].push.paths[]' "$workflow") && [[ -n "$filters" ]]; then
  pathspecs=()
  while IFS= read -r filter; do
    pathspecs+=(":(glob)$filter")
  done <<<"$filters"
  if git diff --quiet "$base" "$head" -- "${pathspecs[@]}"; then
    relevant=false
  fi
fi
printf 'relevant=%s\n' "$relevant"
