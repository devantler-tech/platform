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
readonly tenant_stage_dir="${root_dir}/k8s/providers/hetzner/infrastructure/tenants"
readonly services_stage_dir="${root_dir}/k8s/providers/hetzner/infrastructure/services"
readonly operations_stage_dir="${root_dir}/k8s/providers/hetzner/infrastructure/operations"
readonly broker_access_dir="${root_dir}/k8s/providers/hetzner/infrastructure/github-credentials/access"
readonly replacement_access_dir="${root_dir}/k8s/providers/hetzner/infrastructure/openbao/replacement-observer"
readonly openbao_tenant_dir="${root_dir}/k8s/bases/infrastructure/tenants/openbao"
readonly openbao_provider_dir="${root_dir}/k8s/bases/infrastructure/openbao/provider-config"
readonly stalwart_access_dir="${root_dir}/k8s/bases/infrastructure/stalwart/access"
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
tenants="$(kubectl kustomize "${openbao_tenant_dir}")" ||
  fail 'the OpenBao tenant bundle must render'
provider="$(kubectl kustomize "${openbao_provider_dir}")" ||
  fail 'the platform OpenBao ProviderConfig must render'
mail="$(kubectl kustomize "${stalwart_access_dir}")" ||
  fail 'the OpenBao mail access bundle must render'
broker="$(kubectl kustomize "${broker_access_dir}")" ||
  fail 'the OpenBao broker access bundle must render'
replacement="$(kubectl kustomize "${replacement_access_dir}")" ||
  fail 'the OpenBao replacement observer access bundle must render'

# Require each bundle in its own rendered Flux stage, with unique identities.
vault_documents() {
  yq eval -N '
    select(.apiVersion | test("^([a-z0-9-]+\.)?vault\.(m\.)?upbound\.io/")) |
    (.apiVersion | split("/")[0]) + "|" + .kind + "|" + .metadata.namespace + "|" + .metadata.name
  ' - | LC_ALL=C sort
}
apps_vault="$(kubectl kustomize "${hetzner_apps_dir}" | vault_documents)" ||
  fail 'the hetzner apps layer must render'
tenant_vault="$(kubectl kustomize "${tenant_stage_dir}" | vault_documents)" ||
  fail 'the infrastructure tenants layer must render'
services_vault="$(kubectl kustomize "${services_stage_dir}" | vault_documents)" ||
  fail 'the infrastructure services layer must render'
operations_vault="$(kubectl kustomize "${operations_stage_dir}" | vault_documents)" ||
  fail 'the infrastructure operations layer must render'
expected_services="$(printf '%s\n---\n%s\n' "${provider}" "${mail}" | vault_documents)"
expected_operations="$(printf '%s\n---\n%s\n' "${broker}" "${replacement}" | vault_documents)"
[[ -n "${apps_vault}" && "${apps_vault}" == "$(vault_documents <<<"${apps}")" ]] ||
  fail 'the apps layer must deploy the OpenBao apps bundle'
[[ -n "${tenant_vault}" && "${tenant_vault}" == "$(vault_documents <<<"${tenants}")" ]] ||
  fail 'the infrastructure tenants layer must own the tenant OpenBao bundle'
[[ -n "${services_vault}" && "${services_vault}" == "${expected_services}" ]] ||
  fail 'the infrastructure services layer must own the platform ProviderConfig and mail access'
[[ -n "${operations_vault}" && "${operations_vault}" == "${expected_operations}" ]] ||
  fail 'the infrastructure operations layer must own the broker and replacement observer OpenBao bundles'
[[ -z "$(printf '%s\n' "${apps_vault}" "${tenant_vault}" "${services_vault}" "${operations_vault}" | LC_ALL=C sort | uniq -d)" ]] ||
  fail 'a managed OpenBao object appears in more than one Flux layer'

# Search the source as well, including provider objects in List manifests.
declared="$(cd "${root_dir}" && grep -rlE "apiVersion[\"']?:[[:space:]]*[\"']?([a-z0-9-]+\.)?vault\.(m\.)?upbound\.io/" k8s)" ||
  fail 'the search under k8s/ for provider-vault kinds must find the OpenBao bundles'
while IFS= read -r candidate; do
  case "${candidate}" in
    k8s/providers/hetzner/apps/openbao/* | \
      k8s/bases/infrastructure/openbao/infrastructure-access/* | \
      k8s/bases/infrastructure/openbao/provider-config/* | \
      k8s/providers/hetzner/infrastructure/github-credentials/access/auth-backend-role.yaml | \
      k8s/providers/hetzner/infrastructure/github-credentials/access/policy.yaml | \
      k8s/providers/hetzner/infrastructure/openbao/replacement-observer/auth-backend-role.yaml | \
      k8s/providers/hetzner/infrastructure/openbao/replacement-observer/policy.yaml | \
      k8s/bases/infrastructure/stalwart/access/*) continue ;;
  esac
  # References in the Flux health checks have no resource metadata.
  objects="$(yq eval -N '
    .. | select(tag == "!!map" and has("metadata") and
      (.apiVersion | test("^([a-z0-9-]+\.)?vault\.(m\.)?upbound\.io/"))) | .kind
  ' "${root_dir}/${candidate}")" || fail "cannot read ${candidate}"
  [[ -z "${objects//[$'\r\n\t ']/}" ]] || fail "provider-vault object declared outside the OpenBao bundles: ${candidate}"
done <<<"${declared}"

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

# Allow the two human sign-in objects and the dedicated Flux workload mount and
# role. The human admin role is still the sole issuer of `vault-admin`.
jq -e -s '
  ([.[] | select(.apiVersion | startswith("jwt.vault.m.upbound.io/")) |
    .kind + "/" + .metadata.namespace + "/" + .metadata.name] | sort) == [
      "AuthBackend/openbao/flux-sops",
      "AuthBackend/openbao/oidc",
      "AuthBackendRole/openbao/admin",
      "AuthBackendRole/openbao/flux-system-flux-sops-canary"
    ] and
  ([.[] | select([.spec.forProvider.tokenPolicies[]?, .spec.initProvider.tokenPolicies[]?] | index("vault-admin"))]
    | map(.kind + "/" + .metadata.namespace + "/" + .metadata.name)) == ["AuthBackendRole/openbao/admin"]
' < <(printf '%s\n---\n%s\n---\n%s\n---\n%s\n---\n%s\n---\n%s\n' "${apps}" "${tenants}" "${provider}" "${mail}" "${broker}" "${replacement}" |
  yq eval -o=json -I=0 '.' -) >/dev/null ||
  fail 'JWT sign-in must use the approved inventory, with vault-admin reserved for the human admin role'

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
