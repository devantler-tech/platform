#!/usr/bin/env bash
# Prove the GitHub token broker's caller gate (devantler-tech/monorepo ADR 0020)
# admits only allowed callers, and that nothing reaches octo-sts around it.
#
# 1. Static wiring: the Service and the network policy reach only the gate's
#    port, the gate forwards to octo-sts on the pod's loopback, both issuers'
#    keys are fetched over verified TLS, and the set of allowed callers is
#    exactly the devantler-tech organization and the named platform workloads.
# 2. Behaviour: runs the shipped config in the Deployment's own pinned Envoy,
#    with each issuer's key fetch replaced by its own local test key and octo-sts
#    by a fixed "admitted" reply, then sends signed test tokens. Each way a caller
#    could get past the gate is refused, refusals happen before the rate
#    limit, and the rate limit stops an admitted caller in a loop. Last, while
#    the cluster's keys cannot be fetched, GitHub's callers still pass.
set -euo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
dir="${root}/k8s/providers/hetzner/apps/github-broker"
deployment="${dir}/server/deployment.yaml"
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
for tool in curl docker jq openssl xxd yq; do
  command -v "${tool}" >/dev/null || fail "${tool} is required"
done

readonly issuer=https://token.actions.githubusercontent.com
readonly org_id=178524219
# shellcheck disable=SC2016 # the literal Flux variable, substituted at deploy time.
readonly platform_host='oidc.${domain}'
readonly workload=system:serviceaccount:kagent-credentials:github-token-refresher

# --- 1. Static wiring -------------------------------------------------------

yq '.data["envoy.yaml"]' "${dir}/server/config-map-gate.yaml" >"${work}/shipped.yaml"
hcm='.static_resources.listeners[0].filter_chains[0].filters[0].typed_config'
filters="${hcm}.http_filters"

image="$(yq '.spec.template.spec.containers[] | select(.name == "gate") | .image' "${deployment}")"
[[ "${image}" == docker.io/envoyproxy/envoy:*@sha256:* ]] || fail "unexpected gate image: ${image}"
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
# check_provider <name> <issuer> <keys address> <cluster> <host>: the whole provider, and where its keys come from.
check_provider() {
  local got tls="del(.x) | .static_resources.clusters[] | select(.name == \"$4\")"
  # shellcheck disable=SC2016 # the literal Flux variable, substituted at deploy time.
  got="$(yq -o=json -I=0 "${provider} | .providers.$1 | del(.remote_jwks.cache_duration, .remote_jwks.async_fetch, .remote_jwks.retry_policy, .remote_jwks.http_uri.timeout)" "${work}/shipped.yaml" | jq -cS .)"
  # shellcheck disable=SC2016
  [[ "${got}" == "$(jq -cnS --arg iss "$2" --arg uri "$3" --arg cluster "$4" --arg name "$1" '{issuer: $iss, audiences: ["sts.${domain}"], require_expiration: true, from_headers: [{name: "Authorization", value_prefix: "Bearer "}], forward: true, payload_in_metadata: $name, remote_jwks: {http_uri: {uri: $uri, cluster: $cluster}}}')" ]] ||
    fail "the $1 provider is not the reviewed one: ${got}"
  [[ "$(yq "${tls} | .load_assignment.endpoints[0].lb_endpoints[0].endpoint.address.socket_address.address" "${work}/shipped.yaml")" == "$5" ]] ||
    fail "the $1 keys are not fetched from $5"
  tls="${tls} | .transport_socket.typed_config"
  [[ "$(yq "${tls} | .sni" "${work}/shipped.yaml")" == "$5" &&
  "$(yq "${tls} | .common_tls_context.validation_context.trusted_ca.filename" "${work}/shipped.yaml")" == /etc/ssl/certs/ca-certificates.crt &&
  "$(yq -o=json -I=0 "${tls} | .common_tls_context.validation_context.match_typed_subject_alt_names" "${work}/shipped.yaml")" == "[{\"san_type\":\"DNS\",\"matcher\":{\"exact\":\"$5\"}}]" ]] ||
    fail "the $1 signing keys must be fetched over TLS verified for $5"
}
check_provider github_actions "${issuer}" "${issuer}/.well-known/jwks" github_oidc token.actions.githubusercontent.com
check_provider platform "https://${platform_host}" "https://${platform_host}/openid/v1/jwks" platform_oidc "${platform_host}"
[[ "$(yq "${provider} | .providers.platform.remote_jwks.async_fetch.fast_listener" "${work}/shipped.yaml")" == true ]] ||
  fail "the cluster's keys must not hold up the listener that serves GitHub's callers"
