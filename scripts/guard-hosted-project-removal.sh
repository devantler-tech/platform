#!/usr/bin/env bash
# Refuse a change that would delete a hosted project's data before the customer's 30 days
# are over (#7926). A merge-queue candidate is deployed before it merges, and for a kro
# project the removal from Git deletes the data. So this runs before every deploy.
#
#   scripts/guard-hosted-project-removal.sh <base commit>
#
# It compares the rendered production apps of the base with those of this checkout.
set -euo pipefail

[[ "$#" -eq 1 && "$1" =~ ^[0-9a-f]{40}$ ]] || {
  echo 'usage: guard-hosted-project-removal.sh <base commit>' >&2
  exit 2
}
cd "$(dirname "${BASH_SOURCE[0]}")/.."
record=scripts/offboard-hosted-project/ended.yaml
work="$(mktemp -d)"
trap 'rm -rf "$work"' EXIT
mkdir "$work/base"
git archive "$1" k8s | tar -x -C "$work/base"
kubectl kustomize "$work/base/k8s/providers/hetzner/apps" >"$work/base.yaml"
kubectl kustomize k8s/providers/hetzner/apps >"$work/head.yaml"
# The change that adds the record has a base without one.
if git cat-file -e "$1:$record" 2>/dev/null; then
  git show "$1:$record" >"$work/ended.yaml"
else
  printf 'projects: []\n' >"$work/ended.yaml"
fi
go run ./scripts/offboard-hosted-project guard "$work/base.yaml" "$work/ended.yaml" "$work/head.yaml" "$record"
