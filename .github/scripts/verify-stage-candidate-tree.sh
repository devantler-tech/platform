#!/usr/bin/env bash
set -euo pipefail

if [[ $# != 3 || ! $1 =~ ^[a-f0-9]{40}$ || ! $2 =~ ^[a-f0-9]{40}$ || ! $3 =~ ^[a-f0-9]{40}$ ]]; then
  echo 'Usage: verify-stage-candidate-tree.sh <protected commit> <candidate commit> <protected k8s tree>' >&2
  exit 1
fi

base=$1
candidate=$2
protected_tree=$3
repository=devantler-tech/platform

# The candidate can omit newer workflow or documentation commits if their
# Kubernetes tree is identical. Any manifest change must be carried forward.
merge_base_tree=$(gh api "repos/$repository/compare/$base...$candidate?per_page=1" |
  jq -er --arg base "$base" '
    select(.base_commit.sha == $base) | .merge_base_commit.commit.tree.sha |
    strings | select(test("^[a-f0-9]{40}$"))
  ')
if ! gh api "repos/$repository/git/trees/$merge_base_tree" |
  jq -e --arg root "$merge_base_tree" --arg expected "$protected_tree" '
    .sha == $root and .truncated == false and
    ([.tree[] | select(.path == "k8s" and .type == "tree") | .sha] == [$expected])
  ' >/dev/null; then
  echo 'The retirement candidate must include the protected main Kubernetes tree before Stage can rehearse it.' >&2
  exit 1
fi