[[ "$(yq -o=json -I=0 "${provider} | .rules" "${work}/shipped.yaml")" == '[{"match":{"prefix":"/"},"requires":{"requires_any":{"requirements":[{"provider_name":"github_actions"},{"provider_name":"platform"}]}}}]' ]] ||
  fail 'every path must require a verified token'
# octo-sts trusts the same two issuers, reaches them, and never a private address.
env_of() { yq ".spec.template.spec.containers[] | select(.name == \"octo-sts\") | .env[] | select(.name == \"$1\") | .value" "${deployment}"; }
[[ "$(env_of OCTOSTS_ALLOWED_ISSUERS)" == "${issuer},https://${platform_host}" ]] || fail 'octo-sts must accept exactly the two issuers'
[[ "$(env_of OCTOSTS_OIDC_BLOCK_PRIVATE_IPS)" == true ]] || fail 'octo-sts must not fetch keys from private addresses'
[[ "$(yq -o=json -I=0 '[.spec.egress[].toFQDNs[]?.matchName]' "${dir}/cilium-network-policy.yaml")" == "[\"api.github.com\",\"token.actions.githubusercontent.com\",\"${platform_host}\"]" ]] ||
  fail 'the broker may reach exactly GitHub and the two issuers'
[[ "$(yq -o=json -I=0 '[.spec.egress[] | keys | .[] | select(. != "toPorts")] | unique' "${dir}/cilium-network-policy.yaml")" == '["toFQDNs","toEndpoints"]' ]] ||
  fail 'the broker has another way out'

