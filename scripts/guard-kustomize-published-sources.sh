#!/usr/bin/env bash
# Refuse a kustomization that names a file the production artifact will not carry.
#
# `ksail workload push` publishes only .yaml, .yml and .json files (manifestExtensions
# in devantler-tech/ksail pkg/client/oci/builder_impl.go). Every render in CI reads the
# git tree, which still has the other files, so a configMapGenerator that reads a .sh
# or .md file passes every check and breaks only when Flux builds the published
# artifact (platform#6884's merge-group deploy, 2026-11-30). This reads each
# kustomization's generator sources and patch paths and refuses any other extension.
#
# KUSTOMIZE_SOURCE_ROOTS replaces the roots (space-separated) for the tests.

set -euo pipefail

REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
readonly REPO_ROOT
read -r -a roots <<<"${KUSTOMIZE_SOURCE_ROOTS:-$REPO_ROOT/k8s}"

refused=0
checked=0
while IFS= read -r -d '' kustomization; do
  checked=$((checked + 1))
  # A key=path entry names its file after the first "=".
  refs="$(yq -r '(((.configMapGenerator // []) + (.secretGenerator // []) | .[] | ((.files // []) + (.envs // []) + [.env] | .[])), ((.patches // []) + (.patchesJson6902 // []) | .[] | .path)) | select(. != null)' "$kustomization")"
  while IFS= read -r ref; do
    [ -n "$ref" ] || continue
    path="${ref#*=}"
    case "${path,,}" in
      *.yaml | *.yml | *.json) ;;
      *)
        printf 'REFUSED: %s names %s, which ksail workload push does not publish (only .yaml, .yml and .json)\n' \
          "${kustomization#"$REPO_ROOT"/}" "$path" >&2
        refused=$((refused + 1))
        ;;
    esac
  done <<<"$refs"
done < <(find "${roots[@]}" -type f \( -name kustomization.yaml -o -name kustomization.yml -o -name Kustomization \) -print0)

if [ "$checked" -eq 0 ]; then
  printf 'REFUSED: no kustomization found under %s\n' "${roots[*]}" >&2
  exit 1
fi
if [ "$refused" -ne 0 ]; then
  exit 1
fi
printf 'ok: %d kustomizations name only published sources\n' "$checked"
