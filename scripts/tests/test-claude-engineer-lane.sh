#!/usr/bin/env bash
# Prove the Claude lane's limits (k8s/providers/hetzner/apps/claude-engineer, devantler-tech/monorepo#4940).
#
# 1. Its rendered manifests: the subscription wrapper is switched on, the effort is set, nothing the
#    sandbox may reach bills per token or serves another lane, and it has no schedule.
# 2. The sign-in store, in its own image: it answers only with the store's credential, says nothing
#    else is there, and is up before the sign-in exists, when it answers that there is none.
set -euo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
lane="${root}/k8s/providers/hetzner/apps/claude-engineer"
work="$(mktemp -d)"
container=""
completed=0
# Remove everything on exit, and fail any exit that did not reach the final PASS.
cleanup() {
  if [[ -n "${container}" ]]; then docker rm -f "${container}" >/dev/null 2>&1 || true; fi
  rm -rf "${work}"
  if [[ "${completed}" != 1 ]]; then
    printf 'FAIL: Claude lane: aborted before completion\n' >&2
    exit 1
  fi
}
trap cleanup EXIT
# Print one failure reason and stop.
fail() {
  printf 'FAIL: Claude lane: %s\n' "$1" >&2
  exit 1
}
for tool in docker jq kubectl yq; do
  command -v "${tool}" >/dev/null || fail "${tool} is required"
done

kubectl kustomize "${lane}" >"${work}/rendered.yaml"
# Print one rendered object, by kind and name, as JSON.
object() { kind="$1" name="$2" yq -o=json -I=0 'select(.kind == strenv(kind) and .metadata.name == strenv(name))' "${work}/rendered.yaml"; }
# Fail unless a jq condition holds for the object on standard input.
holds() { jq -e "$2" >/dev/null || fail "$1"; }
store=http://claude-sign-in.agentic-engineer.svc.cluster.local:8080

object Harness claude-subscription | holds 'the harness is another runtime' '(.spec | keys == ["claude", "env", "substrate", "workload"]) and .spec.claude == {}'
object Harness claude-subscription | holds 'the harness does not run the wrapper signed in, at the set effort' \
  "(.spec.env | map({(.name): .value}) | add) == {\"LANE_SIGN_IN_URL\": \"${store}/token\", \"CLAUDE_CODE_EFFORT_LEVEL\": \"xhigh\", \"CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC\": \"1\"} and .spec.substrate.workerPoolRef.name == \"claude-engineer\" and (.spec.workload.image | test(\"^ghcr.io/devantler-tech/platform-kagent-claude-harness@sha256:[0-9a-f]{64}\$\")) and (.spec.workload | keys == [\"image\"])"
object ModelConfig claude-subscription | holds 'the model is not the approved one on its own address, with a key that is none' \
  '.spec == {"provider": "Anthropic", "model": "claude-opus-5-5", "apiKeySecret": "model-placeholder", "apiKeySecretKey": "api-key"}'
placeholder="$(yq -o=json -I=0 '.spec' "${root}/k8s/providers/hetzner/apps/agentic-engineer/external-secret-model-placeholder.yaml")"
holds 'the key kagent requires is not a random one' '.dataFrom[0].sourceRef.generatorRef.kind == "Password" and (has("data") | not) and (has("secretStoreRef") | not)' <<<"${placeholder}"
object AgentTemplate claude-engineer | holds 'the agent asks another model or has tools' '(.spec | keys == ["modelConfig", "systemPrompt"]) and .spec.modelConfig.name == "claude-subscription"'
object Agent claude-engineer | holds 'the agent names other egress policies or another harness' \
  '(.spec.egressPolicyRefs == [{"name": "claude-sign-in"}, {"name": "claude-engineer-github"}]) and .spec.harnessRef.name == "claude-subscription"'
