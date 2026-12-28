#!/usr/bin/env bash
# Write the validation schema of each custom resource that the public catalogue does not have.
# Each one comes from the resource definition that the pinned provider or chart ships.
set -euo pipefail

if [[ "$#" -ne 0 ]]; then
  printf 'usage: %s\n' "$0" >&2
  exit 2
fi

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
infrastructure="$root/k8s/bases/infrastructure"
scratch="$(mktemp -d "${TMPDIR:-/tmp}/crd-schemas.XXXXXX")"
trap 'rm -rf -- "$scratch"' EXIT

# A misspelt or removed field must fail, so an object accepts only the fields it lists. Some
# definitions leave out the three fields that every resource has. The two Kubernetes extensions
# that JSON Schema does not know become plain JSON Schema.
# shellcheck disable=SC2016 # jq variables, not shell variables
to_json_schema='
  def convert:
    del(.description)
    | if .properties then .properties |= map_values(convert) else . end
    | if .items then .items |= convert else . end
    | if (.additionalProperties | type) == "object" then .additionalProperties |= convert else . end
    | if .["x-kubernetes-int-or-string"] then del(.type) | .anyOf = [{type: "integer"}, {type: "string"}] else . end
    | if .nullable and (.type | type) == "string" then .type = [.type, "null"] else . end
    | if .properties and (has("additionalProperties") | not) and (.["x-kubernetes-preserve-unknown-fields"] | not)
      then .additionalProperties = false else . end;
  [.[] | select(.kind == "CustomResourceDefinition" and .spec.names.kind == $kind)
    | .spec.versions[] | select(.name == $version and .served) | .schema.openAPIV3Schema]
  | if length == 1
    then .[0] | .properties = {apiVersion: {type: "string"}, kind: {type: "string"}, metadata: {type: "object"}} + .properties | convert
    else error("expected one served \($kind) \($version)") end
'

# write_schemas <definition file> <group> <version> <kind>...
write_schemas() {
  local definitions="$1" group="$2" version="$3" kind destination
  shift 3
  mkdir -p "$root/schemas/$group"
  for kind in "$@"; do
    destination="$root/schemas/$group/$(tr '[:upper:]' '[:lower:]' <<<"$kind")_$version.json"
    yq ea -o=json '[.]' "$definitions" |
      jq -Se --arg kind "$kind" --arg version "$version" "$to_json_schema" >"$scratch/schema.json"
    mv "$scratch/schema.json" "$destination"
    printf 'wrote %s\n' "${destination#"$root/"}"
  done
}

# from_provider <GitHub repository> <provider manifest> <group> <version> <plural>=<kind>...
from_provider() {
  local repository="$1" manifest="$2" group="$3" version="$4" package tag pair
  shift 4
  package="$(yq -er 'select(.kind == "Provider") | .spec.package' "$infrastructure/crossplane/$manifest")"
  tag="${package%@*}"
  tag="${tag##*:}"
  for pair in "$@"; do
    curl --fail --silent --show-error --location --retry 3 --output "$scratch/crd.yaml" \
      "https://raw.githubusercontent.com/$repository/$tag/package/crds/${group}_${pair%%=*}.yaml"
    write_schemas "$scratch/crd.yaml" "$group" "$version" "${pair#*=}"
  done
}

from_provider devantler-tech/provider-stalwart provider-stalwart.yaml stalwart.m.crossplane.io v1alpha1 \
  clusterproviderconfigs=ClusterProviderConfig settings=Setting
from_provider devantler-tech/provider-umami provider-umami.yaml umami.m.crossplane.io v1alpha1 \
  providerconfigs=ProviderConfig teams=Team teamusers=TeamUser users=User websites=Website
from_provider devantler-tech/provider-anthropic provider-anthropic.yaml anthropic.m.crossplane.io v1alpha1 \
  clusterproviderconfigs=ClusterProviderConfig
from_provider devantler-tech/provider-upjet-unifi provider-upjet-unifi.yaml unifi.m.crossplane.io v1beta1 \
  providerconfigs=ProviderConfig
from_provider upbound/provider-vault provider-vault.yaml vault.vault.m.upbound.io v1alpha1 policies=Policy
from_provider upbound/provider-vault provider-vault.yaml kubernetes.vault.m.upbound.io v1alpha1 \
  authbackendroles=AuthBackendRole
from_provider loafoe/provider-zitadel provider-zitadel.yaml zitadel.crossplane.io v1alpha1 \
  providerconfigs=ProviderConfig

kagent_source="$infrastructure/controllers/kagent/oci-repository-crds.yaml"
helm template kagent "$(yq -er '.spec.url' "$kagent_source")" \
  --version "$(yq -er '.spec.ref.tag' "$kagent_source")" >"$scratch/kagent.yaml"
write_schemas "$scratch/kagent.yaml" api.kagent.dev v1alpha3 Agent AgentTemplate EgressPolicy Harness

kubescape_version="$(yq -er '.spec.chart.spec.version' "$infrastructure/controllers/kubescape/helm-release.yaml")"
helm show crds kubescape-operator --repo https://kubescape.github.io/helm-charts/ \
  --version "$kubescape_version" >"$scratch/kubescape.yaml"
write_schemas "$scratch/kubescape.yaml" kubescape.io v1beta1 ClusterSecurityException

tetragon_version="$(yq -er '.spec.chart.spec.version' "$infrastructure/controllers/tetragon/helm-release.yaml")"
curl --fail --silent --show-error --location --retry 3 --output "$scratch/tetragon.yaml" \
  "https://raw.githubusercontent.com/cilium/tetragon/v$tetragon_version/install/kubernetes/tetragon/crds-yaml/cilium.io_tracingpolicies.yaml"
write_schemas "$scratch/tetragon.yaml" cilium.io v1alpha1 TracingPolicy
