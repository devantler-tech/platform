#!/usr/bin/env bash
# Call only after verifying the published digest's signature and attestations.
set -euo pipefail

workflow="${1:?workflow file is required}"
digest_ref="${2:?verified digest reference is required}"

# Older workflow runs may be retried after a newer run. Compare only the paths
# that trigger this publisher so unrelated merges do not suppress a promotion.
source_paths="$(yq -er '.on.push.paths[]' "$workflow")"
mapfile -t paths <<< "$source_paths"
git fetch --depth=1 origin '+refs/heads/main:refs/remotes/origin/main'
if git diff --quiet "${GITHUB_SHA:?}" refs/remotes/origin/main -- "${paths[@]}"; then
  image="${digest_ref%@*}"
  docker buildx imagetools create --prefer-index=false --tag "${image}:main" "$digest_ref"
  tagged_digest="$(docker buildx imagetools inspect "${image}:main" --format '{{.Manifest.Digest}}')"
  if [[ "${image}@${tagged_digest}" != "$digest_ref" ]]; then
    printf 'Renovate main tag returned %s for %s. Expected %s.\n' "$tagged_digest" "$image" "$digest_ref" >&2
    exit 1
  fi
  printf 'Renovate main tag points at %s\n' "$digest_ref"
else
  status=$?
  if [[ "$status" != 1 ]]; then exit "$status"; fi
  printf 'Renovate main tag left in place because publisher inputs changed on main.\n'
fi
