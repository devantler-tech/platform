#!/usr/bin/env bash
# Prove the agents' model proxy starts on the Envoy it ships with, exchanges each provider's token
# the way that provider expects, and carries each token only to that provider's model API.
#
# The bootstrap reads each provider's bearer token through a file-based SDS secret. Without a node
# identity, Envoy rejects that config at startup, so the first Anthropic proxy crash-looped and
# failed the merge group's prod deploy (devantler-tech/platform#5905). This validates the
# ConfigMap's bootstrap with the Deployment's own pinned Envoy image, against placeholder tokens in
# the shape the token refresher writes, and checks that dropping the node identity fails the same
# validation. It then runs the shared refresher for each provider against a stand-in token
# endpoint, checks that each listener forwards only to its own provider with its own token, and runs
# Envoy's routes against stand-in model APIs.
set -euo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
proxy_dir="${root}/k8s/providers/hetzner/infrastructure/agents/model-proxy"
deployment="${proxy_dir}/deployment.yaml"
config_map="${proxy_dir}/config-map.yaml"
# Under TMPDIR when set, so a Docker VM that shares only the home folder can mount it.
work="$(mktemp -d "${TMPDIR:-/tmp}/model-proxy-envoy.XXXXXX")"
completed=0
# Remove the work directory on exit, and fail any exit that did not reach the final PASS.
cleanup() {
  [[ -z "${proxy:-}" ]] || docker rm -f "${proxy}" >/dev/null 2>&1 || true
  rm -rf "${work}"
  if [[ "${completed}" != 1 ]]; then
    printf 'FAIL: model proxy envoy config: aborted before completion\n' >&2
    exit 1
  fi
}
trap cleanup EXIT
# Print one failure reason and stop.
fail() {
  printf 'FAIL: model proxy envoy config: %s\n' "$1" >&2
  exit 1
}
for tool in docker jq yq; do
  command -v "${tool}" >/dev/null || fail "${tool} is required"
done

envoy_image="$(yq '.spec.template.spec.containers[] | select(.name == "envoy") | .image' "${deployment}")"
[[ "${envoy_image}" == docker.io/envoyproxy/envoy:*@sha256:* ]] || fail "unexpected envoy image: ${envoy_image}"
# shellcheck disable=SC2016 # $a is a yq variable, not a shell one.
config_path="$(yq '.spec.template.spec.containers[] | select(.name == "envoy") | .args as $a |
  $a[($a | to_entries | map(select(.value == "--config-path")) | .[0].key) + 1]' "${deployment}")"
[[ "${config_path}" == /etc/model-proxy/envoy.yaml ]] || fail "unexpected config path: ${config_path}"

# Each provider has one refresher, which runs the shared script for that provider and reads the
# identity token projected with the provider's audience; Envoy reads the secret it writes.
[[ "$(yq -o=json -I=0 '[.spec.template.spec.initContainers[].name]' "${deployment}")" == '["openai-token-refresher","anthropic-token-refresher"]' ]] ||
  fail 'the refreshers are not exactly one for OpenAI and one for Anthropic'