origins="$(yq -o=json -I=0 '[select(.kind == "EgressPolicy").spec.destinations[].origin]' "${work}/rendered.yaml" | jq -sc 'add | sort')"
[[ "${origins}" == "[\"${store}\",\"https://api.github.com\",\"https://github.com\"]" ]] || fail "the sandbox may reach something else: ${origins}"
object EgressPolicy claude-engineer-github | holds 'the proof has a GitHub credential' 'all(.spec.destinations[]; has("authentication") | not)'
object EgressPolicy claude-sign-in | holds 'the store is reached with another credential' '.spec.destinations[0].authentication == {"header": "Authorization", "prefix": "Basic ", "secretKeyRef": {"name": "claude-sign-in-access", "key": "basic"}}'
object Agent claude-engineer | holds 'the agent uses another template' \
  '(.spec | keys == ["egressPolicyRefs", "harnessRef", "template"]) and .spec.template == {"ref": {"name": "claude-engineer"}}'
object ExternalSecret claude-sign-in-access | holds 'the store checks another user than the gateway sends' \
  '(.spec.target.template.data.htpasswd | test("htpasswd \"claude-engineer\" .password")) and (.spec.target.template.data.basic | test("printf \"claude-engineer:%s\" .password"))'
# What production applies: the lane is in its layer, the gateway may reach the store, and no other egress
# policy covers it. An origin is a whole host, or starts with one wildcard label.
for layer in apps infrastructure; do
  kubectl kustomize "${root}/k8s/providers/hetzner/${layer}" >"${work}/${layer}.yaml"
done
[[ "$(yq 'select(.kind == "Agent" and .metadata.name == "claude-engineer").metadata.name' "${work}/apps.yaml")" == claude-engineer ]] ||
  fail 'the layer does not have the lane'
yq -o=json -I=0 'select(.kind == "CiliumNetworkPolicy" and .metadata.name == "allow-egress-gateway")' "${work}/infrastructure.yaml" |
  holds 'the gateway may not reach the store' '[.spec.egress[] | select(.toEndpoints[0].matchLabels["app.kubernetes.io/name"] == "claude-sign-in")] == [{"toEndpoints": [{"matchLabels": {"k8s:io.kubernetes.pod.namespace": "agentic-engineer", "app.kubernetes.io/name": "claude-sign-in"}}], "toPorts": [{"ports": [{"port": "8080", "protocol": "TCP"}]}]}]'
yq -o=json -I=0 'select(.kind == "EgressPolicy")' "${work}/apps.yaml" >"${work}/egress.json"
jq -se '(map(select(.metadata.name == "claude-sign-in")) | length == 1) and (length >= 4)' "${work}/egress.json" >/dev/null || fail 'the egress policies were not all examined'
jq -se '[.[] | select(.metadata.name != "claude-sign-in") | .spec.destinations[].origin | select(test("//(claude-sign-in|[*])[.]agentic-engineer[.]svc"))] == []' "${work}/egress.json" >/dev/null ||
  fail 'another egress policy covers the store'
# No other agent may name the store, and nothing here runs on its own.
if grep -rl 'claude-sign-in' "${root}/k8s" --include='*.yaml' | grep -v -e "^${lane}/" -e '/cilium-network-policy' | grep -q .; then
  fail 'something outside the lane names the sign-in store'
fi
[[ -z "$(yq 'select(.kind == "Job" or .kind == "CronJob").metadata.name' "${work}/rendered.yaml")" ]] ||
  fail 'the lane runs something on its own'
object ExternalSecret claude-sign-in | holds 'the sign-in comes from elsewhere, or goes elsewhere' '.spec == {"refreshInterval": "10m", "secretStoreRef": {"kind": "ClusterSecretStore", "name": "openbao"}, "target": {"name": "claude-sign-in", "creationPolicy": "Owner"}, "data": [{"secretKey": "token", "remoteRef": {"key": "apps/kagent/claude-sign-in", "property": "token"}}]}'
[[ "$(yq -o=json -I=0 'select(.kind == "ExternalSecret" and .spec.secretStoreRef) | .metadata.name' "${work}/rendered.yaml")" == '"claude-sign-in"' ]] || fail 'the lane reads another stored value'