rbac="${filters}[] | select(.name == \"envoy.filters.http.rbac\") | .typed_config.rules"
[[ "$(yq "${rbac} | .action" "${work}/shipped.yaml")" == ALLOW ]] || fail 'the caller check must be an allow list'
# The full set of allowed callers. Adding one changes this line on purpose.
allowed="$(yq -o=json -I=0 "[${rbac} | .policies | to_entries[] | {\"policy\": .key, \"principals\": .value.principals}]" "${work}/shipped.yaml")"
[[ "${allowed}" == "[{\"policy\":\"devantler-tech-workflows\",\"principals\":[{\"sourced_metadata\":{\"metadata_source\":\"DYNAMIC\",\"metadata_matcher\":{\"filter\":\"envoy.filters.http.jwt_authn\",\"path\":[{\"key\":\"github_actions\"},{\"key\":\"repository_owner_id\"}],\"value\":{\"string_match\":{\"exact\":\"${org_id}\"}}}}}]},{\"policy\":\"platform-workloads\",\"principals\":[{\"sourced_metadata\":{\"metadata_source\":\"DYNAMIC\",\"metadata_matcher\":{\"filter\":\"envoy.filters.http.jwt_authn\",\"path\":[{\"key\":\"platform\"},{\"key\":\"sub\"}],\"value\":{\"string_match\":{\"exact\":\"${workload}\"}}}}}]}]" ]] ||
  fail "the allowed callers changed: ${allowed}"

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

mkdir -p "${work}/config" "${work}/offline"
# The second config keeps the cluster's real key fetch: example.test never resolves.
# shellcheck disable=SC2016 # ${domain} is the literal Flux variable the test fills in.
JWKS="${jwks}" yq "
  (${provider} | .providers.github_actions) |= (del(.remote_jwks) | .local_jwks = {\"inline_string\": strenv(JWKS)}) |
  (${hcm}.route_config.virtual_hosts[0].routes[] | select(.match.path == \"/sts/exchange\")) |=
    (del(.route) | .direct_response = {\"status\": 200, \"body\": {\"inline_string\": \"admitted\"}}) |
  del(.static_resources.clusters[] | select(.name == \"github_oidc\"))
" "${work}/shipped.yaml" | sed 's/\${domain}/example.test/g' >"${work}/offline/envoy.yaml"
grep -q 'https://oidc.example.test/openid/v1/jwks' "${work}/offline/envoy.yaml" || fail 'the offline config lost the key fetch'
# shellcheck disable=SC2016 # ${domain} is the literal Flux variable the test fills in.
JWKS="${jwks}" PLATFORM_JWKS="${platform_jwks}" yq "
  (${provider} | .providers.platform) |= (del(.remote_jwks) | .local_jwks = {\"inline_string\": strenv(PLATFORM_JWKS)}) |
  (${provider} | .providers.github_actions) |= (del(.remote_jwks) | .local_jwks = {\"inline_string\": strenv(JWKS)}) |
  (${hcm}.route_config.virtual_hosts[0].routes[] | select(.match.path == \"/sts/exchange\")) |=
    (del(.route) | .direct_response = {\"status\": 200, \"body\": {\"inline_string\": \"admitted\"}}) |
  del(.static_resources.clusters[] | select(.name == \"github_oidc\" or .name == \"platform_oidc\"))
" "${work}/shipped.yaml" | sed 's/\${domain}/example.test/g' >"${work}/config/envoy.yaml"
[[ "$(grep -c 'local_jwks' "${work}/config/envoy.yaml")" == 2 ]] || fail 'the test config did not swap in both local keys'
chmod -R a+rX "${work}/config" "${work}/offline"

# start <config directory>: runs the gate with that config and sets base.
start() {
  local address
  if [[ -n "${container}" ]]; then docker rm -f "${container}" >/dev/null 2>&1 || true; fi
  container="$(docker run -d --read-only --cap-drop ALL --security-opt no-new-privileges -p 127.0.0.1::8081 \
    --mount "type=bind,src=$1,dst=/etc/github-broker/gate,readonly" \
    "${image}" --config-path /etc/github-broker/gate/envoy.yaml --log-level warn)"
  address="$(docker port "${container}" 8081/tcp | head -n 1)"
  [[ -n "${address}" ]] || fail 'Envoy published no port'
  base="http://${address}"
  for _ in $(seq 1 60); do
    curl -s -o /dev/null "${base}/" && break
    sleep 0.5
  done
  curl -s -o /dev/null "${base}/" || fail "Envoy did not start: $(docker logs "${container}" 2>&1 | tail -c 800)"
}
start "${work}/config"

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
expect 400 '' 'an escaped slash' '/sts%2Fexchange' -H "$(bearer .)"

# Platform workloads: only the named subject, only with the cluster's own key.
expect 200 admitted 'the named platform workload' "${exchange}" -H "$(workload_bearer .)"
expect 403 'RBAC: access denied' 'another service account in the same namespace' "${exchange}" -H "$(workload_bearer '.sub = "system:serviceaccount:kagent-credentials:default"')"
expect 403 'RBAC: access denied' 'the same name in the agents'"'"' own namespace' "${exchange}" -H "$(workload_bearer '.sub = "system:serviceaccount:agentic-engineer:github-token-refresher"')"
expect 403 'RBAC: access denied' 'the named subject with a suffix' "${exchange}" -H "$(workload_bearer '.sub += "-x"')"
expect 403 'RBAC: access denied' 'the named subject in another case' "${exchange}" -H "$(workload_bearer '.sub |= ascii_upcase')"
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

# While the cluster's keys cannot be fetched, GitHub's callers pass and the cluster's do not.
start "${work}/offline"
expect 200 admitted "a devantler-tech workflow while the cluster's keys cannot be fetched" "${exchange}" -H "$(bearer .)"
expect 401 '' "the named workload while the cluster's keys cannot be fetched" "${exchange}" -H "$(workload_bearer .)"
expect 200 admitted 'a devantler-tech workflow right after that' "${exchange}" -H "$(bearer .)"

grep -Fq 'bash scripts/tests/test-github-broker-gate.sh' "${root}/.github/workflows/ci.yaml" ||
  fail 'CI does not run this test'

completed=1
printf 'github-broker gate: PASS\n'