curl_image=""
for provider in openai anthropic; do
  refresher=".spec.template.spec.initContainers[] | select(.name == \"${provider}-token-refresher\")"
  [[ "$(yq -o=json -I=0 "${refresher} | .command" "${deployment}")" == "[\"/bin/sh\",\"/etc/model-proxy/refresh.sh\",\"${provider}\"]" ]] ||
    fail "${provider}: the refresher does not run the shared script for its provider"
  image="$(yq "${refresher} | .image" "${deployment}")"
  [[ -z "${curl_image}" || "${image}" == "${curl_image}" ]] || fail 'the refreshers run different images'
  curl_image="${image}"
  volume="$(yq "${refresher} | .volumeMounts[] | select(.mountPath == \"/var/run/secrets/${provider}.com\") | .name" \
    "${deployment}")"
  [[ "${volume}" == "${provider}-identity" ]] || fail "${provider}: the refresher does not read its identity token"
  [[ "$(yq "${refresher} | .startupProbe.exec.command | join(\" \")" "${deployment}")" == "test -s /sds/${provider}.yaml" ]] || fail "${provider}: the refresher's startup does not wait for its secret"
done
[[ "$(yq '.spec.template.spec.volumes[] | select(.name == "openai-identity") | .projected.sources[0].serviceAccountToken.audience' \
  "${deployment}")" == https://api.openai.com/v1 ]] || fail 'openai: the identity token has another audience'
[[ "$(yq '.spec.template.spec.volumes[] | select(.name == "anthropic-identity") | .projected.sources[0].serviceAccountToken.audience' \
  "${deployment}")" == https://api.anthropic.com ]] || fail 'anthropic: the identity token has another audience'

bootstrap="${work}/bootstrap"
mkdir -p "${bootstrap}/good" "${bootstrap}/bad" "${bootstrap}/sds"
yq '.data["envoy.yaml"]' "${config_map}" >"${bootstrap}/good/envoy.yaml"
yq 'del(.node)' "${bootstrap}/good/envoy.yaml" >"${bootstrap}/bad/envoy.yaml"
for provider in openai anthropic; do
  grep -q "path: /sds/${provider}.yaml" "${bootstrap}/good/envoy.yaml" ||
    fail "${provider}: the bootstrap no longer reads the SDS token file"
  grep -q "name: ${provider}-authorization$" "${bootstrap}/good/envoy.yaml" ||
    fail "${provider}: the bootstrap no longer reads the ${provider}-authorization secret"
  # The refresher's secret shape, with a placeholder in place of the token.
  printf 'resources:\n- "@type": type.googleapis.com/envoy.extensions.transport_sockets.tls.v3.Secret\n  name: %s-authorization\n  generic_secret:\n    secret:\n      inline_string: "Bearer placeholder"\n' \
    "${provider}" >"${bootstrap}/sds/${provider}.yaml"
done
grep -Fq 'name: %s-authorization\n  generic_secret:' "${config_map}" ||
  fail 'the token refresher no longer writes the secret shape this test stands in for'
chmod -R a+rX "${work}"

# shellcheck source=/dev/null
source "${root}/scripts/tests/lib/pinned-download.shlib"
docker_download pull --quiet "${envoy_image}" >/dev/null || fail "${envoy_image} was not downloaded"
docker_download pull --quiet "${curl_image}" >/dev/null || fail "${curl_image} was not downloaded"

# validate <bootstrap dir>: runs Envoy's own config validation, prints its output.
validate() {
  docker run --pull=never --rm --network none --read-only --cap-drop ALL --security-opt no-new-privileges \
    --mount "type=bind,src=$1,dst=/etc/model-proxy,readonly" \
    --mount "type=bind,src=${bootstrap}/sds,dst=/sds,readonly" \
    "${envoy_image}" --mode validate --config-path "${config_path}" 2>&1
}
out="$(validate "${bootstrap}/good")" || fail "Envoy rejects the shipped bootstrap: $(tail -c 600 <<<"${out}")"
grep -q "configuration '${config_path}' OK" <<<"${out}" ||
  fail "Envoy did not confirm the bootstrap: $(tail -c 600 <<<"${out}")"
# Negative control: the same bootstrap without its node identity is the #5905 crash.
if out="$(validate "${bootstrap}/bad")"; then
  fail 'validation accepts a bootstrap without a node identity, so it cannot catch the startup crash'
fi
grep -q "node 'id' and 'cluster' are required" <<<"${out}" ||
  fail "the node-less bootstrap failed for another reason: $(tail -c 600 <<<"${out}")"
printf 'model-proxy bootstrap: OK\n'

# Each refresher gets only its own provider's identifiers: OpenAI's from its own environment, and
# Anthropic's, all four of them, from the Secret its ExternalSecret writes.
[[ "$(yq -o=json -I=0 '.spec.template.spec.initContainers[] | select(.name == "openai-token-refresher") |
  {"env": [.env[].name], "envFrom": .envFrom}' "${deployment}")" == '{"env":["OPENAI_IDENTITY_PROVIDER_ID","OPENAI_SERVICE_ACCOUNT_ID"],"envFrom":null}' ]] ||
  fail 'openai: the refresher does not get exactly the OpenAI identifiers'
[[ "$(yq -o=json -I=0 '.spec.template.spec.initContainers[] | select(.name == "anthropic-token-refresher") |
  {"env": .env, "envFrom": .envFrom}' "${deployment}")" == '{"env":null,"envFrom":[{"secretRef":{"name":"anthropic-federation","optional":true}}]}' ]] ||
  fail 'anthropic: the refresher does not get exactly the optional anthropic-federation Secret'
[[ "$(yq -o=json -I=0 'select(.kind == "ExternalSecret") | [.metadata.name, .spec.target.name, ([.spec.data[].secretKey] | sort)]' \
  "${proxy_dir}/external-secret-anthropic-federation.yaml")" == '["anthropic-federation","anthropic-federation",["FEDERATION_RULE_ID","ORGANIZATION_ID","SERVICE_ACCOUNT_ID","WORKSPACE_ID"]]' ]] ||
  fail 'anthropic: the anthropic-federation Secret does not hold the four identifiers the exchange names'
[[ "$(yq -o=json -I=0 '[.spec.data[] | .remoteRef.key] | unique' "${proxy_dir}/external-secret-anthropic-federation.yaml")" == "$(yq -o=json -I=0 '[.spec.data[] | .match.remoteRef.remoteKey]' "${root}/k8s/bases/infrastructure/tenants/anthropic/push-secret-model-proxy-ids.yaml")" ]] ||
  fail 'anthropic: the four identifiers do not come from the record the provider writes'

# The refresher, run for one provider against a stand-in token endpoint, over two passes of its
# outer loop with the same identity token, as when nothing rotates. The stand-in curl records each
# request and answers as $MODE says. The stand-in sleep records each wait and stops the refresher at
# its second 30-second wait for a rotation, or at any wait the script does not have. Both stop it
# through the container's init process and then block, so the refresher takes no further step
# before the signal lands; curl also stops it after ten requests, so a refresher that retries
# without waiting cannot hang this test.
stub="${work}/stub"
mkdir -p "${stub}"
cat >"${stub}/curl" <<'STUB'
#!/bin/sh
n=$(($(ls /out | grep -c '[.]url$') + 1))
[ "$n" -le 10 ] || { kill 1; exec /bin/sleep 60; }
for argument; do last=$argument; done
printf '%s\n' "$last" >"/out/$n.url"
cat >"/out/$n.json"
case "$MODE" in
  ok) printf '{"access_token":"exchanged-token","expires_in":3600}\n200' ;;
  denied) printf '{"error":"invalid_grant","error_description":"stand-in"}\n400' ;;
  limited) printf '{"error":"rate_limited"}\n429' ;;
  down) printf '\n000'; exit 7 ;;
esac
STUB
cat >"${stub}/sleep" <<'STUB'
#!/bin/sh
printf '%s\n' "$1" >>/out/sleeps
case "$1" in
  10 | 20) ;;
  30) [ "$(grep -c '^30$' /out/sleeps)" -lt 2 ] || { kill 1; exec /bin/sleep 60; } ;;
  *) kill 1; exec /bin/sleep 60 ;;
esac
STUB
chmod 0755 "${stub}/curl" "${stub}/sleep"
mkdir -p "${work}/refresh-config"
yq '.data["refresh.sh"]' "${config_map}" >"${work}/refresh-config/refresh.sh"
chmod -R a+rX "${work}/stub" "${work}/refresh-config"

# refresh <provider> <mode>: runs the refresher in a fresh directory, which it prints. The
# container gets only that provider's identifiers.
refresh() {
  local dir
  local -a identifiers
  case "$1" in
    openai) identifiers=(-e OPENAI_IDENTITY_PROVIDER_ID=idp_stand_in -e OPENAI_SERVICE_ACCOUNT_ID=user-stand-in) ;;
    anthropic)
      identifiers=(-e ORGANIZATION_ID=org-stand-in -e WORKSPACE_ID=wrkspc-stand-in
        -e SERVICE_ACCOUNT_ID=svac-stand-in -e FEDERATION_RULE_ID=fdrl-stand-in)
      ;;
  esac
  dir="$(mktemp -d "${work}/refresh-$1-$2.XXXXXX")"
  mkdir -p "${dir}/identity" "${dir}/out" "${dir}/sds"
  printf 'identity-jwt' >"${dir}/identity/token"
  chmod -R a+rwX "${dir}"
  # --init: the stand-ins stop the refresher by signalling the init process, which passes the
  # signal on; a shell that is itself the container's first process would ignore it. It runs as
  # this test's own user: the refresher writes with umask 077, and on a Linux host a file another
  # user owns could not be read back here.
  docker run --pull=never --rm --init --network none --read-only --cap-drop ALL --security-opt no-new-privileges --user "$(id -u):$(id -g)" \
    -e MODE="$2" -e PATH=/stub:/usr/local/bin:/usr/bin:/bin "${identifiers[@]}" \
    --mount "type=bind,src=${work}/stub,dst=/stub,readonly" \
    --mount "type=bind,src=${work}/refresh-config,dst=/etc/model-proxy,readonly" \
    --mount "type=bind,src=${dir}/identity,dst=/var/run/secrets/$1.com,readonly" \
    --mount "type=bind,src=${dir}/out,dst=/out" \
    --mount "type=bind,src=${dir}/sds,dst=/sds" \
    "${curl_image}" /bin/sh /etc/model-proxy/refresh.sh "$1" >"${dir}/log" 2>&1 || true
  printf '%s' "${dir}"
}
# requests <dir>: how many token requests the refresher made.
requests() { find "$1/out" -name '*.url' | wc -l | tr -d ' '; }
# waits <dir>: the refresher's waits, in order, on one line.
waits() { tr '\n' ' ' <"$1/out/sleeps" | sed 's/ $//'; }

# exchange <provider>: the token endpoint and the request body the provider expects.
exchange() {
  case "$1" in
    openai)
      printf '%s\n' https://auth.openai.com/oauth/token \
        '{"grant_type":"urn:ietf:params:oauth:grant-type:token-exchange","subject_token_type":"urn:ietf:params:oauth:token-type:jwt","subject_token":"identity-jwt","identity_provider_id":"idp_stand_in","service_account_id":"user-stand-in"}'
      ;;
    anthropic)
      printf '%s\n' https://api.anthropic.com/v1/oauth/token \
        '{"grant_type":"urn:ietf:params:oauth:grant-type:jwt-bearer","assertion":"identity-jwt","federation_rule_id":"fdrl-stand-in","organization_id":"org-stand-in","service_account_id":"svac-stand-in","workspace_id":"wrkspc-stand-in"}'
      ;;
  esac
}
for provider in openai anthropic; do
  dir="$(refresh "${provider}" ok)"
  [[ "$(requests "${dir}")" == 1 ]] || fail "${provider}: the refresher did not exchange once: $(cat "${dir}/log")"
  [[ "$(cat "${dir}/out/1.url")" == "$(exchange "${provider}" | sed -n 1p)" ]] ||
    fail "${provider}: the refresher asked another endpoint: $(cat "${dir}/out/1.url")"
  [[ "$(jq -cS . "${dir}/out/1.json")" == "$(exchange "${provider}" | sed -n 2p | jq -cS .)" ]] ||
    fail "${provider}: the exchange request is not the provider's: $(cat "${dir}/out/1.json")"
  if ! grep -q "^  name: ${provider}-authorization$" "${dir}/sds/${provider}.yaml" ||
    ! grep -q 'inline_string: "Bearer exchanged-token"$' "${dir}/sds/${provider}.yaml"; then
    fail "${provider}: the refresher did not write the exchanged token for Envoy"
  fi

  # Before any exchange succeeds, Envoy reads a placeholder, so it starts and only this
  # provider's model calls fail.
  dir="$(refresh "${provider}" denied)"
  if ! grep -q "^  name: ${provider}-authorization$" "${dir}/sds/${provider}.yaml" ||
    ! grep -q 'inline_string: "Bearer unavailable"$' "${dir}/sds/${provider}.yaml"; then
    fail "${provider}: a refused exchange leaves Envoy no placeholder to start on"
  fi
