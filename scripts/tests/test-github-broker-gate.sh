#!/usr/bin/env bash
# Prove the GitHub token broker's caller gate (devantler-tech/monorepo ADR 0020)
# admits only allowed callers, and that nothing reaches octo-sts around it.
#
# 1. Static wiring: the Service and the network policy reach only the gate's
#    port, the gate forwards to octo-sts on the pod's loopback, GitHub's keys
#    are fetched over verified TLS, the cluster's public key is pinned, and the
#    set of allowed callers is exactly the devantler-tech organization and the
#    named platform workloads. Beyond these named rules, everything that
#    decides who reaches octo-sts is exactly what was last reviewed
#    (github-broker-gate.reviewed.json), so that a setting nobody thought of
#    cannot open a way around the gate.
# 2. Behaviour: runs the shipped config in the Deployment's own pinned Envoy,
#    with each issuer's key replaced by its own local test key and octo-sts by a
#    fixed "admitted" reply, then sends signed test tokens. Each way a caller
#    could get past the gate is refused, refusals happen before the rate
#    limit, and the rate limit stops an admitted caller in a loop.
set -euo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
dir="${root}/k8s/bases/infrastructure/github-credentials"
deployment="${dir}/runtime/broker/deployment.yaml"
# Under TMPDIR, so a local Docker VM that shares only the home folder can mount it.
work="$(mktemp -d "${TMPDIR:-/tmp}/github-broker-gate.XXXXXX")"
container=''
completed=0
# Stop Envoy, remove the work directory, and fail any exit that did not reach
# the final PASS.
cleanup() {
  if [[ -n "${container}" ]]; then
    docker rm -f "${container}" >/dev/null 2>&1 || true
  fi
  rm -rf "${work}"
  if [[ "${completed}" != 1 ]]; then
    printf 'FAIL: github-broker gate: aborted before completion\n' >&2
    exit 1
  fi
}
trap cleanup EXIT
# Print one failure reason and stop.
fail() {
  printf 'FAIL: github-broker gate: %s\n' "$1" >&2
  exit 1
}
for tool in curl docker jq kubectl openssl xxd yq; do
  command -v "${tool}" >/dev/null || fail "${tool} is required"
done

readonly issuer=https://token.actions.githubusercontent.com
readonly org_id=178524219
# shellcheck disable=SC2016 # the literal Flux variable, substituted at deploy time.
readonly platform_host='oidc.${domain}'
readonly workload=system:serviceaccount:kagent-credentials:github-token-refresher
readonly crossplane=system:serviceaccount:github-config:github-token-refresher
# The Claude lane's read-only token is retired: its refresher is no caller any more.
readonly retired_claude=system:serviceaccount:claude-credentials:github-token-refresher
readonly publisher=system:serviceaccount:observability:github-token-refresher
# The customer portal's web pods, by the account that only they can use (#8877).
readonly portal=system:serviceaccount:business-site:business-site-ses
# The engine's token refresher, not the engine itself (#8773).
readonly kturbine=system:serviceaccount:kturbine:github-token-refresher

# --- 1. Static wiring -------------------------------------------------------

yq '.data["envoy.yaml"]' "${dir}/runtime/broker/config-map-gate.yaml" >"${work}/shipped.yaml"
hcm='.static_resources.listeners[0].filter_chains[0].filters[0].typed_config'
filters="${hcm}.http_filters"

image="$(yq '.spec.template.spec.containers[] | select(.name == "gate") | .image' "${deployment}")"
[[ "${image}" =~ ^docker\.io/envoyproxy/envoy:[A-Za-z0-9._-]+@sha256:[0-9a-f]{64}$ ]] || fail "unexpected gate image: ${image}"
# This container holds both Apps' keys.
octo_image="$(yq '.spec.template.spec.containers[] | select(.name == "octo-sts") | .image' "${deployment}")"
[[ "${octo_image}" =~ ^ghcr\.io/octo-sts/app:[A-Za-z0-9._-]+@sha256:[0-9a-f]{64}$ ]] || fail "unexpected octo-sts image: ${octo_image}"
args="$(yq -o=json -I=0 '.spec.template.spec.containers[] | select(.name == "gate") | .args' "${deployment}")"
[[ "${args}" == '["--config-path","/etc/github-broker/gate/envoy.yaml","--log-level","warn"]' ]] ||
  fail "unexpected gate args: ${args}"
