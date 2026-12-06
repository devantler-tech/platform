#!/usr/bin/env bash
# Prove the agents' model proxies start on the Envoy they ship with.
#
# Each proxy's bootstrap reads its bearer token through a file-based SDS secret. Without a node
# identity, Envoy rejects that config at startup, so the Anthropic proxy crash-looped and failed
# the merge group's prod deploy (devantler-tech/platform#5905). For each proxy, this validates the
# ConfigMap's bootstrap with the Deployment's own pinned Envoy image, against a placeholder token
# in the shape its token refresher writes, and checks that dropping the node identity fails the
# same validation.
set -euo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
agents="${root}/k8s/providers/hetzner/infrastructure/agents"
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
for tool in docker yq; do
  command -v "${tool}" >/dev/null || fail "${tool} is required"
done

# check <name> <deployment> <config map> <secret name> <sds file>: validates one proxy.
check() {
  local name="$1" deployment="$2" config_map="$3" secret="$4" sds_file="$5"
  local dir="${work}/${name}" image config_path config_dir out
  image="$(yq '.spec.template.spec.containers[] | select(.name == "envoy") | .image' "${deployment}")"
  [[ "${image}" == docker.io/envoyproxy/envoy:*@sha256:* ]] || fail "${name}: unexpected envoy image: ${image}"
  # shellcheck disable=SC2016 # $a is a yq variable, not a shell one.
  config_path="$(yq '.spec.template.spec.containers[] | select(.name == "envoy") | .args as $a |
    $a[($a | to_entries | map(select(.value == "--config-path")) | .[0].key) + 1]' "${deployment}")"
  [[ "${config_path}" == "/etc/${name}/envoy.yaml" ]] || fail "${name}: unexpected config path: ${config_path}"
  config_dir="$(dirname "${config_path}")"

  mkdir -p "${dir}/good" "${dir}/bad" "${dir}/sds"
  yq '.data["envoy.yaml"]' "${config_map}" >"${dir}/good/envoy.yaml"
  yq 'del(.node)' "${dir}/good/envoy.yaml" >"${dir}/bad/envoy.yaml"
  grep -q "path: /sds/${sds_file}" "${dir}/good/envoy.yaml" || fail "${name}: the bootstrap no longer reads the SDS token file"
  grep -q "name: ${secret}$" "${dir}/good/envoy.yaml" || fail "${name}: the bootstrap no longer reads the ${secret} secret"
  # The refresher's secret shape, with a placeholder in place of the token.
  printf 'resources:\n- "@type": type.googleapis.com/envoy.extensions.transport_sockets.tls.v3.Secret\n  name: %s\n  generic_secret:\n    secret:\n      inline_string: "Bearer placeholder"\n' \
    "${secret}" >"${dir}/sds/${sds_file}"
  grep -Fq "name: ${secret}\n  generic_secret:" "${config_map}" ||
    fail "${name}: the token refresher no longer writes the secret shape this test stands in for"
  chmod -R a+rX "${dir}"

  # validate <bootstrap dir>: runs Envoy's own config validation, prints its output.
  validate() {
    docker run --rm --network none --read-only --cap-drop ALL --security-opt no-new-privileges \
      --mount "type=bind,src=$1,dst=${config_dir},readonly" \
      --mount "type=bind,src=${dir}/sds,dst=/sds,readonly" \
      "${image}" --mode validate --config-path "${config_path}" 2>&1
  }

  out="$(validate "${dir}/good")" || fail "${name}: Envoy rejects the shipped bootstrap: $(tail -c 600 <<<"${out}")"
  grep -q "configuration '${config_path}' OK" <<<"${out}" ||
    fail "${name}: Envoy did not confirm the bootstrap: $(tail -c 600 <<<"${out}")"

  # Negative control: the same bootstrap without its node identity is the #5905 crash.
  if out="$(validate "${dir}/bad")"; then
    fail "${name}: validation accepts a bootstrap without a node identity, so it cannot catch the startup crash"
  fi
  grep -q "node 'id' and 'cluster' are required" <<<"${out}" ||
    fail "${name}: the node-less bootstrap failed for another reason: $(tail -c 600 <<<"${out}")"
  printf '%s: OK\n' "${name}"
}

check anthropic-proxy "${agents}/claude-api/deployment-anthropic-proxy.yaml" \
  "${agents}/claude-api/config-map-anthropic-proxy.yaml" anthropic-authorization anthropic.yaml