done

# Retries follow each provider's rule, over two passes with the same identity token. A judged token
# is never presented again: OpenAI judges a token with a complete 4xx answer other than a rate
# limit, while Anthropic spends a token on any answer, and on a connection that failed three times.
# Anything else OpenAI tries three times in each pass, waiting 10 and then 20 seconds between.
for expectation in 'openai ok 1|30 30' 'openai denied 1|30 30' 'openai limited 6|10 20 30 10 20 30' \
  'openai down 6|10 20 30 10 20 30' 'anthropic ok 1|30 30' 'anthropic denied 1|30 30' \
  'anthropic limited 1|30 30' 'anthropic down 3|10 20 30 30'; do
  read -r provider mode count <<<"${expectation%%|*}"
  dir="$(refresh "${provider}" "${mode}")"
  [[ "$(requests "${dir}")" == "${count}" ]] ||
    fail "${provider}: a ${mode} exchange was tried $(requests "${dir}") times, not ${count}: $(cat "${dir}/log")"
  [[ "$(waits "${dir}")" == "${expectation#*|}" ]] ||
    fail "${provider}: a ${mode} exchange waited $(waits "${dir}"), not ${expectation#*|}"
done
printf 'model-proxy refreshers: OK\n'

# Each listener carries only its own provider's token, to only that provider: every forwarded route
# goes to the provider's cluster under its host name, the listener injects the provider's secret
# from the provider's file, and the provider's cluster connects to, and verifies, the provider's host.
# The opt-in GitHub upstream route holds no secret: Substrate's gateway puts the maintainer's token
# on the request, and Envoy only forwards it to the GitHub API, which it verifies.
envoy_json="$(yq '.data["envoy.yaml"]' "${config_map}" | yq -o=json -I=0 '.')"
[[ "$(jq -c '[.static_resources.listeners[] | {name, port: .address.socket_address.port_value,
    routes: ([.. | objects | select(has("route")) | .route | {cluster, host: .host_rewrite_literal}] | unique),
    secrets: [.. | objects | select(has("sds_config")) | {name, path: .sds_config.path_config_source.path}]}]' \
  <<<"${envoy_json}")" == '[{"name":"openai","port":8080,"routes":[{"cluster":"openai","host":"api.openai.com"}],"secrets":[{"name":"openai-authorization","path":"/sds/openai.yaml"}]},{"name":"anthropic","port":8081,"routes":[{"cluster":"anthropic","host":"api.anthropic.com"}],"secrets":[{"name":"anthropic-authorization","path":"/sds/anthropic.yaml"}]},{"name":"github-upstream","port":8082,"routes":[{"cluster":"github-upstream","host":"api.github.com"}],"secrets":[]}]' ]] ||
  fail 'a listener forwards to another provider, under another host, or with another provider'"'"'s token'
