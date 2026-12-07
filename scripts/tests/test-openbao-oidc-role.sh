#!/usr/bin/env bash

# The maintainer's sign-in to OpenBao through Dex is two Crossplane managed
# resources in providers/hetzner/apps/openbao/ (monorepo#5328): the `oidc`
# method and its `admin` role. This contract pins every field that decides
# who may sign in as `vault-admin`, and the Dex client both sides name.

set -euo pipefail

root_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
readonly root_dir
readonly openbao_apps_dir="${root_dir}/k8s/providers/hetzner/apps/openbao"
readonly vault_config_dir="${root_dir}/k8s/bases/infrastructure/openbao/config"
readonly dex_release="${root_dir}/k8s/bases/infrastructure/controllers/dex/helm-release.yaml"
readonly ci_workflow="${root_dir}/.github/workflows/ci.yaml"

fail() {
  printf 'FAIL: %s\n' "$1" >&2
  exit 1
}

grep -Fq \
  "'scripts/tests/test-openbao-oidc-role.sh'" \
  "${ci_workflow}" ||
  fail 'the OpenBao OIDC role contract must trigger manifest validation'

grep -Fq \
  'run: bash scripts/tests/test-openbao-oidc-role.sh' \
  "${ci_workflow}" ||
  fail 'CI must execute the OpenBao OIDC role contract'

apps="$(kubectl kustomize "${openbao_apps_dir}")" ||
  fail 'the openbao apps kustomization must render'

# Exactly one document of a kind in the jwt group, as JSON.
one_jwt() {
  local kind="$1" name="$2" found
  found="$(
    yq eval -o=json -I=0 "
      select(.apiVersion == \"jwt.vault.m.upbound.io/v1alpha1\" and
        .kind == \"${kind}\" and .metadata.name == \"${name}\")
    " - <<<"${apps}"
  )" || fail "the ${kind} ${name} must be readable"
  [[ -n "${found}" && "$(wc -l <<<"${found}")" -eq 1 ]] ||
    fail "the openbao apps must declare exactly one ${kind} ${name}"
  printf '%s\n' "${found}"
}

method="$(one_jwt AuthBackend oidc)"
role="$(one_jwt AuthBackendRole admin)"

# Each object's fields are pinned as an exact set, so a field this contract
# does not name (a token period that renews `vault-admin` without end, a
# glob bound-claims type, a CIDR binding) fails it rather than passing unread.
jq -e '
  .metadata.namespace == "openbao" and
  .metadata.annotations["crossplane.io/external-name"] == "oidc" and
  (.spec.forProvider | keys) == [
    "defaultRole", "oidcClientId", "oidcClientSecretSecretRef",
    "oidcDiscoveryUrl", "path", "tune", "type"
  ] and
  .spec.forProvider.path == "oidc" and
  .spec.forProvider.type == "oidc" and
  .spec.forProvider.oidcDiscoveryUrl == "https://dex.${domain}" and
  .spec.forProvider.oidcClientId == "public-client" and
  .spec.forProvider.oidcClientSecretSecretRef == {
    "name": "vault-config-oidc",
    "key": "dex-client-secret"
  } and
  .spec.forProvider.defaultRole == "admin" and
  .spec.forProvider.tune == [{
    "listingVisibility": "unauth",
    "defaultLeaseTtl": "768h",
    "maxLeaseTtl": "768h",
    "tokenType": "default-service"
  }]
' <<<"${method}" >/dev/null ||
  fail 'the oidc method must sign in through the Dex public-client and default to the admin role'

# bound_claims is a map whose values the provider splits at commas, so a
# comma in a value would accept a second email or team.
jq -e '
  .metadata.namespace == "openbao" and
  .metadata.annotations["crossplane.io/external-name"] == "auth/oidc/role/admin" and
  (.spec.forProvider | keys) == [
    "allowedRedirectUris", "backend", "boundAudiences", "boundClaims",
    "groupsClaim", "oidcScopes", "roleName", "roleType", "tokenPolicies",
    "tokenTtl", "userClaim"
  ] and
  .spec.forProvider.backend == "oidc" and
  .spec.forProvider.roleName == "admin" and
  .spec.forProvider.roleType == "oidc" and
  .spec.forProvider.boundClaims == {
    "email": "${admin_email}",
    "groups": "devantler-tech:maintainers"
  } and
  ([.spec.forProvider.boundClaims[] | contains(",")] | any | not) and
  .spec.forProvider.boundAudiences == ["public-client"] and
  .spec.forProvider.allowedRedirectUris == [
    "https://vault.${domain}/ui/vault/auth/oidc/oidc/callback",
    "http://localhost:8250/oidc/callback"
  ] and
  .spec.forProvider.userClaim == "email" and
  .spec.forProvider.groupsClaim == "groups" and
  .spec.forProvider.oidcScopes == ["openid", "email", "profile", "groups"] and
  .spec.forProvider.tokenPolicies == ["vault-admin"] and
  .spec.forProvider.tokenTtl == 28800
' <<<"${role}" >/dev/null ||
  fail 'the OpenBao admin role must preserve every authorization field'

config="$(kubectl kustomize "${vault_config_dir}")" ||
  fail 'the OpenBao vault-config base must render'

yq eval -e '
  select(.kind == "ExternalSecret" and .metadata.name == "vault-config-oidc") |
  .metadata.namespace == "openbao" and
  .spec.target.name == "vault-config-oidc" and
  ([.spec.data[] | select(.secretKey == "dex-client-secret")] | length) == 1
' - <<<"${config}" >/dev/null ||
  fail 'the Dex client secret the oidc method reads must be synced into openbao'

yq eval -r '
  .spec.values.config.staticClients[] |
  select(.id == "public-client") |
  .redirectURIs[]
' "${dex_release}" | grep -Fx 'http://localhost:8250/oidc/callback' >/dev/null ||
  fail 'Dex public-client must register the OpenBao CLI localhost callback'

printf 'PASS: OpenBao OIDC admin access is bound to the configured maintainer identity\n'
