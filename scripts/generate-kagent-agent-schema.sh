#!/usr/bin/env bash
set -euo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
mode="${1:---check}"
if [[ "$#" -gt 1 || ("$mode" != --check && "$mode" != --write) ]]; then
  printf 'usage: %s [--check|--write]\n' "$0" >&2
  exit 2
fi

chart_pin="$root/k8s/bases/infrastructure/controllers/kagent/oci-repository-crds.yaml"
chart_source=oci://ghcr.io/kagent-dev/kagent/helm/kagent-crds
chart_version=1.0.1
chart_sha256=6a6aebfc2667d5a6f1c058741b672b3023844b05e78b921b7576a5b71dd57b4b

if [[ "$(yq -er '.spec.url' "$chart_pin")" != "$chart_source" ||
  "$(yq -er '.spec.ref.tag' "$chart_pin")" != "$chart_version" ]]; then
  printf 'FAIL: audit and regenerate the Agent schema for the changed kagent CRD chart pin\n' >&2
  exit 1
fi

scratch="$(mktemp -d "${TMPDIR:-/tmp}/kagent-agent-schema.XXXXXX")"
trap 'rm -rf -- "$scratch"' EXIT
helm pull "$chart_source" --version "$chart_version" --destination "$scratch"
chart="$scratch/kagent-crds-$chart_version.tgz"
printf '%s  %s\n' "$chart_sha256" "$chart" | shasum -a 256 --check --status

helm template kagent "$chart" --show-only templates/api.kagent.dev_agents.yaml |
  yq -o=json -e 'select(.kind == "CustomResourceDefinition" and .metadata.name == "agents.api.kagent.dev") |
    .spec.versions[] | select(.name == "v1alpha3" and .served == true) | .schema.openAPIV3Schema' - |
  jq -Sse 'if length == 1 and (.[0].type == "object" and .[0].properties.spec.properties.template.type == "object")
    then .[0] else error("expected exactly one served Agent schema") end' >"$scratch/agent.json"

destination="$root/schemas/api.kagent.dev/agent_v1alpha3.json"
if [[ "$mode" == --write ]]; then
  mkdir -p "$(dirname "$destination")"
  cp "$scratch/agent.json" "$destination"
elif ! cmp "$scratch/agent.json" "$destination"; then
  printf 'FAIL: regenerate the Agent schema with %s --write\n' "$0" >&2
  exit 1
fi