[[ "$(jq -c '[.static_resources.clusters[] | {name,
    addresses: [.load_assignment.endpoints[].lb_endpoints[].endpoint.address.socket_address | "\(.address):\(.port_value)"],
    sni: .transport_socket.typed_config.sni,
    names: [.transport_socket.typed_config.common_tls_context.validation_context.match_typed_subject_alt_names[].matcher.exact]}]' \
  <<<"${envoy_json}")" == '[{"name":"openai","addresses":["api.openai.com:443"],"sni":"api.openai.com","names":["api.openai.com"]},{"name":"anthropic","addresses":["api.anthropic.com:443"],"sni":"api.anthropic.com","names":["api.anthropic.com"]},{"name":"github-upstream","addresses":["api.github.com:443"],"sni":"api.github.com","names":["api.github.com"]}]' ]] ||
  fail 'a provider'"'"'s cluster connects to or verifies another host'
# Envoy's own default for upstreams is TLS 1.2 at most, without P-384, which cannot verify the P-384
# certificates Anthropic moves to in January 2027.
[[ "$(jq -c '[.static_resources.clusters[].transport_socket.typed_config.common_tls_context.tls_params.tls_maximum_protocol_version] | unique' \
  <<<"${envoy_json}")" == '["TLSv1_3"]' ]] || fail 'a provider'"'"'s cluster does not allow TLS 1.3'
[[ "$(yq -o=json -I=0 '[.spec.template.spec.containers[] | select(.name == "envoy") | .ports[] | [.name, .containerPort]]' \
  "${deployment}")" == '[["openai",8080],["anthropic",8081],["github-upstream",8082]]' ]] ||
  fail 'the Envoy container does not name each provider'"'"'s port'
[[ "$(yq -o=json -I=0 '[.spec.ports[] | [.name, .port, .targetPort]]' "${proxy_dir}/service.yaml")" == '[["openai",8080,"openai"],["anthropic",8081,"anthropic"]]' ]] ||
  fail 'the Service does not carry each provider'"'"'s port to the same provider'"'"'s listener'
[[ "$(yq -o=json -I=0 '[.spec.ports[] | [.name, .port, .targetPort]]' "${proxy_dir}/service-github-upstream.yaml")" == '[["github-upstream",8082,"github-upstream"]]' ]] ||
  fail 'the upstream route'"'"'s Service does not carry its port to its own listener'
printf 'model-proxy providers: OK\n'

# Each provider's token reaches only its model API. On the OpenAI port it rides only on model calls
# and reads of the model list, and no header may choose another project or turn a model call into
# another method. On the Anthropic port it rides only on the Messages API, and the gateway's
# placeholder key is dropped. Envoy runs the shipped routes with every upstream replaced by a
# stand-in answer; a request that reaches for another endpoint, with a dot segment, an encoded
# slash, a lookalike path or another method, must not get one. The requests that may pass show
# that the stand-in answers, so a refusal means something.
removed="$(yq '.data["envoy.yaml"]' "${config_map}" |
  yq -o=json -I=0 '[.static_resources.listeners[] | {"listener": .name, "removed": [.. | select(tag == "!!map" and has("request_headers_to_remove")) | .request_headers_to_remove]}]')"
[[ "${removed}" == '[{"listener":"openai","removed":[["openai-organization","openai-project","x-http-method-override","x-http-method","x-method-override"]]},{"listener":"anthropic","removed":[["x-api-key"]]},{"listener":"github-upstream","removed":[["x-http-method-override","x-http-method","x-method-override"],["authorization","x-http-method-override","x-http-method","x-method-override"]]}]' ]] ||
  fail "a header that chooses another project or method, or the placeholder key, reaches a provider: ${removed}"
# Every upstream allowlist route (#7703) names one literal third-party repository and exactly the same
# endpoints, by POST only. A regex character in the name, the maintainer's own account or devantler-tech,
# or a widened endpoint list would carry the token further than the reviewed allowlist.
upstream_routes="$(yq '.data["envoy.yaml"]' "${config_map}" | yq -o=json -I=0 '[.static_resources.listeners[] |
  select(.name == "github-upstream") | .. | select(tag == "!!map" and has("match")) | select(.match.safe_regex != null) |
  select(.match.safe_regex.regex | test("^/repos/devantler-tech/") | not) |
  {"regex": .match.safe_regex.regex, "methods": [.match.headers[].string_match.exact]}]')"
jq -e 'length >= 1 and all(.[]; .methods == ["POST"] and
  # capture emits nothing for a regex it cannot parse, which all() would read as true, so default it.
  # GitHub reads owner names case-insensitively, so compare them in lower case.
  ((.regex | capture("^/repos/(?<owner>[A-Za-z0-9-]+)/(?<repo>[A-Za-z0-9_-]+)/(?<endpoints>.*)$")) // {} |
    .owner != null and (.owner | ascii_downcase) != "devantler-tech" and (.owner | ascii_downcase) != "devantler" and
    .endpoints == "(forks|issues|pulls|issues/[0-9]+/comments|pulls/[0-9]+/comments/[0-9]+/replies)"))' \
  <<<"${upstream_routes}" >/dev/null ||
  fail "an upstream allowlist route names a pattern, an own account or other endpoints: ${upstream_routes}"
routes="${work}/routes"
mkdir -p "${routes}"
yq '.data["envoy.yaml"]' "${config_map}" |
  yq '(.. | select(tag == "!!map" and has("route"))) |=
    (del(.route) | .direct_response = {"status": 200, "body": {"inline_string": "upstream"}})' >"${routes}/envoy.yaml"
[[ "$(yq '[.. | select(tag == "!!map" and has("direct_response")) | select(.direct_response.status == 200)] | length' \
  "${routes}/envoy.yaml")" == 14 ]] || fail 'the proxied routes are not the fourteen this check expects'
chmod -R a+rX "${routes}"
proxy="$(docker run --pull=never -d --network none --read-only --cap-drop ALL --security-opt no-new-privileges \
  --mount "type=bind,src=${routes},dst=/etc/model-proxy,readonly" \
  --mount "type=bind,src=${bootstrap}/sds,dst=/sds,readonly" \
  "${envoy_image}" --config-path /etc/model-proxy/envoy.yaml --log-level warn)"
