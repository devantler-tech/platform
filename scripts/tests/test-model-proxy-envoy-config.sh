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

grep -Fq 'bash scripts/tests/test-model-proxy-envoy-config.sh' "${root}/.github/workflows/ci.yaml" ||
  fail 'CI does not run this test'

completed=1
printf 'model proxy envoy config: PASS\n'
