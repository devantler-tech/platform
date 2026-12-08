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
# endpoint, and Envoy's routes against stand-in model APIs.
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
[[ "$(yq -o=json -I=0 '[.spec.template.spec.initContainers[].name]' "${deployment}")" == \
  '["openai-token-refresher","anthropic-token-refresher"]' ]] ||
  fail 'the refreshers are not exactly one for OpenAI and one for Anthropic'
curl_image=""
for provider in openai anthropic; do
  refresher=".spec.template.spec.initContainers[] | select(.name == \"${provider}-token-refresher\")"
  [[ "$(yq -o=json -I=0 "${refresher} | .command" "${deployment}")" == \
    "[\"/bin/sh\",\"/etc/model-proxy/refresh.sh\",\"${provider}\"]" ]] ||
    fail "${provider}: the refresher does not run the shared script for its provider"
  image="$(yq "${refresher} | .image" "${deployment}")"
  [[ -z "${curl_image}" || "${image}" == "${curl_image}" ]] || fail 'the refreshers run different images'
  curl_image="${image}"
  volume="$(yq "${refresher} | .volumeMounts[] | select(.mountPath == \"/var/run/secrets/${provider}.com\") | .name" \
    "${deployment}")"
  [[ "${volume}" == "${provider}-identity" ]] || fail "${provider}: the refresher does not read its identity token"
  [[ "$(yq "${refresher} | .startupProbe.exec.command | join(\" \")" "${deployment}")" == \
    "test -s /sds/${provider}.yaml" ]] || fail "${provider}: the refresher's startup does not wait for its secret"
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

# validate <bootstrap dir>: runs Envoy's own config validation, prints its output.
validate() {
  docker run --rm --network none --read-only --cap-drop ALL --security-opt no-new-privileges \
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

# The refresher, run for one provider against a stand-in token endpoint. The stand-in curl records
# each request and answers as $MODE says; the stand-in sleep ends the refresher at its 30-second
# wait for the next rotation, so one run covers exactly one identity token.
stub="${work}/stub"
mkdir -p "${stub}"
cat >"${stub}/curl" <<'STUB'
#!/bin/sh
n=$(($(ls /out | grep -c '[.]url$') + 1))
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
[ "$1" != 30 ] || kill "$PPID"
STUB
chmod 0755 "${stub}/curl" "${stub}/sleep"
mkdir -p "${work}/refresh-config"
yq '.data["refresh.sh"]' "${config_map}" >"${work}/refresh-config/refresh.sh"
chmod -R a+rX "${work}/stub" "${work}/refresh-config"

# refresh <provider> <mode>: runs one rotation in a fresh directory, which it prints.
refresh() {
  local dir
  dir="$(mktemp -d "${work}/refresh-$1-$2.XXXXXX")"
  mkdir -p "${dir}/identity" "${dir}/out" "${dir}/sds"
  printf 'identity-jwt' >"${dir}/identity/token"
  chmod -R a+rwX "${dir}"
  # --init: a shell that is the container's first process ignores the stand-in sleep's signal.
  docker run --rm --init --network none --read-only --cap-drop ALL --security-opt no-new-privileges --user 65532:65532 \
    -e MODE="$2" -e PATH=/stub:/usr/local/bin:/usr/bin:/bin \
    -e OPENAI_IDENTITY_PROVIDER_ID=idp_stand_in -e OPENAI_SERVICE_ACCOUNT_ID=user-stand-in \
    -e ORGANIZATION_ID=org-stand-in -e WORKSPACE_ID=wrkspc-stand-in -e SERVICE_ACCOUNT_ID=svac-stand-in \
    -e FEDERATION_RULE_ID=fdrl-stand-in \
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

# Retries follow each provider's rule. A judged token is never presented again: OpenAI judges a
# token with a complete 4xx answer other than a rate limit, while Anthropic spends a token on any
# answer and so gets it once. A connection that fails is tried three times.
for expectation in 'openai denied 1' 'openai limited 3' 'openai down 3' \
  'anthropic denied 1' 'anthropic limited 1' 'anthropic down 3'; do
  read -r provider mode count <<<"${expectation}"
  dir="$(refresh "${provider}" "${mode}")"
  [[ "$(requests "${dir}")" == "${count}" ]] ||
    fail "${provider}: a ${mode} exchange was tried $(requests "${dir}") times, not ${count}: $(cat "${dir}/log")"
done
printf 'model-proxy refreshers: OK\n'

# Each provider's token reaches only its model API. On the OpenAI port it rides only on model calls
# and reads of the model list, and no header may choose another project or turn a model call into
# another method. On the Anthropic port it rides only on the Messages API, and the gateway's
# placeholder key is dropped. Envoy runs the shipped routes with every upstream replaced by a
# stand-in answer; a request that reaches for another endpoint, with a dot segment, an encoded
# slash, a lookalike path or another method, must not get one. The requests that may pass show
# that the stand-in answers, so a refusal means something.
removed="$(yq '.data["envoy.yaml"]' "${config_map}" |
  yq -o=json -I=0 '[.static_resources.listeners[] | {"listener": .name, "removed": [.. | select(tag == "!!map" and has("request_headers_to_remove")) | .request_headers_to_remove]}]')"
[[ "${removed}" == '[{"listener":"openai","removed":[["openai-organization","openai-project","x-http-method-override","x-http-method","x-method-override"]]},{"listener":"anthropic","removed":[["x-api-key"]]}]' ]] ||
  fail "a header that chooses another project or method, or the placeholder key, reaches a provider: ${removed}"
routes="${work}/routes"
mkdir -p "${routes}"
yq '.data["envoy.yaml"]' "${config_map}" |
  yq '(.. | select(tag == "!!map" and has("route"))) |=
    (del(.route) | .direct_response = {"status": 200, "body": {"inline_string": "upstream"}})' >"${routes}/envoy.yaml"
[[ "$(yq '[.. | select(tag == "!!map" and has("direct_response")) | select(.direct_response.status == 200)] | length' \
  "${routes}/envoy.yaml")" == 7 ]] || fail 'the proxied routes are not the seven this check expects'
chmod -R a+rX "${routes}"
proxy="$(docker run -d --network none --read-only --cap-drop ALL --security-opt no-new-privileges \
  --mount "type=bind,src=${routes},dst=/etc/model-proxy,readonly" \
  --mount "type=bind,src=${bootstrap}/sds,dst=/sds,readonly" \
  "${envoy_image}" --config-path /etc/model-proxy/envoy.yaml --log-level warn)"
# answer <port> <method> <path>: the status the proxy gives for the path exactly as written.
answer() {
  docker run --rm --network "container:${proxy}" --read-only --cap-drop ALL --entrypoint curl "${curl_image}" \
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
printf 'model-proxy routes: OK\n'

grep -Fq 'bash scripts/tests/test-model-proxy-envoy-config.sh' "${root}/.github/workflows/ci.yaml" ||
  fail 'CI does not run this test'

completed=1
printf 'model proxy envoy config: PASS\n'