# answer <port> <method> <path>: the status the proxy gives for the path exactly as written.
answer() {
  docker run --pull=never --rm --network "container:${proxy}" --read-only --cap-drop ALL --entrypoint curl "${curl_image}" \
    -sS -o /dev/null -w '%{http_code}' --max-time 5 --path-as-is -X "$2" "http://127.0.0.1:$1$3" 2>/dev/null || true
}
for _ in {1..30}; do
  [[ "$(answer 8080 GET /v1/models)" == 200 ]] && break
  sleep 1
done
for request in '8080 GET /v1/models' '8080 GET /v1/models/gpt-6.2-sol' '8080 GET //v1//models' \
  '8080 POST /v1/responses' '8080 POST /v1/responses/compact' '8080 POST /v1/chat/completions' \
  '8081 POST /v1/messages' '8081 POST /v1/messages/count_tokens'; do
  # shellcheck disable=SC2086 # the words are the port, the method and the path
  [[ "$(answer ${request})" == 200 ]] || fail "${request} does not reach the model API"
done
for request in '8080 POST /v1/models' '8080 DELETE /v1/models/ft:gpt-6.2-sol:x' '8080 GET /v1/models/..' \
  '8080 GET /v1/models/../files' '8080 GET /v1/models/%2e%2e/files' '8080 GET /v1/models%2Ffiles' \
  '8080 GET /v1/modelsX' '8080 GET /v1/models/x/y' '8080 POST /v1/files' '8080 POST /v1/responses/../files' \
  '8080 POST /v1/responses/x' '8080 GET /v1/chat/completions' '8080 GET /v1/responses' '8080 DELETE /v1/responses' \
  '8080 POST /v1/messages' '8081 POST /v1/messages/batches' '8081 POST /v1/files' '8081 GET /v1/models' \
  '8081 POST /v1/responses' '8081 POST /v1/messages/x' '8081 POST /v1/messagesX'; do
  # shellcheck disable=SC2086 # the words are the port, the method and the path
  status="$(answer ${request})"
  [[ "${status}" =~ ^4[0-9][0-9]$ ]] || fail "${request} got ${status}, not a refusal"
