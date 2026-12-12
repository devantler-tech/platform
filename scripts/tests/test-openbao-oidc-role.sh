#!/usr/bin/env bash

# The maintainer's sign-in to OpenBao through Dex is two Crossplane managed
# resources in providers/hetzner/apps/openbao/ (monorepo#5328): the `oidc`
# method and its `admin` role. This contract pins every field that decides
# who may sign in as `vault-admin`, and the Dex client both sides name.

set -euo pipefail

root_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
readonly root_dir
readonly hetzner_apps_dir="${root_dir}/k8s/providers/hetzner/apps"
readonly openbao_apps_dir="${hetzner_apps_dir}/openbao"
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

# OpenBao's configuration lives only in apps/openbao, where the checks below
# and the provider's grant read it. Any other directory of the apps layer
# could otherwise declare a sign-in role this contract never sees.
vault_documents() {
  yq eval -N '
    select(.apiVersion | test("^([a-z0-9-]+\.)?vault\.(m\.)?upbound\.io/")) |
    .apiVersion + "|" + .kind + "|" + .metadata.namespace + "|" + .metadata.name
  ' - | LC_ALL=C sort
}
layer_vault="$(kubectl kustomize "${hetzner_apps_dir}" | vault_documents)" ||
  fail 'the hetzner apps layer must render'
openbao_vault="$(vault_documents <<<"${apps}")"
[[ -n "${openbao_vault}" && "${layer_vault}" == "${openbao_vault}" ]] ||
  fail 'OpenBao configuration must be declared only in providers/hetzner/apps/openbao'

# The same holds for every other Flux layer: no manifest under k8s/ outside
# apps/openbao declares a provider-vault kind, quoted, indented in a List or
# not. grep fails closed: a read error exits 2, and finding nothing at all
# means the search itself is wrong.
declared="$(cd "${root_dir}" && grep -rlE "apiVersion[\"']?:[[:space:]]*[\"']?([a-z0-9-]+\.)?vault\.(m\.)?upbound\.io/" k8s)" ||
  fail 'the search under k8s/ for provider-vault kinds must find apps/openbao'
grep -q '^k8s/providers/hetzner/apps/openbao/' <<<"${declared}" ||
  fail 'the search under k8s/ for provider-vault kinds must find apps/openbao'
stray="$(grep -v '^k8s/providers/hetzner/apps/openbao/' <<<"${declared}" || true)"
[[ -z "${stray}" ]] ||
  fail "OpenBao configuration must be declared only in providers/hetzner/apps/openbao: ${stray//$'\n'/, }"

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

# These two are the only sign-in objects in the jwt group, and the admin role
# is the only object that hands out `vault-admin`.
jq -e -s '
  ([.[] | select(.apiVersion | startswith("jwt.vault.m.upbound.io/"))] | length) == 2 and
  ([.[] | select([.spec.forProvider.tokenPolicies[]?, .spec.initProvider.tokenPolicies[]?] | index("vault-admin"))]
    | map(.kind + "/" + .metadata.name)) == ["AuthBackendRole/admin"]
' < <(yq eval -o=json -I=0 '.' - <<<"${apps}") >/dev/null ||
  fail 'only the oidc method and its admin role may sign anyone in as vault-admin'

# Each object's spec is pinned as an exact set, down to every field of
# forProvider, so a field this contract does not name fails it rather than
# passing unread: a token period that renews `vault-admin` without end, a glob
# bound-claims type, a CIDR binding, or any of them in `initProvider`, which
# the provider writes on create and never compares afterwards.
spec_frame='
  (.spec | keys) == ["forProvider", "managementPolicies", "providerConfigRef"] and
  .spec.managementPolicies == ["Observe", "Create", "Update", "LateInitialize"] and
  .spec.providerConfigRef == {"kind": "ProviderConfig", "name": "default"}
'

jq -e "${spec_frame}"' and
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

# Without disableBoundClaimsParsing the provider splits a bound claim at
# commas, so a comma in the substituted email would accept a second address.
jq -e "${spec_frame}"' and
  .metadata.namespace == "openbao" and
  .metadata.annotations["crossplane.io/external-name"] == "auth/oidc/role/admin" and
  (.spec.forProvider | keys) == [
    "allowedRedirectUris", "backend", "boundAudiences", "boundClaims",
    "disableBoundClaimsParsing", "groupsClaim", "oidcScopes", "roleName",
    "roleType", "tokenPolicies", "tokenTtl", "userClaim"
  ] and
  .spec.forProvider.backend == "oidc" and
  .spec.forProvider.roleName == "admin" and
  .spec.forProvider.roleType == "oidc" and
  .spec.forProvider.boundClaims == {
    "email": "${admin_email}",
    "groups": "devantler-tech:maintainers"
  } and
  .spec.forProvider.disableBoundClaimsParsing == true and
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
