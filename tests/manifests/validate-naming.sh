#!/usr/bin/env bash
set -euo pipefail

validator_repo=$1
validator_source="$validator_repo/actions/validate-naming"
workspace=$(mktemp -d)
trap 'rm -rf "$workspace"' EXIT

export GOWORK=off GOFLAGS='' GOTOOLCHAIN=local
bash "$validator_repo/.scripts/retry.sh" go -C "$validator_source" mod download
go -C "$validator_source" build -mod=readonly -trimpath -o "$workspace/validate-naming" .
"$workspace/validate-naming" --root . --config .github/manifest-naming.yaml

mkdir "$workspace/k8s" "$workspace/talos-staging"
printf 'version: 1\nresource-roots: [k8s]\npatch-roots: ["talos*"]\n' >"$workspace/naming.yaml"
printf 'apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: proof\n' >"$workspace/k8s/BadName.yaml"
printf 'machine:\n  install:\n    disk: /dev/sda\n' >"$workspace/talos-staging/BadPatch.yaml"
rejection_status=0
"$workspace/validate-naming" --root "$workspace" --config naming.yaml >"$workspace/rejection.log" 2>&1 ||
  rejection_status=$?
cat "$workspace/rejection.log"
test "$rejection_status" = 1
grep -Fq '"k8s/BadName.yaml" [kebab-case]:' "$workspace/rejection.log"
grep -Fq '"talos-staging/BadPatch.yaml" [kebab-case]:' "$workspace/rejection.log"