done
# upstream <method> <path>: the status the upstream route gives under its own host name. The route
# answers only that name, so the same request under another one must be refused.
upstream() {
  docker run --pull=never --rm --network "container:${proxy}" --read-only --cap-drop ALL --entrypoint curl "${curl_image}" \
    -sS -o /dev/null -w '%{http_code}' --max-time 5 --path-as-is -X "$1" \
    -H 'Host: github-upstream.kagent-credentials.svc.cluster.local:8082' "http://127.0.0.1:8082$2" 2>/dev/null || true
}
[[ "$(upstream GET /user)" == 200 ]] || fail 'the upstream route does not reach GitHub under its own host name'
status="$(answer 8082 GET /user)"
[[ "${status}" =~ ^4[0-9][0-9]$ ]] || fail "the upstream route answered another host name with ${status}, not a refusal"
# The switch's name answers one GET, with that one issue, and nothing else of GitHub.
[[ "$(jq -c '[.static_resources.listeners[] | .. | objects | select(.name? == "lane-switch") | .routes[] | select(.route) |
  [.match.path, .route.prefix_rewrite]]' <<<"${envoy_json}")" == '[["/claude","/repos/devantler-tech/monorepo/issues/5270"]]' ]] ||
  fail 'the switch is not exactly the Claude lane'"'"'s issue'
[[ "$(yq -o=json -I=0 '[.spec.ports[] | [.name, .port, .targetPort]]' "${proxy_dir}/service-lane-switch.yaml")" == '[["lane-switch",8082,"github-upstream"]]' ]] ||
  fail 'the switch'"'"'s Service does not carry its port to the listener that answers it'
# lane_switch <method> <path>: the status under the switch's own host name.
lane_switch() {
  docker run --pull=never --rm --network "container:${proxy}" --read-only --cap-drop ALL --entrypoint curl "${curl_image}" \
    -sS -o /dev/null -w '%{http_code}' --max-time 5 --path-as-is -X "$1" \
    -H 'Host: lane-switch.kagent-credentials.svc.cluster.local:8082' "http://127.0.0.1:8082$2" 2>/dev/null || true
}
[[ "$(lane_switch GET /claude)" == 200 ]] || fail 'the switch does not answer under its own host name'
for request in 'POST /claude' 'GET /claude/comments' 'GET /claudeX' 'GET /claude%2Fcomments' 'GET /user' \
  'GET /repos/devantler-tech/ksail/pulls/1' 'POST /repos/devantler-tech/monorepo/issues/5270/comments'; do
  # shellcheck disable=SC2086 # the words are the method and the path
  status="$(lane_switch ${request})"
  [[ "${status}" =~ ^4[0-9][0-9]$ ]] || fail "the switch answered ${request} with ${status}, not a refusal"
done
# upstream_post <path> <json>: the status for a POST of that body under the route's own host name.
upstream_post() {
  docker run --pull=never --rm --network "container:${proxy}" --read-only --cap-drop ALL --entrypoint curl "${curl_image}" \
    -sS -o /dev/null -w '%{http_code}' --max-time 5 --path-as-is -X POST -H 'Content-Type: application/json' \
    -H 'Host: github-upstream.kagent-credentials.svc.cluster.local:8082' --data-binary "$2" \
    "http://127.0.0.1:8082$1" 2>/dev/null || true
}
# Only the standard review-request comment may leave with the maintainer's token
# (devantler-tech/monorepo#5418), not a disclosed free-form comment or other write. A comment
# body sent to the review endpoint is refused there too.
comments=/repos/devantler-tech/platform/issues/1/comments
review_head=0123456789abcdef0123456789abcdef01234567
review_text() {
  printf '> 🤖 Generated by the %s\n<!-- review-request-head: %s provider=%s -->\n\n%s' "$1" "$2" "$3" "$4"
}
review_json() { jq -nc --arg body "$1" '{body:$body}'; }
codex_review="$(review_text 'Agentic Engineer' "${review_head}" codex '@codex review')"
disclosed="$(review_json "${codex_review}")"
escaped="$(jq -nac --arg body "${codex_review}" '{body:$body}' | sed 's/"body":">/"body":"\\u003e/')"
for body in "${disclosed}" "${escaped}" \
  "$(review_json "$(review_text 'Agent Improver' "${review_head}" codex '@codex review')")" \
  "$(review_json "$(review_text 'Agentic Engineer' "${review_head}" cr '@coderabbitai review')")" \
  "$(review_json "$(review_text 'Agentic Engineer' "${review_head}" cr '@coderabbitai full review')")"; do
  [[ "$(upstream_post "${comments}" "${body}")" == 200 ]] || fail "a disclosed review request does not reach GitHub: ${body}"
done
for body in '{"body":"@codex review"}' '{"body":"> Generated by the Agentic Engineer"}' \
  '{"body":"@codex review > 🤖 Generated by the Agentic Engineer"}' \
  '{"body":"> 🤖 Generated by the Agentic Engineer\n\nReview status update"}' \
  '{"body":"> 🤖 Generated by the Agentic Engineer\n\n@codex review"}' \
  "$(review_json "$(review_text 'Other Role' "${review_head}" codex '@codex review')")" \
  "$(review_json "$(review_text 'Agentic Engineer' "${review_head:0:39}" codex '@codex review')")" \
  "$(review_json "$(review_text 'Agentic Engineer' "${review_head}" cr '@codex review')")" \
  "$(review_json "$(review_text 'Agentic Engineer' "${review_head}" codex '@codex review for formatting')")" \
  "$(review_json "${codex_review}"$'\n\nReview status update')" \
  "${disclosed%\}},\"body\":\"Review status update\"}" \
  "${disclosed%\}},\"bo\\u0064y\":\"Review status update\"}" \
  '{"body":"> 🤖 Generated by the Agentic Engineer\\","x":"@codex review"}' \
  '{"title":"x","body":"> 🤖 Generated by the Agentic Engineer"}' '{}' ''; do
  status="$(upstream_post "${comments}" "${body}")"
  [[ "${status}" == 403 ]] || fail "a non-review comment got ${status}, not a refusal: ${body}"
done
for path in /graphql /repos/devantler-tech/platform/pulls/1/reviews /repos/devantler-tech/platform/pulls/1/merge \
  /repos/devantler-tech/platform/issues/1 /repos/devantler-tech/platform/issues/comments/1 \
  /repos/devantler-tech/platform/issues/1/commentsX /repos/devantler-tech/platform/issues/x/comments \
  /repos/other-org/project/issues/1/comments /repos/devantler-tech/platform/issues/1/comments/../../../pulls/1/reviews \
  /repos/devantler-tech/platform/issues/1/comments%2F..%2F..%2F..%2Fpulls%2F1%2Freviews; do
  status="$(upstream_post "${path}" "${disclosed}")"
  [[ "${status}" =~ ^4[0-9][0-9]$ ]] || fail "POST ${path} got ${status}, not a refusal"
done
for request in "GET ${comments}" 'GET /repos/devantler-tech/platform' 'PUT /repos/devantler-tech/platform/pulls/1/merge' \
  'PATCH /repos/devantler-tech/platform/issues/comments/1' 'DELETE /repos/devantler-tech/platform/issues/comments/1' \
  'PUT /user'; do
  # shellcheck disable=SC2086 # the words are the method and the path
  status="$(upstream ${request})"
  [[ "${status}" =~ ^4[0-9][0-9]$ ]] || fail "${request} got ${status}, not a refusal"
done
# On devantler-tech the token reaches exactly two endpoints: the review-request comment and the
# cross-lane review. Another devantler-tech route would carry it to a write nobody reviewed.
[[ "$(yq '.data["envoy.yaml"]' "${config_map}" | yq -o=json -I=0 '[.static_resources.listeners[] |
  select(.name == "github-upstream") | .. | select(tag == "!!map" and has("match")) | select(.match.safe_regex != null) |
  .match.safe_regex.regex | select(test("^/repos/devantler-tech/"))]')" == '["/repos/devantler-tech/[A-Za-z0-9._-]+/issues/[0-9]+/comments","/repos/devantler-tech/[A-Za-z0-9._-]+/pulls/[0-9]+/reviews"]' ]] ||
  fail 'the devantler-tech routes are not the review request and the cross-lane review alone'
# A cross-lane review (devantler-tech/monorepo#5418) is the monorepo's local-review payload: a comment
# review of one commit, with the disclosure, the cross-lane heading, that same commit and two
# different model lanes. Nothing else may be posted as a review, least of all an approval.
reviews=/repos/devantler-tech/platform/pulls/1/reviews
# cross_lane_body <role> <heading commit> <author lane> <reviewer lane>: the review's body text.
cross_lane_body() {
  printf '> 🤖 Generated by the %s\n\n## Cross-lane review (fallback — CodeRabbit, Codex and Cursor Bugbot unavailable)\n\nReviewed commit: %s\n\n- Author lane: %s\n- Reviewer lane: %s\n- CodeRabbit: skipped\n- Codex: usage limit\n- Cursor Bugbot: usage limit\n\nVerdict: no findings' \
    "$1" "$2" "$3" "$4"
}
# cross_lane_json <commit> <event> <body text> [<inline comment body>]: the payload, in the helper's key order.
cross_lane_json() {
  if [[ $# -ge 4 ]]; then
    jq -nc --arg c "$1" --arg e "$2" --arg b "$3" --arg i "$4" \
      '{commit_id: $c, event: $e, body: $b, comments: [{path: "a/b.yaml", line: 3, side: "RIGHT", body: $i}]}'
  else
    jq -nc --arg c "$1" --arg e "$2" --arg b "$3" '{commit_id: $c, event: $e, body: $b}'
  fi
}
cross_lane="$(cross_lane_body 'Agentic Engineer' "${review_head}" openai claude)"
clean_review="$(cross_lane_json "${review_head}" COMMENT "${cross_lane}")"
inline=$'> 🤖 Generated by the Agentic Engineer\n\nnit: small thing'
# The helper's own output, copied as it writes it, with one finding and no findings.
helper_review='{"commit_id":"63c61e5a251ef35a83ab21e98ec6b4aaecddf26a","event":"COMMENT","body":"> 🤖 Generated by the Agentic Engineer\n\n## Cross-lane review (fallback — CodeRabbit, Codex and Cursor Bugbot unavailable)\n\nReviewed commit: 63c61e5a251ef35a83ab21e98ec6b4aaecddf26a\n\n- Author lane: openai\n- Reviewer lane: claude\n- CodeRabbit: skips bot PRs\n- Codex: usage limit\n- Cursor Bugbot: usage limit\n\nVerdict: 1 finding (P0: 0, P1: 0)","comments":[{"path":"a/b.yaml","line":3,"side":"RIGHT","body":"> 🤖 Generated by the Agentic Engineer\n\nnit: small \"quoted\" thing"}]}'
for body in "${clean_review}" "$(jq . <<<"${clean_review}")" "${helper_review}" \
  "$(jq -c '.comments = []' <<<"${helper_review}")" \
  "$(cross_lane_json "${review_head}" COMMENT "$(cross_lane_body 'Agent Improver' "${review_head}" claude openai)")" \
  "$(cross_lane_json "${review_head}" COMMENT "${cross_lane}" "${inline}")"; do
  [[ "$(upstream_post "${reviews}" "${body}")" == 200 ]] || fail "a cross-lane review does not reach GitHub: ${body}"
done
other_head=1123456789abcdef0123456789abcdef01234567
self_review="${cross_lane/Cross-lane review/Self-review}"
for body in "$(cross_lane_json "${review_head}" APPROVE "${cross_lane}")" \
  "$(cross_lane_json "${review_head}" REQUEST_CHANGES "${cross_lane}")" \
  "${clean_review%\}},\"event\":\"APPROVE\"}" "${clean_review%\}},\"ev\\u0065nt\":\"APPROVE\"}" \
  "${clean_review%\}},\"commit_id\":\"${other_head}\"}" \
  "${clean_review%\}},\"EVENT\":\"APPROVE\"}" "${clean_review%\}},\"Body\":\"Unstructured review\"}" \
  "${clean_review%\}},\"body\":\"> 🤖 Generated by the Agentic Engineer\\n\\nUnstructured review\"}" \
  "${clean_review%\}},\"line\":3,\"body\":\"> 🤖 Generated by the Agentic Engineer\\n\\nUnstructured review\"}" \
  "${clean_review%\}},\"comments\":[],\"comments\":[]}" "${clean_review%\}},\"extra\":1}" \
  "$(jq -c '{event, commit_id, body}' <<<"${clean_review}")" "$(jq -c 'del(.event)' <<<"${clean_review}")" \
  "$(cross_lane_json "${review_head:0:39}" COMMENT "$(cross_lane_body 'Agentic Engineer' "${review_head:0:39}" openai claude)")" \
  "$(cross_lane_json "${other_head}" COMMENT "${cross_lane}")" \
  "$(cross_lane_json "${review_head}" COMMENT "$(cross_lane_body 'Agentic Engineer' "${review_head}" claude claude)")" \
  "$(cross_lane_json "${review_head}" COMMENT "$(cross_lane_body 'Agentic Engineer' "${review_head}" openai host)")" \
  "$(cross_lane_json "${review_head}" COMMENT "$(cross_lane_body 'Other Role' "${review_head}" openai claude)")" \
  "$(cross_lane_json "${review_head}" COMMENT "${self_review}")" \
  "$(cross_lane_json "${review_head}" COMMENT "${cross_lane#> 🤖 Generated by the Agentic Engineer$'\n\n'}")" \
  "$(cross_lane_json "${review_head}" COMMENT "${cross_lane}" 'nit: an inline comment without the disclosure')" \
  "$(cross_lane_json "${review_head}" COMMENT 'Looks good to me')" "${disclosed}" '{"event":"APPROVE"}' '{}' ''; do
  status="$(upstream_post "${reviews}" "${body}")"
  [[ "${status}" == 403 ]] || fail "a review that is not the cross-lane envelope got ${status}, not a refusal: ${body}"
done
[[ "$(upstream_post "${reviews}?event=APPROVE" "${clean_review}")" == 403 ]] ||
  fail 'a cross-lane review with a query string is not refused'
for path in /repos/devantler-tech/platform/pulls/1/reviews/2/events /repos/devantler-tech/platform/pulls/1/reviews/2/dismissals \
  /repos/devantler-tech/platform/pulls/1/comments /repos/devantler-tech/platform/pulls/x/reviews \
  /repos/other-org/project/pulls/1/reviews /repos/kagent-dev/kagent/pulls/1/reviews; do
  status="$(upstream_post "${path}" "${clean_review}")"
  [[ "${status}" =~ ^4[0-9][0-9]$ ]] || fail "POST ${path} got ${status}, not a refusal"
done
for request in "GET ${reviews}" "PUT ${reviews}/2" "DELETE ${reviews}/2" "PUT ${reviews}/2/dismissals"; do
  # shellcheck disable=SC2086 # the words are the method and the path
  status="$(upstream ${request})"
  [[ "${status}" =~ ^4[0-9][0-9]$ ]] || fail "${request} got ${status}, not a refusal"
done
# Upstream contributions (#7703): each allow-listed repository takes a fork into devantler-tech, an
# issue, a pull request from a devantler-tech branch, and comments and replies on them. A call is
# "<endpoint under the repository>|<body>".
pull='{"head":"devantler-tech:fix-1","title":"Fix","base":"main","body":"Details","draft":true}'
for repo in kagent-dev/kagent kagent-dev/substrate coroot/coroot; do
  for call in 'issues|{"title":"Bug","body":"Details"}' 'issues|{"title":"Bug","body":"Says \"labels\": in prose"}' \
    'issues/1/comments|{"body":"Thanks"}' 'pulls/1/comments/2/replies|{"body":"Fixed"}' "pulls|${pull}" \
    'pulls|{ "head" : "devantler-tech:fix-1" , "base" : "main" , "title" : "Fix" }' 'forks|{"organization":"devantler-tech"}' \
    'forks|{"organization":"devantler-tech","default_branch_only":true}' \
    'forks|{ "default_branch_only" : false , "organization" : "devantler-tech" }'; do
    [[ "$(upstream_post "/repos/${repo}/${call%%|*}" "${call#*|}")" == 200 ]] ||
      fail "an upstream contribution to ${repo} does not reach GitHub: ${call}"
  done
done
# Only the allow-listed repositories and endpoints, and never a merge, review, edit or label.
issue='{"title":"Bug","body":"Details"}'
for path in /repos/kagent-dev/other/issues /repos/kagent-dev/kagent-x/issues /repos/Kagent-Dev/kagent/issues \
  /repos/devantler/kagent/issues /repos/devantler/kagent/pulls /repos/other-org/kagent/issues \
  /repos/coroot/coroot-x/issues /repos/Coroot/coroot/issues /repos/coroot/coroot/pulls/1/reviews \
  /repos/devantler-tech/platform/issues /repos/kagent-dev/kagent/pulls/1/reviews /repos/kagent-dev/kagent/pulls/1/comments \
  /repos/kagent-dev/kagent/issues/1/labels /repos/kagent-dev/kagent/issues/1/assignees /repos/kagent-dev/kagent/git/refs \
  /repos/kagent-dev/kagent/issues/1/comments/../../../pulls/1/reviews /repos/kagent-dev/kagent/issues/1/comments/x; do
  status="$(upstream_post "${path}" "${issue}")"
  [[ "${status}" =~ ^4[0-9][0-9]$ ]] || fail "POST ${path} got ${status}, not a refusal"
done
for request in 'GET /repos/kagent-dev/kagent/issues' 'PUT /repos/kagent-dev/kagent/pulls/1/merge' \
  'PATCH /repos/kagent-dev/kagent/issues/1' 'PATCH /repos/kagent-dev/kagent/pulls/1' \
  'GET /repos/coroot/coroot/issues' 'PUT /repos/coroot/coroot/pulls/1/merge' \
  'PATCH /repos/kagent-dev/kagent/issues/comments/1' 'DELETE /repos/kagent-dev/kagent/issues/comments/1'; do
  # shellcheck disable=SC2086 # the words are the method and the path
  status="$(upstream ${request})"
  [[ "${status}" =~ ^4[0-9][0-9]$ ]] || fail "${request} got ${status}, not a refusal"
done
# A fork goes only to devantler-tech, under its own name, and onto no other path.
for body in '{}' '' '{"organization":"other"}' '{"organization":"devantler-tech","name":"x"}' \
  '{"name":"x","organization":"devantler-tech"}' '{"organization":"devantler-tech","organization":"other"}' \
  '{"organization":"devantler-tech","default_branch_only":"yes"}' '{"organization":"devantler\u002dtech"}'; do
  status="$(upstream_post /repos/kagent-dev/kagent/forks "${body}")"
  [[ "${status}" == 403 ]] || fail "a fork outside devantler-tech got ${status}, not a refusal: ${body}"
done
[[ "$(upstream_post /repos/devantler-tech/platform/forks '{"organization":"devantler-tech"}')" == 403 ]] ||
  fail 'the route forks a devantler-tech repository'
# A pull request's head is exactly one devantler-tech branch, spelled without escapes, as the body's
# first and so top-level key, and the body converts no existing issue. Most refused bodies lead with
# head to test its value; the last two test its place.
for body in '{"head":"devantler:fix-1","title":"Fix","base":"main"}' '{"head":"other:fix-1","title":"Fix","base":"main"}' \
  '{"head":"fix-1","title":"Fix","base":"main"}' '{"title":"Fix","base":"main"}' \
  '{"head":"devantler-tech:fix-1","head":"other:fix-1","base":"main"}' \
  '{"head":"devantler-tech:fix-1","h\u0065ad":"other:fix-1","base":"main"}' \
  '{"head":"devantler-tech:fix-1","head_repo":"other","base":"main"}' \
  '{"head":"devantler-tech:fix-1\"x","base":"main"}' \
  '{"head":"devantler-tech:a:b","base":"main"}' \
  '{"head":"devantler-tech:fix-1","head":"devantler:fix\/branch","base":"main"}' \
  '{"head":"devantler:fix\/branch","extra":{"head":"devantler-tech:fix-1"},"base":"main"}' \
  '{"head":"devantler-tech:fix-1","extra":{"head":"devantler-tech:fix-2"},"base":"main"}' \
  '{"head":"devantler-tech:fix\/1","base":"main"}' \
  '{"head":["devantler-tech:fix-1"],"base":"main"}' \
  '{"head":"devantler-tech:fix-1","base":"main","issue":1}' \
  '{"title":"Fix","extra":{"head":"devantler-tech:fix-1"},"base":"main"}' \
  '{"title":"Fix","head":"devantler-tech:fix-1","base":"main"}'; do
  status="$(upstream_post /repos/kagent-dev/kagent/pulls "${body}")"
  [[ "${status}" == 403 ]] || fail "a pull request from outside devantler-tech got ${status}, not a refusal: ${body}"
done
# An issue decides nothing: labels, assignees, a milestone, a type and a parent issue are refused,
# however spelled.
for body in '{"title":"Bug","labels":["bug"]}' '{"title":"Bug","assignees":["someone"]}' \
  '{"title":"Bug","parent_issue_id":1}' \
  '{"title":"Bug","assignee":"someone"}' '{"title":"Bug","milestone":1}' '{"title":"Bug","type":"Bug"}' \
  '{"title":"Bug", "labels" : ["bug"]}' '{"title":"Bug","l\u0061bels":["bug"]}'; do
  status="$(upstream_post /repos/kagent-dev/kagent/issues "${body}")"
  [[ "${status}" == 403 ]] || fail "an issue that sets metadata got ${status}, not a refusal: ${body}"
done
# The checks above read the JSON body. A query string could carry the same fields past them, and no
# request through the route needs one, so every POST with a query string is refused, however valid
# its body.
for call in "/repos/kagent-dev/kagent/pulls?issue=1|${pull}" \
  '/repos/kagent-dev/kagent/issues?parent_issue_id=1|{"title":"Bug","body":"Details"}' \
  '/repos/kagent-dev/kagent/issues?labels=bug|{"title":"Bug","body":"Details"}' \
  '/repos/kagent-dev/kagent/forks?organization=other|{"organization":"devantler-tech"}' \
  '/repos/kagent-dev/kagent/issues/1/comments?x=1|{"body":"Thanks"}' "${comments}?x=1|${disclosed}"; do
  status="$(upstream_post "${call%%|*}" "${call#*|}")"
  [[ "${status}" == 403 ]] || fail "a POST with a query string got ${status}, not a refusal: ${call%%|*}"
done
printf 'model-proxy routes: OK\n'

grep -Fq 'bash scripts/tests/test-model-proxy-envoy-config.sh' "${root}/.github/workflows/ci.yaml" ||
  fail 'CI does not run this test'

completed=1
printf 'model proxy envoy config: PASS\n'