network="$(object CiliumNetworkPolicy allow-claude-sign-in)"
holds 'the store reaches something, or takes requests from more than the gateway' '.spec.enableDefaultDeny == {"ingress": true, "egress": true} and (.spec | has("egress") | not) and .spec.ingress == [{"fromEndpoints": [{"matchLabels": {"app": "atenet-egress", "k8s:io.kubernetes.pod.namespace": "ate-system"}}], "toPorts": [{"ports": [{"port": "8080", "protocol": "TCP"}]}]}] and .spec.endpointSelector == {"matchLabels": {"app.kubernetes.io/name": "claude-sign-in"}}' <<<"${network}"
deployment="$(object Deployment claude-sign-in)"
pod="$(jq -c '.spec.template.spec' <<<"${deployment}")"
holds 'the store is not selected by its policy, or gets a Kubernetes token' '.spec.template.metadata.labels["app.kubernetes.io/name"] == "claude-sign-in" and .spec.template.spec.automountServiceAccountToken == false' <<<"${deployment}"
holds 'the store waits for the sign-in, or shows more than it' '[.volumes[] | select(.name == "sign-in").secret | .optional == true and .secretName == "claude-sign-in" and .items == [{"key": "token", "path": "token"}]] == [true]' <<<"${pod}"
holds 'the store does not check who asks' '[.containers[].args[]] | any(. == "--htpasswd=/access/htpasswd") and any(. == "--read-only")' <<<"${pod}"
image="$(jq -r '.containers[0].image' <<<"${pod}")"
[[ "${image}" =~ @sha256:[0-9a-f]{64}$ ]] || fail "the store's image is not pinned: ${image}"

# The store as it runs, with the link a mounted Secret has.
mkdir -p "${work}/box/data"
jq -r '.containers[0].args | map(@sh) | join(" ")' <<<"${pod}" >"${work}/box/args"
# The image has no htpasswd, so the hash is made by the one that has.
hash="$(docker run --rm --network none --entrypoint htpasswd docker.io/library/httpd:2.4.66-alpine@sha256:968c8b4098fcecb473762b45f6c541a3b2b2cfab2caccb1edbd2cece071ef160 -nbB claude-engineer secret-value 2>/dev/null)" ||
  fail 'the test credential could not be made'
cat >"${work}/box/driver.sh" <<DRIVER
#!/bin/sh
set -eu
mkdir -p /sign-in /access /tmp/cache
printf '%s\n' '${hash}' >/access/htpasswd
eval "rclone \$(cat /box/args)" >/box/log 2>&1 &
DRIVER
cat >>"${work}/box/driver.sh" <<'DRIVER'
ask() { wget -q -O - "$@" "http://127.0.0.1:8080/token" 2>&1; }
good="--header=Authorization: Basic $(printf 'claude-engineer:secret-value' | base64)"
bad="--header=Authorization: Basic $(printf 'claude-engineer:other-value' | base64)"
tries=0
until ask "${good}" 2>&1 | grep -q 404; do
  tries=$((tries + 1)); test "${tries}" -lt 50 || { echo "the store is not up before the sign-in exists"; cat /box/log; exit 1; }
  sleep 0.2
done
mkdir /sign-in/..data; printf 'the-sign-in' >/sign-in/..data/token; ln -s ..data/token /sign-in/token
sleep 1
test "$(ask "${good}")" = the-sign-in || { echo "the sign-in is not handed out: $(ask "${good}")"; exit 1; }
for who in "${bad}" "--header=X: y"; do if ask "${who}" | grep -q the-sign-in; then echo "the sign-in is handed to anyone"; exit 1; fi; done
wget -q -O - "${good}" --post-data=x http://127.0.0.1:8080/token >/dev/null 2>&1 && { echo "the store can be written to"; exit 1; }
test "$(cat /sign-in/..data/token)" = the-sign-in || { echo "the sign-in was changed"; exit 1; }
echo done
DRIVER
container="$(docker create --network none --entrypoint sh "${image}" /box/driver.sh)"
docker cp -q "${work}/box" "${container}:/box"
docker start -a "${container}" >"${work}/out" 2>&1 || {
  cat "${work}/out" >&2
  fail 'a case of the store failed'
}
[[ "$(tail -n 1 "${work}/out")" == 'done' ]] || {
  cat "${work}/out" >&2
  fail 'the cases of the store did not all run'
}
completed=1
printf 'PASS: Claude lane\n'
