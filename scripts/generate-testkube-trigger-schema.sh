#!/usr/bin/env bash
set -euo pipefail

cd "$(dirname "${BASH_SOURCE[0]}")/.."
mode=${1:---check}
case "$mode" in
  --check | --write) ;;
  *)
    printf 'Usage: %s [--check | --write]\n' "$0" >&2
    exit 2
    ;;
esac
source=k8s/bases/tests/runner/oci-repository.yaml
reference=$(yq -er '.spec.url + "@" + .spec.ref.digest' "$source")
[[ "$reference" =~ ^oci://us-east1-docker\.pkg\.dev/testkube-cloud-372110/testkube/testkube@sha256:[a-f0-9]{64}$ ]]
schema=schemas/tests.testkube.io/testtrigger_v1.json
scratch=$(mktemp -d)
trap 'rm -rf "$scratch"' EXIT

helm template testkube "$reference" --namespace testkube --set installCRDs=true |
  yq -N -o=json '
    select(.kind == "CustomResourceDefinition" and .metadata.name == "testtriggers.tests.testkube.io") |
    .spec.versions[] | select(.name == "v1" and .served == true) | .schema.openAPIV3Schema
  ' |
  jq -eSs '
    if length != 1 then error("expected the single served TestTrigger v1 schema") else .[0] end |
    walk(if type == "object" then
      (if (.description | type) == "string" then del(.description) else . end) |
      (if .type == "object" and has("properties") and (has("additionalProperties") | not)
       then .additionalProperties = false else . end)
    else . end)
  ' >"$scratch/testtrigger_v1.json"

if [[ "$mode" == --write ]]; then
  mkdir -p "$(dirname "$schema")"
  cp "$scratch/testtrigger_v1.json" "$schema"
else
  diff -u "$schema" "$scratch/testtrigger_v1.json"
fi
