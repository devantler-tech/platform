#!/usr/bin/env bash
set -euo pipefail

cd "$(dirname "${BASH_SOURCE[0]}")/../.."
workflow=.github/workflows/validate-coroot-security-progress.yaml
suite=k8s/bases/infrastructure/tests/coroot-security
if [[ $(yq -N '.jobs["native-coroot"].steps[] | select(.uses | test("^kubeshop/setup-testkube@[a-f0-9]{40}$")) | .name' "$workflow") != 'Set up the Testkube CLI' ]]; then
  printf '%s\n' 'The Coroot dashboard journey must run through the pinned Testkube setup action' >&2
  exit 1
fi

kubectl kustomize "$suite" | yq -N -o=json 'select(.kind == "TestWorkflow")' |
  jq -es '
    length == 1 and (.[0] | .metadata.name == "platform-coroot-security-e2e"
      and (.spec.container.image | contains("@sha256:"))
      and [.spec.steps[] | select(.run != null) | .name] ==
        ["Check persisted dashboards through the Coroot API", "Render the dashboards in Chromium"]
      and any(.spec.steps[]; .condition == "always" and .artifacts.paths != null))
  ' >/dev/null
test -z "$(yq -N '.jobs["runtime-tools"].steps[] | select(.uses | test("^kubeshop/setup-testkube@")) | .name' "$workflow")"
printf '%s\n' 'PASS: Coroot API and browser journey runs in Testkube; helper validation remains in CI'
