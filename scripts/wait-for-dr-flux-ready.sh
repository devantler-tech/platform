#!/usr/bin/env bash
set -euo pipefail

for stage in bootstrap infrastructure-controllers infrastructure infrastructure-tenants infrastructure-services apps; do
  printf 'Waiting for Kustomization %s\n' "$stage"
  kubectl --context admin@prod -n flux-system wait "kustomization/$stage" --for=condition=Ready --timeout=35m
done