mount="$(yq '.spec.template.spec.containers[] | select(.name == "gate") | .volumeMounts[] | select(.mountPath == "/etc/github-broker/gate") | .name' "${deployment}")"
[[ "$(yq ".spec.template.spec.volumes[] | select(.name == \"${mount}\") | .configMap.name" "${deployment}")" == github-broker-gate ]] ||
  fail 'the gate does not mount the github-broker-gate ConfigMap'

gate_port="$(yq '.spec.template.spec.containers[] | select(.name == "gate") | .ports[] | select(.name == "gate") | .containerPort' "${deployment}")"
listener_port="$(yq '.static_resources.listeners[0].address.socket_address.port_value' "${work}/shipped.yaml")"
[[ "${gate_port}" == 8081 && "${listener_port}" == 8081 ]] ||
  fail "the gate container port (${gate_port}) and Envoy listener (${listener_port}) must both be 8081"
[[ "$(yq '.static_resources.listeners | length' "${work}/shipped.yaml")" == 1 ]] || fail 'the gate must have exactly one listener'
[[ "$(yq '.spec.ports | length' "${dir}/service.yaml")" == 1 && "$(yq '.spec.ports[0].targetPort' "${dir}/service.yaml")" == gate ]] ||
  fail 'the Service must target only the gate port'
ingress_ports="$(yq -o=json -I=0 '[.spec.ingress[].toPorts[].ports[].port]' "${dir}/cilium-network-policy.yaml")"
[[ "${ingress_ports}" == '["8081"]' ]] || fail "the network policy must admit only the gate's port, not ${ingress_ports}"
octo_port="$(yq '.spec.template.spec.containers[] | select(.name == "octo-sts") | .env[] | select(.name == "PORT") | .value' "${deployment}")"
upstream="$(yq -o=json -I=0 '.static_resources.clusters[] | select(.name == "octo_sts") | .load_assignment.endpoints[0].lb_endpoints[0].endpoint.address.socket_address' "${work}/shipped.yaml")"
[[ "${upstream}" == "{\"address\":\"127.0.0.1\",\"port_value\":${octo_port}}" ]] ||
  fail "the gate must forward to octo-sts (port ${octo_port}) on loopback, not ${upstream}"

[[ "$(yq -o=json -I=0 "[${filters}[].name]" "${work}/shipped.yaml")" == '["envoy.filters.http.jwt_authn","envoy.filters.http.rbac","envoy.filters.http.local_ratelimit","envoy.filters.http.router"]' ]] ||
  fail 'the filters must run in the order: verify the token, check the caller, rate-limit, route'

provider="${filters}[] | select(.name == \"envoy.filters.http.jwt_authn\") | .typed_config"
[[ "$(yq "${provider} | .providers | keys | join(\",\")" "${work}/shipped.yaml")" == github_actions,platform ]] ||
  fail 'the gate must trust exactly two token issuers, GitHub Actions and this cluster'
[[ "$(yq "${provider} | .providers.github_actions.issuer" "${work}/shipped.yaml")" == "${issuer}" ]] || fail 'the issuer is not GitHub Actions'
# shellcheck disable=SC2016 # the literal Flux variable, substituted at deploy time.
[[ "$(yq -o=json -I=0 "${provider} | .providers.github_actions.audiences" "${work}/shipped.yaml")" == '["sts.${domain}"]' ]] ||
  fail "the audience must be exactly the broker's own hostname"
[[ "$(yq "${provider} | .providers.github_actions.forward" "${work}/shipped.yaml")" == true ]] ||
  fail 'the gate must forward the token, so octo-sts verifies it again'
[[ "$(yq -o=json -I=0 "${provider} | .rules" "${work}/shipped.yaml")" == '[{"match":{"prefix":"/"},"requires":{"requires_any":{"requirements":[{"provider_name":"github_actions"},{"provider_name":"platform"}]}}}]' ]] ||
  fail 'every path must require a verified token'
# The cluster's provider, without its key: the pinned one is a public key alone.
# shellcheck disable=SC2016 # the literal Flux variable, substituted at deploy time.
[[ "$(yq -o=json -I=0 "${provider} | .providers.platform | del(.local_jwks)" "${work}/shipped.yaml" | jq -cS .)" == "$(jq -cnS --arg iss "https://${platform_host}" '{issuer: $iss, audiences: ["sts.${domain}"], require_expiration: true, max_lifetime: "3660s", from_headers: [{name: "Authorization", value_prefix: "Bearer "}], forward: true, payload_in_metadata: "platform"}')" ]] ||
  fail "the cluster's provider is not the reviewed one"
yq "${provider} | .providers.platform.local_jwks.inline_string" "${work}/shipped.yaml" >"${work}/pinned.json"
jq -e '(.keys | length) == 1 and all(.keys[]; (keys == ["alg", "e", "kid", "kty", "n", "use"]) and .kty == "RSA" and .alg == "RS256" and .use == "sig" and (.n | length) >= 342)' "${work}/pinned.json" >/dev/null ||
  fail "the pinned key is not exactly one public RSA signing key"
# octo-sts trusts the same two issuers, reaches them, and never a private address.
env_of() { yq ".spec.template.spec.containers[] | select(.name == \"octo-sts\") | .env[] | select(.name == \"$1\") | .value" "${deployment}"; }
[[ "$(env_of OCTOSTS_ALLOWED_ISSUERS)" == "${issuer},https://${platform_host}" ]] || fail 'octo-sts must accept exactly the two issuers'
[[ "$(env_of OCTOSTS_OIDC_BLOCK_PRIVATE_IPS)" == true ]] || fail 'octo-sts must not fetch keys from private addresses'
[[ "$(yq -o=json -I=0 '[.spec.egress[].toFQDNs[]?.matchName]' "${dir}/cilium-network-policy.yaml")" == "[\"api.github.com\",\"token.actions.githubusercontent.com\",\"${platform_host}\"]" ]] ||
  fail 'the broker may reach exactly GitHub and the two issuers'
[[ "$(yq "${provider} | .providers.github_actions.remote_jwks.http_uri.uri" "${work}/shipped.yaml")" == "${issuer}/.well-known/jwks" ]] ||
  fail "the gate must fetch GitHub's published signing keys"
tls='.static_resources.clusters[] | select(.name == "github_oidc") | .transport_socket.typed_config'
[[ "$(yq "${tls} | .sni" "${work}/shipped.yaml")" == token.actions.githubusercontent.com &&
"$(yq "${tls} | .common_tls_context.validation_context.trusted_ca.filename" "${work}/shipped.yaml")" == /etc/ssl/certs/ca-certificates.crt &&
"$(yq -o=json -I=0 "${tls} | .common_tls_context.validation_context.match_typed_subject_alt_names" "${work}/shipped.yaml")" == '[{"san_type":"DNS","matcher":{"exact":"token.actions.githubusercontent.com"}}]' ]] ||
  fail "GitHub's signing keys must be fetched over TLS verified for token.actions.githubusercontent.com"

rbac="${filters}[] | select(.name == \"envoy.filters.http.rbac\") | .typed_config.rules"
[[ "$(yq "${rbac} | .action" "${work}/shipped.yaml")" == ALLOW ]] || fail 'the caller check must be an allow list'
# Pin every matcher, issuer and exact subject.
allowed="$(yq -o=json -I=0 "[$rbac | .policies | to_entries[] | {\"policy\": .key, \"principals\": .value.principals}]" "$work/shipped.yaml" | jq -cS .)"
expected="$(jq -cnS --arg org "$org_id" --arg agent "$workload" \
  --arg crossplane "$crossplane" --arg publisher "$publisher" --arg portal "$portal" --arg kturbine "$kturbine" '
  def principal($issuer; $claim; $exact): {sourced_metadata:{
    metadata_source:"DYNAMIC",metadata_matcher:{
      filter:"envoy.filters.http.jwt_authn",path:[{key:$issuer},{key:$claim}],value:{string_match:{exact:$exact}}
    }
  }};
  [{policy:"devantler-tech-workflows",principals:[principal("github_actions";"repository_owner_id";$org)]},
   {policy:"platform-workloads",principals:([$agent,$crossplane,$publisher,$portal,$kturbine] | map(principal("platform";"sub";.)))}]
')"
[[ "$allowed" == "$expected" ]] || fail "the allowed callers changed: $allowed"

# reviewed <repository>: everything that decides who reaches octo-sts, as it is rendered for production, as
# one JSON document: every object in the broker's namespace or naming it, and the serving and
# operations Flux Kustomizations, as the cluster's own layer renders
# them. The gate's configuration is kept as text without its comment lines, since Flux and Envoy read the
# text and not what a parser makes of it. Of a rendered image the repository is kept, and whether it has a
# tag and a digest: those move on their own.
reviewed() {
  local apps broker flux
  apps="$(kubectl kustomize "$1/k8s/providers/hetzner/apps" | yq -o=json -I=0 '.' | jq -cs '[.[] | select(tostring | test("github-broker"))]')" || return 1
  broker="$(kubectl kustomize "$1/k8s/providers/hetzner/infrastructure/operations" |
    yq -o=json -I=0 '.' | jq -cs '[.[] | select(.metadata.namespace == "github-broker" or (tostring | test("github-broker")))]')" || return 1
  flux="$(kubectl kustomize "$1/k8s/clusters/prod" | yq -o=json -I=0 'select(.kind == "Kustomization" and (.metadata.name == "infrastructure-operations" or .metadata.name == "apps"))' | jq -cs '.')" || return 1
  # Require both roots and a nonempty broker package to make the comparison meaningful.
  jq -e 'length > 0' <<<"${broker}" >/dev/null || return 1
  jq -e 'map(.metadata.name) | sort == ["apps","infrastructure-operations"]' <<<"${flux}" >/dev/null || return 1
  jq -nS --argjson apps "${apps}" --argjson broker "${broker}" --argjson flux "${flux}" '
    def plain: if .kind == "ConfigMap" then .data |= map_values(split("\n") | map(select(test("^ *#") | not))) else . end
      | if .kind == "Deployment" then .spec.template.spec |= with_entries(if .key | test("ontainers$") then .value |= map(.image |= (tostring
          | sub(":[A-Za-z0-9._-]+@sha256:[0-9a-f]{64}$"; " by tag and digest"))) else . end) else . end;
    # When Coroot calls the broker slow decides nothing here either. Only that one annotation is left out.
    def objective: if .kind == "Deployment" then del(.metadata.annotations["coroot.com/slo-latency-threshold"]) else . end;
    # How the apps layer is timed and judged healthy decides nothing here.
    def timing: del(.spec.interval, .spec.timeout, .spec.retryInterval, .spec.dependsOn, .spec.healthChecks, .spec.healthCheckExprs, .spec.decryption);
    {apps: ($apps | map(plain) | sort_by(.kind, .metadata.name)),
     operations: ($broker | map(plain | objective) | sort_by(.kind, .metadata.name)),
     flux: ($flux | map(timing) | sort_by(.metadata.name))}'
}
# placeholders <repository>: every placeholder Flux would substitute in the broker's files, comments
# included, other than the domain. One with a default, or one spread over lines, could delete what is
# between its ends.
placeholders() {
  grep -rnE --exclude-dir=tokens --exclude-dir=crossplane '[$][{]' \
    "$1/k8s/bases/infrastructure/github-credentials" "$1/k8s/providers/hetzner/infrastructure/github-credentials" \
    "$1/k8s/providers/hetzner/infrastructure/operations" "$1/k8s/clusters/prod/flux-kustomization-infrastructure-operations.yaml" |
    sed 's/[$][{]domain[}]//g' | grep -E '[$][{]' || true
}
# named_elsewhere <repository>: the files outside the broker's own that name it, beyond the reviewed ones.
# The exact smoke-suite files are only used by a disposable runner. The suite's
# wiring check verifies that none of its resources resolve into the prod roots.
named_elsewhere() {
  grep -rl 'github-broker' "$1/k8s" | sed "s#^$1/##" |
    grep -vE '^k8s/bases/infrastructure/github-credentials/([^/]+$|runtime/broker/)' |
    grep -vFx -e k8s/providers/hetzner/infrastructure/github-credentials/kustomization.yaml -e k8s/clusters/prod/kustomization.yaml \
      -e k8s/clusters/prod/flux-kustomization-infrastructure-operations.yaml -e k8s/bases/infrastructure/openbao/config/job.yaml \
      -e k8s/bases/infrastructure/cluster-security-exceptions/github-broker-gate.yaml \
      -e k8s/bases/infrastructure/cluster-security-exceptions/kustomization.yaml \
      -e k8s/providers/hetzner/infrastructure/github-credentials/access/auth-backend-role.yaml \
      -e k8s/providers/hetzner/infrastructure/github-credentials/access/policy.yaml \
      -e k8s/bases/infrastructure/tests/github-broker/github-broker-smoke.sh \
      -e k8s/bases/infrastructure/tests/github-broker/kustomization.yaml \
      -e k8s/bases/infrastructure/tests/github-broker/service-account.yaml \
      -e k8s/bases/infrastructure/tests/github-broker/test-workflow.yaml || true
}
[[ -z "$(placeholders "${root}")" ]] || fail "the broker's files have a placeholder besides the domain: $(placeholders "${root}")"
[[ -z "$(named_elsewhere "${root}")" ]] || fail "another file names the broker: $(named_elsewhere "${root}")"
# Compared by content: the formatter lays the file out its own way.
golden="${root}/scripts/tests/github-broker-gate.reviewed.json"
jq -S '.' "${golden}" >"${work}/reviewed.json" || fail 'the reviewed document cannot be read'
reviewed "${root}" >"${work}/now.json" || fail 'the broker cannot be rendered'
if ! diff -u "${work}/reviewed.json" "${work}/now.json" >"${work}/reviewed.diff"; then
  cat "${work}/reviewed.diff" >&2
  fail "what decides who reaches octo-sts is not what was reviewed. Review each line above, then write it to ${golden#"${root}/"}"
fi
# Each of these opens a way around the gate that no named rule above looks for. It is refused by the
# reviewed document, by the placeholder rule or by the rule on who names the broker.
mkdir -p "${work}/loose"
cp -R "${root}/k8s" "${work}/loose/k8s"
loosenings=0
while IFS=$'\t' read -r file kind mutation; do
  case "${file}" in
    gate) path=k8s/bases/infrastructure/github-credentials/runtime/broker/config-map-gate.yaml ;;
    k8s/*) path="${file}" ;;
    *) path="k8s/bases/infrastructure/github-credentials/${file}" ;;
  esac
  [[ "${kind}" == new ]] || cp "${root}/${path}" "${work}/before"
  case "${kind}" in
    config)
      yq '.data["envoy.yaml"]' "${root}/${path}" | yq "${mutation}" >"${work}/loose.yaml"
      CONFIG="$(cat "${work}/loose.yaml")" yq -i '.data["envoy.yaml"] = strenv(CONFIG)' "${work}/loose/${path}"
      ;;
    object) yq -i "${mutation}" "${work}/loose/${path}" ;;
    text) perl -0pi -e "${mutation}" "${work}/loose/${path}" ;;
    append) printf '%b' "${mutation}" >>"${work}/loose/${path}" ;;
    new) printf '%b' "${mutation}" >"${work}/loose/${path}" ;;
    *) fail "unknown kind of loosening: ${kind}" ;;
  esac
  [[ "${kind}" == new ]] || ! cmp -s "${work}/before" "${work}/loose/${path}" || fail "the loosening changed nothing: ${file} ${mutation}"
  if [[ -z "$(placeholders "${work}/loose")" && -z "$(named_elsewhere "${work}/loose")" ]]; then
    # A loosening that only breaks the render would prove nothing.
    reviewed "${work}/loose" >"${work}/loose.json" || fail "the loosened broker does not render: ${file} ${mutation}"
    ! diff -q "${work}/reviewed.json" "${work}/loose.json" >/dev/null || fail "this would pass unreviewed: ${file} ${mutation}"
  fi
  if [[ "${kind}" == new ]]; then rm -f "${work:?}/loose/${path:?}"; else cp "${work}/before" "${work}/loose/${path}"; fi
  loosenings=$((loosenings + 1))
done <<'CASES'
gate	config	.static_resources.clusters[1].transport_socket.typed_config.common_tls_context.validation_context.trust_chain_verification = "ACCEPT_UNTRUSTED"
gate	config	.static_resources.listeners[0].default_filter_chain = {"filters": [{"name": "envoy.filters.network.tcp_proxy"}]}
gate	config	.static_resources.listeners[0].filter_chains += [{"filters": []}]
gate	config	.static_resources.listeners[0].filter_chains[0].filters[0].typed_config.route_config.virtual_hosts[0].routes |= [{"match": {"path": "/sts/exchange", "headers": [{"name": "x-open", "present_match": true}]}, "route": {"cluster": "octo_sts"}, "typed_per_filter_config": {"envoy.filters.http.jwt_authn": {"disabled": true}}}] + .
gate	config	del(.static_resources.listeners[0].filter_chains[0].filters[0].typed_config.route_config.virtual_hosts[0].routes[0].match.headers)
gate	config	del(.static_resources.listeners[0].filter_chains[0].filters[0].typed_config.route_config.virtual_hosts[0].routes[0].match.headers[1])
gate	config	.static_resources.listeners[0].filter_chains[0].filters[0].typed_config.route_config.request_headers_to_add = [{"header": {"key": "authorization", "value": "x"}}]
gate	config	.static_resources.listeners[0].filter_chains[0].filters[0].typed_config.http_filters[0].typed_config.bypass_cors_preflight = true
gate	config	.static_resources.listeners[0].filter_chains[0].filters[0].typed_config.http_filters[0].typed_config.providers.github_actions.from_params = ["token"]
gate	config	.static_resources.listeners[0].filter_chains[0].filters[0].typed_config.http_filters[1].typed_config.shadow_rules = {}
gate	config	.static_resources.clusters[0].load_assignment.endpoints[0].lb_endpoints += [{}]
gate	config	.static_resources.listeners[0].filter_chains[0].filters[0].typed_config.http_filters[0].typed_config.providers.platform.issuer = "https://issuer.example"
gate	config	del(.static_resources.listeners[0].filter_chains[0].filters[0].typed_config.http_filters[0].typed_config.providers.platform.max_lifetime)
gate	config	.static_resources.listeners[0].filter_chains[0].filters[0].typed_config.http_filters[0].typed_config.providers.platform.local_jwks.inline_string = "{}"
gate	config	.static_resources.listeners[0].filter_chains[0].filters[0].typed_config.http_filters[1].typed_config.rules.policies.platform-workloads.principals += [{"any": true}]
gate	config	.static_resources.clusters += [{"name": "platform_oidc"}]
gate	config	.admin = {"address": {"socket_address": {"address": "0.0.0.0", "port_value": 9901}}}
gate	config	.dynamic_resources = {}
gate	text	s/( +)transport_socket:/$1!ignore transport_socket:/
gate	text	s/( +)(- name: authorization\n)/$1# \x24{domain:=\n$1$2/; s/( +)(- name: grpc-metadata-authorization\n +present_match: false\n)/$1$2$1# }\n/
gate	text	s/( +)(- name: authorization\n)/$1# \x24{x:-\n$1$2/
gate	object	.metadata.name = "other"
gate	object	.metadata.annotations["kustomize.toolkit.fluxcd.io/ssa"] = "Ignore"
gate	object	.data["extra.yaml"] = "x"
runtime/broker/deployment.yaml	object	.spec.template.spec.containers[1].env += [{"name": "HTTPS_PROXY", "value": "http://proxy.example"}]
runtime/broker/deployment.yaml	object	.spec.template.spec.containers[1].envFrom = [{"configMapRef": {"name": "x"}}]
runtime/broker/deployment.yaml	object	.spec.template.spec.containers += [{"name": "extra"}]
runtime/broker/deployment.yaml	object	.spec.template.spec.initContainers = [{"name": "extra"}]
runtime/broker/deployment.yaml	object	.spec.template.spec.hostNetwork = true
runtime/broker/deployment.yaml	object	.spec.template.spec.containers[1].args = ["x"]
cilium-network-policy.yaml	object	.spec.egress[0].toFQDNs += [{"matchPattern": "*"}]
cilium-network-policy.yaml	object	.spec.ingress[0].fromEntities = ["all"]
cilium-network-policy.yaml	object	.spec.endpointSelector = {}
network-policy.yaml	object	.spec.policyTypes = ["Egress"]
service.yaml	object	.spec.type = "LoadBalancer"
service.yaml	object	.spec.ports += [{"name": "octo", "port": 8080, "targetPort": 8080}]
http-route.yaml	object	.spec.rules += [{"backendRefs": [{"name": "other", "port": 80}]}]
namespace.yaml	append	---\napiVersion: cilium.io/v2\nkind: CiliumNetworkPolicy\nmetadata: {name: open, namespace: github-broker}\nspec: {endpointSelector: {}, ingress: [{fromEntities: [all]}]}\n
pod-disruption-budget.yaml	append	---\napiVersion: v1\nkind: Service\nmetadata: {name: open, namespace: github-broker}\nspec: {ports: [{port: 8080}]}\n
service-account.yaml	append	---\napiVersion: rbac.authorization.k8s.io/v1\nkind: ClusterRoleBinding\nmetadata: {name: github-broker}\n
external-secret.yaml	object	.spec.data = []
secret-store.yaml	object	.spec.provider = {}
kustomization.yaml	object	.namePrefix = "x-"
kustomization.yaml	object	.labels = [{"pairs": {"a": "b"}}]
runtime/broker/kustomization.yaml	object	.images = [{"name": "ghcr.io/octo-sts/app", "newName": "ghcr.io/other/app", "newTag": "1.2.3"}]
runtime/broker/kustomization.yaml	object	.images = [{"name": "ghcr.io/octo-sts/app", "newTag": "0.14.4"}]
runtime/broker/kustomization.yaml	object	.images = [{"name": "docker.io/envoyproxy/envoy", "newName": "ghcr.io/other/envoy"}]
runtime/broker/kustomization.yaml	object	.commonAnnotations = {"a": "b"}
k8s/clusters/prod/kustomization.yaml	object	.patches += [{"target": {"kind": "Kustomization"}, "patch": "- op: add\n  path: /spec/images\n  value: [{name: ghcr.io/octo-sts/app, newName: ghcr.io/other/app}]"}]
k8s/clusters/base/flux-kustomization-apps-deploy.yaml	object	.spec.patches = [{"target": {"kind": "CiliumNetworkPolicy"}, "patch": "x"}]
k8s/clusters/base/flux-kustomization-apps-deploy.yaml	object	.spec.postBuild.substitute = {"domain": "example.com"}
k8s/providers/hetzner/infrastructure/github-credentials/kustomization.yaml	object	.patches += [{"target": {"kind": "CiliumNetworkPolicy", "name": "allow-github-broker"}, "patch": "- op: remove\n  path: /spec/egress"}]
k8s/clusters/prod/flux-kustomization-infrastructure-operations.yaml	object	.spec.patches = [{"patch": "x"}]
k8s/clusters/prod/flux-kustomization-infrastructure-operations.yaml	object	.spec.images = [{"name": "ghcr.io/octo-sts/app", "newName": "ghcr.io/other/app"}]
k8s/clusters/prod/flux-kustomization-infrastructure-operations.yaml	object	.spec.path = "elsewhere"
k8s/clusters/prod/flux-kustomization-infrastructure-operations.yaml	object	.spec.postBuild.substitute = {"domain": "example.com"}
k8s/providers/hetzner/infrastructure/open.yaml	new	kind: CiliumNetworkPolicy\nmetadata: {name: open, namespace: github-broker}\n
CASES
((loosenings == 57)) || fail "only ${loosenings} loosenings were tried"
for bad in ghcr.io/evil/app:latest ghcr.io/octo-sts/app:0.14.4 'ghcr.io/octo-sts/app@sha256:0000000000000000000000000000000000000000000000000000000000000000' ghcr.io/octo-sts/app-x:1@sha256:0000000000000000000000000000000000000000000000000000000000000000; do
  [[ ! "${bad}" =~ ^ghcr\.io/octo-sts/app:[A-Za-z0-9._-]+@sha256:[0-9a-f]{64}$ ]] || fail "this octo-sts image would pass: ${bad}"
done

# --- 2. Behaviour -------------------------------------------------------------

b64url() { openssl base64 -A | tr '+/' '-_' | tr -d '='; }
openssl genrsa -out "${work}/key.pem" 2048 2>/dev/null
openssl genrsa -out "${work}/other-key.pem" 2048 2>/dev/null
openssl genrsa -out "${work}/platform-key.pem" 2048 2>/dev/null
# jwks_of <key>: its published form. Both issuers use the same key id, so only the key tells them apart.
jwks_of() {
  jq -cn --arg n "$(openssl rsa -in "$1" -noout -modulus | cut -d= -f2 | xxd -r -p | b64url)" \
    '{keys: [{kty: "RSA", alg: "RS256", use: "sig", kid: "test", n: $n, e: "AQAB"}]}'
}
jwks="$(jwks_of "${work}/key.pem")"
platform_jwks="$(jwks_of "${work}/platform-key.pem")"

# token <key> <claims json>: a signed RS256 JWT with the test key id.
token() {
  local header claims signature
  header="$(printf '%s' '{"alg":"RS256","typ":"JWT","kid":"test"}' | b64url)"
  claims="$(printf '%s' "$2" | b64url)"
  signature="$(printf '%s' "${header}.${claims}" | openssl dgst -sha256 -sign "$1" | b64url)"
  printf '%s.%s.%s' "${header}" "${claims}" "${signature}"
}
now="$(date +%s)"
# claims <jq filter applied to a valid devantler-tech claim set>
claims() {
  jq -cn --arg iss "${issuer}" --arg owner "${org_id}" --argjson now "${now}" \
    "{iss: \$iss, aud: \"sts.example.test\", sub: \"repo:devantler-tech/platform:ref:refs/heads/main\", repository_owner_id: \$owner, iat: \$now, nbf: \$now, exp: (\$now + 300)} | $1"
}

# workload_claims <jq filter applied to the admitted workload's claim set>
workload_claims() {
  jq -cn --arg sub "${workload}" --argjson now "${now}" \
    "{iss: \"https://oidc.example.test\", aud: [\"sts.example.test\"], sub: \$sub, iat: \$now, nbf: \$now, exp: (\$now + 600), \"kubernetes.io\": {namespace: \"kagent-credentials\", serviceaccount: {name: \"github-token-refresher\"}}} | $1"
}

mkdir -p "${work}/config"
# shellcheck disable=SC2016 # ${domain} is the literal Flux variable the test fills in.
JWKS="${jwks}" PLATFORM_JWKS="${platform_jwks}" yq "
  (${provider} | .providers.platform.local_jwks) = {\"inline_string\": strenv(PLATFORM_JWKS)} |
  (${provider} | .providers.github_actions) |= (del(.remote_jwks) | .local_jwks = {\"inline_string\": strenv(JWKS)}) |
  (${hcm}.route_config.virtual_hosts[0].routes[] | select(.match.path == \"/sts/exchange\")) |=
    (del(.route) | .direct_response = {\"status\": 200, \"body\": {\"inline_string\": \"admitted\"}}) |
  del(.static_resources.clusters[] | select(.name == \"github_oidc\"))
" "${work}/shipped.yaml" | sed 's/\${domain}/example.test/g' >"${work}/config/envoy.yaml"
[[ "$(grep -c '"kid":"test"' "${work}/config/envoy.yaml")" == 2 && "$(grep -c 'local_jwks' "${work}/config/envoy.yaml")" == 2 ]] ||
  fail 'the test config did not swap in both local keys'
chmod -R a+rX "${work}/config"

# shellcheck source=/dev/null
source "${root}/scripts/tests/lib/pinned-download.shlib"
docker_download pull --quiet "${image}" >/dev/null || fail "${image} was not downloaded"
container="$(docker run --pull=never -d --read-only --cap-drop ALL --security-opt no-new-privileges -p 127.0.0.1::8081 \
  --mount "type=bind,src=${work}/config,dst=/etc/github-broker/gate,readonly" \
  "${image}" --config-path /etc/github-broker/gate/envoy.yaml --log-level warn)"
address="$(docker port "${container}" 8081/tcp | head -n 1)"
[[ -n "${address}" ]] || fail 'Envoy published no port'
base="http://${address}"
for _ in $(seq 1 60); do
  curl -s -o /dev/null "${base}/" && break
  sleep 0.5
done
curl -s -o /dev/null "${base}/" || fail "Envoy did not start: $(docker logs "${container}" 2>&1 | tail -c 800)"

exchange='/sts/exchange?scope=devantler-tech/platform&identity=test'
# expect <status> <reason> <message> <path> [curl args...]: the response has that
# status, and its body names that reason (empty: any), so two refusals with the
# same status are told apart by the rule that refused them.
expect() {
  local want="$1" reason="$2" message="$3" path="$4" got
  shift 4
  got="$(curl -s -o "${work}/body" -w '%{http_code}' "$@" "${base}${path}")"
  [[ "${got}" == "${want}" ]] || fail "${message}: expected HTTP ${want}, got ${got} ($(head -c 200 "${work}/body"))"
  [[ -z "${reason}" ]] || grep -Fq "${reason}" "${work}/body" || fail "${message}: refused for another reason: $(head -c 200 "${work}/body")"
}
bearer() { printf 'Authorization: Bearer %s' "$(token "${2:-${work}/key.pem}" "$(claims "$1")")"; }
workload_bearer() { printf 'Authorization: Bearer %s' "$(token "${2:-${work}/platform-key.pem}" "$(workload_claims "$1")")"; }

expect 200 admitted 'a devantler-tech workflow' "${exchange}" -H "$(bearer .)"
[[ "$(cat "${work}/body")" == admitted ]] || fail 'the admitted request did not reach the upstream'
expect 200 admitted 'a doubled slash still matches only after normalizing' '/sts//exchange?identity=test' -H "$(bearer .)"

expect 401 'Jwt is missing' 'no token' "${exchange}"
expect 401 'Jwt is missing' 'a token in the query string instead of the header' "${exchange}&access_token=$(token "${work}/key.pem" "$(claims .)")"
expect 401 'Jwt verification fails' 'a token signed by another key' "${exchange}" -H "$(bearer . "${work}/other-key.pem")"
expect 401 'Jwt issuer is not configured' 'another issuer' "${exchange}" -H "$(bearer '.iss = "https://issuer.example.com"')"
expect 403 'Audiences in Jwt are not allowed' 'another audience' "${exchange}" -H "$(bearer '.aud = "sts.other.example"')"
# shellcheck disable=SC2016 # $now is a jq variable, not a shell one.
expect 401 'Jwt is expired' 'an expired token' "${exchange}" -H "$(bearer '.exp = ($now - 3600) | .iat = ($now - 7200) | .nbf = ($now - 7200)')"
expect 401 'Jwt verification fails' 'a token without an expiry' "${exchange}" -H "$(bearer 'del(.exp)')"
expect 403 'RBAC: access denied' 'another organization' "${exchange}" -H "$(bearer '.repository_owner_id = "1"')"
expect 403 'RBAC: access denied' 'no organization claim' "${exchange}" -H "$(bearer 'del(.repository_owner_id)')"
expect 403 'RBAC: access denied' 'the organization ID as a number, not a string' "${exchange}" -H "$(bearer ".repository_owner_id = ${org_id}")"
expect 403 'RBAC: access denied' 'an organization ID with a suffix' "${exchange}" -H "$(bearer ".repository_owner_id = \"${org_id}0\"")"
expect 404 '' 'an admitted caller on any other path' '/' -H "$(bearer .)"
# octo-sts must see the verified token and no other. Every other shape of the header is refused, whether
# the token check or the route does it.
good="$(token "${work}/key.pem" "$(claims .)")"
foreign="$(token "${work}/other-key.pem" "$(claims '.repository_owner_id = "1"')")"
# only <message> [curl args...]: the request is refused and did not reach octo-sts.
only() {
  local message="$1" got
  shift
  got="$(curl -s -o "${work}/body" -w '%{http_code}' "$@" "${base}${exchange}")"
  [[ "${got}" =~ ^4[0-9][0-9]$ ]] || fail "${message}: expected a refusal, got HTTP ${got} ($(head -c 200 "${work}/body"))"
  ! grep -Fq admitted "${work}/body" || fail "${message}: it reached octo-sts"
}
for shape in "x Bearer ${good}" "Basic x Bearer ${good}" $'x\tBearer '"${good}" $'\x80Bearer '"${good}" \
  $'x\xc3\xa9 Bearer '"${good}" "Bearer ${good} x" "Bearer ${good}"$'\tx' "Bearer ${good}"$'\x80' "Bearer ${good}," \
  "Bearer ${good},Bearer ${foreign}" "Bearer ${good}, Bearer ${good}" "Bearer  ${good}" "bearer ${good}" "BEARER ${good}" \
  "Bearer ${good}=" "Bearer ${good}.x" "Bearer Bearer ${good}" "Bearer ${foreign} Bearer ${good}" "${good}"; do
  only "the header '${shape//${good}/TOKEN}'" -H "Authorization: ${shape}"
  only "the header '${shape//${good}/TOKEN}' beside another credential header" \
    -H "Authorization: ${shape}" -H "Grpc-Metadata-Authorization: Bearer ${foreign}"
done
only 'two Authorization headers' -H "Authorization: Bearer ${good}" -H "Authorization: Bearer ${foreign}"
only 'two Authorization headers, the other way round' -H "Authorization: Bearer ${foreign}" -H "Authorization: Bearer ${good}"
for name in Grpc-Metadata-Authorization grpc-metadata-authorization GRPC-METADATA-AUTHORIZATION; do
  only "the good token beside ${name}" -H "Authorization: Bearer ${good}" -H "${name}: Bearer ${foreign}"
  only "the good token beside an empty ${name}" -H "Authorization: Bearer ${good}" -H "${name};"
done
expect 200 admitted 'the good token on its own' "${exchange}" -H "Authorization: Bearer ${good}"
expect 400 '' 'an escaped slash' '/sts%2Fexchange' -H "$(bearer .)"

# Platform workloads: only the named subject, only with the cluster's own key.
expect 200 admitted "the alert publisher's dedicated refresher" "$exchange" -H "$(workload_bearer ".sub = \"$publisher\"")"
expect 200 admitted "the customer portal's pods" "$exchange" -H "$(workload_bearer ".sub = \"$portal\"")"
expect 403 'RBAC: access denied' "the account that releases the portal" "$exchange" -H "$(workload_bearer '.sub = "system:serviceaccount:business-site:business-site"')"
expect 200 admitted "KTurbine's token refresher" "$exchange" -H "$(workload_bearer ".sub = \"$kturbine\"")"
expect 403 'RBAC: access denied' "KTurbine's engine" "$exchange" -H "$(workload_bearer '.sub = "system:serviceaccount:kturbine:kturbine"')"
expect 403 'RBAC: access denied' "the mail alert detector's service account" "$exchange" -H "$(workload_bearer '.sub = "system:serviceaccount:observability:cronjob-failure-alert"')"
expect 200 admitted 'the named platform workload' "${exchange}" -H "$(workload_bearer .)"
expect 200 admitted "Crossplane's named workload" "${exchange}" -H "$(workload_bearer ".sub = \"${crossplane}\"")"
expect 403 'RBAC: access denied' "the retired Claude lane's workload" "${exchange}" -H "$(workload_bearer ".sub = \"${retired_claude}\"")"
expect 403 'RBAC: access denied' "another service account in Crossplane's namespace" "${exchange}" -H "$(workload_bearer '.sub = "system:serviceaccount:github-config:github-config"')"
expect 403 'RBAC: access denied' "Crossplane's workload with a suffix" "${exchange}" -H "$(workload_bearer ".sub = \"${crossplane}-x\"")"
expect 403 'RBAC: access denied' 'another service account in the same namespace' "${exchange}" -H "$(workload_bearer '.sub = "system:serviceaccount:kagent-credentials:default"')"
expect 403 'RBAC: access denied' 'the same name in the agents'"'"' own namespace' "${exchange}" -H "$(workload_bearer '.sub = "system:serviceaccount:agentic-engineer:github-token-refresher"')"
expect 403 'RBAC: access denied' 'the named subject with a suffix' "${exchange}" -H "$(workload_bearer '.sub += "-x"')"
expect 403 'RBAC: access denied' 'the named subject in another case' "${exchange}" -H "$(workload_bearer '.sub |= ascii_upcase')"
expect 401 'is not a string' 'the named subject in a list' "${exchange}" -H "$(workload_bearer '.sub = [.sub]')"
expect 403 'RBAC: access denied' 'a cluster token without a subject' "${exchange}" -H "$(workload_bearer 'del(.sub)')"
expect 403 'RBAC: access denied' 'the named workload only in other claims' "${exchange}" -H "$(workload_bearer '.azp = .sub | .sub = "system:serviceaccount:x:y"')"
expect 403 'RBAC: access denied' 'a cluster token that claims the organization' "${exchange}" -H "$(workload_bearer ".sub = \"system:serviceaccount:x:y\" | .repository_owner_id = \"${org_id}\"")"
expect 403 'RBAC: access denied' 'a GitHub token that claims the workload' "${exchange}" -H "$(bearer ".sub = \"${workload}\" | .repository_owner_id = \"1\"")"
expect 401 'Jwt verification fails' "a cluster token signed with GitHub's key" "${exchange}" -H "$(workload_bearer . "${work}/key.pem")"
expect 401 'Jwt verification fails' "a GitHub token signed with the cluster's key" "${exchange}" -H "$(bearer . "${work}/platform-key.pem")"
expect 401 'Jwt issuer is not configured' "a token from the cluster's former issuer" "${exchange}" -H "$(workload_bearer '.iss = "https://192.0.2.1:6443"')"
expect 401 'Jwt issuer is not configured' 'the issuer with a trailing slash' "${exchange}" -H "$(workload_bearer '.iss += "/"')"
expect 403 'Audiences in Jwt are not allowed' "the API server's audience" "${exchange}" -H "$(workload_bearer '.aud = ["https://192.0.2.1:6443"]')"
# shellcheck disable=SC2016 # $now is a jq variable, not a shell one.
expect 401 'Jwt is expired' 'an expired cluster token' "${exchange}" -H "$(workload_bearer '.exp = ($now - 3600) | .iat = ($now - 7200) | .nbf = ($now - 7200)')"
expect 401 'Jwt verification fails' 'a cluster token without an expiry' "${exchange}" -H "$(workload_bearer 'del(.exp)')"
# shellcheck disable=SC2016 # $now is a jq variable, not a shell one.
expect 200 admitted 'a fresh one-hour cluster token from a clock half a minute ahead' "${exchange}" -H "$(workload_bearer '.exp = ($now + 3630) | .iat = ($now + 30) | .nbf = ($now + 30)')"
for life in 3800 7200 86400 31536000 3153600000; do
  # shellcheck disable=SC2016 # $now is a jq variable, not a shell one.
  only "a cluster token that lasts ${life} s" -H "$(workload_bearer '.exp = ($now + '"${life}"')')"
  # shellcheck disable=SC2016
  only "a cluster token that lasts ${life} s, issued earlier" -H "$(workload_bearer '.exp = ($now + '"${life}"') | .iat = ($now - 3000) | .nbf = ($now - 3000)')"
done
only 'the named workload behind a malformed header' -H "Authorization: x Bearer $(token "${work}/platform-key.pem" "$(workload_claims .)")"
only "the named workload's token beside another credential header" -H "$(workload_bearer .)" -H "Grpc-Metadata-Authorization: Bearer ${foreign}"
only "a devantler-tech workflow's token beside the named workload's" -H "$(bearer .)" -H "$(workload_bearer .)"
only "the named workload's token beside a devantler-tech workflow's" -H "$(workload_bearer .)" -H "$(bearer .)"
expect 404 '' 'the named workload on any other path' '/' -H "$(workload_bearer .)"

# The admitted budget runs out within the minute, and refusals neither spend it
# nor get past it: they are refused before the rate limit.
limited=0
for _ in $(seq 1 70); do
  code="$(curl -s -o /dev/null -w '%{http_code}' -H "$(bearer .)" "${base}${exchange}")"
  if [[ "${code}" == 429 ]]; then
    limited=1
    break
  fi
  [[ "${code}" == 200 ]] || fail "an admitted request got HTTP ${code} before the limit"
done
[[ "${limited}" == 1 ]] || fail 'an admitted caller in a loop was never rate-limited'
expect 403 'RBAC: access denied' 'another organization, after the budget is spent' "${exchange}" -H "$(bearer '.repository_owner_id = "1"')"
expect 401 'Jwt is missing' 'no token, after the budget is spent' "${exchange}"

grep -Fq 'bash scripts/tests/test-github-broker-gate.sh' "${root}/.github/workflows/ci.yaml" ||
  fail 'CI does not run this test'

completed=1
printf 'github-broker gate: PASS\n'