check model-proxy "${agents}/model-proxy/deployment.yaml" \
  "${agents}/model-proxy/config-map.yaml" openai-authorization openai.yaml

# The OpenAI proxy carries its token only on model calls and reads of the model list. No header
# may choose another project or turn a model call into another method. Envoy runs
# the shipped routes with every upstream replaced by a stand-in answer; a request that reaches for
# another endpoint, with a dot segment, an encoded slash, a lookalike path or another method, must
# not get one. The requests that may pass show that the stand-in answers, so a refusal means something.
removed="$(yq '.data["envoy.yaml"]' "${agents}/model-proxy/config-map.yaml" |
  yq -o=json -I=0 '[.. | select(tag == "!!map" and has("request_headers_to_remove")) | .request_headers_to_remove]')"
[[ "${removed}" == '[["openai-organization","openai-project","x-http-method-override","x-http-method","x-method-override"]]' ]] ||
  fail "model-proxy: a header that chooses another project or method reaches OpenAI: ${removed}"
routes="${work}/routes"
mkdir -p "${routes}"
yq '.data["envoy.yaml"]' "${agents}/model-proxy/config-map.yaml" |
  yq '(.. | select(tag == "!!map" and has("route"))) |=
    (del(.route) | .direct_response = {"status": 200, "body": {"inline_string": "upstream"}})' >"${routes}/envoy.yaml"
[[ "$(yq '[.. | select(tag == "!!map" and has("direct_response")) | select(.direct_response.status == 200)] | length' \
  "${routes}/envoy.yaml")" == 5 ]] || fail 'model-proxy: the proxied routes are not the five this check expects'
chmod -R a+rX "${routes}"
envoy_image="$(yq '.spec.template.spec.containers[] | select(.name == "envoy") | .image' "${agents}/model-proxy/deployment.yaml")"
curl_image="$(yq '.spec.template.spec.initContainers[] | select(.name == "token-refresher") | .image' \
  "${agents}/model-proxy/deployment.yaml")"
proxy="$(docker run -d --network none --read-only --cap-drop ALL --security-opt no-new-privileges \
  --mount "type=bind,src=${routes},dst=/etc/model-proxy,readonly" \
  --mount "type=bind,src=${work}/model-proxy/sds,dst=/sds,readonly" \
  "${envoy_image}" --config-path /etc/model-proxy/envoy.yaml --log-level warn)"
# answer <method> <path>: the status the proxy gives for the path exactly as written.
answer() {
  docker run --rm --network "container:${proxy}" --read-only --cap-drop ALL --entrypoint curl "${curl_image}" \
    -sS -o /dev/null -w '%{http_code}' --max-time 5 --path-as-is -X "$1" "http://127.0.0.1:8080$2" 2>/dev/null || true
}
for _ in {1..30}; do
  [[ "$(answer GET /v1/models)" == 200 ]] && break
  sleep 1
done
for request in 'GET /v1/models' 'GET /v1/models/gpt-6.2-sol' 'GET //v1//models' 'POST /v1/responses' \
  'POST /v1/responses/compact' 'POST /v1/chat/completions'; do
  # shellcheck disable=SC2086 # the words are the method and the path
  [[ "$(answer ${request})" == 200 ]] || fail "model-proxy: ${request} does not reach the model API"
done
for request in 'POST /v1/models' 'DELETE /v1/models/ft:gpt-6.2-sol:x' 'GET /v1/models/..' 'GET /v1/models/../files' \
  'GET /v1/models/%2e%2e/files' 'GET /v1/models%2Ffiles' 'GET /v1/modelsX' 'GET /v1/models/x/y' \
  'POST /v1/files' 'POST /v1/responses/../files' 'POST /v1/responses/x' 'GET /v1/chat/completions' \
  'GET /v1/responses' 'DELETE /v1/responses'; do
  # shellcheck disable=SC2086 # the words are the method and the path
  status="$(answer ${request})"
  [[ "${status}" =~ ^4[0-9][0-9]$ ]] || fail "model-proxy: ${request} got ${status}, not a refusal"
done
printf 'model-proxy routes: OK\n'

grep -Fq 'bash scripts/tests/test-model-proxy-envoy-config.sh' "${root}/.github/workflows/ci.yaml" ||
  fail 'CI does not run this test'

completed=1
printf 'model proxy envoy config: PASS\n'
