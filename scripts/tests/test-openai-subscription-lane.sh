#!/usr/bin/env bash
# Prove the OpenAI subscription lane's limits (devantler-tech/monorepo#4853).
#
# 1. Its rendered manifests: both roles' Agents on the provider's template and the OpenAI providers'
#    shared harness, a model with no address and a key that is none, the plan's addresses without a
#    credential, each role's own store, and a sign-in store kagent cannot read.
# 2. The sign-in store, in its own images: the seed step takes a new sign-in once and never puts back
#    one it took before, and lane-state's sign-in client restores, refreshes and saves the sign-in
#    against the store as it runs, with no credential. Each run's report in the role store says how
#    it ended: a run the plan refused names Codex's class for the refusal, never the provider's text.
set -euo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
agents="${root}/k8s/providers/hetzner/infrastructure/agents"
lane="${agents}/openai-subscription"
# An explicit template also makes BSD mktemp honor a Docker-visible TMPDIR.
work="$(mktemp -d "${TMPDIR:-/tmp}/openai-subscription-lane.XXXXXX")"
containers=()
completed=0
# Remove everything on exit, and fail any exit that did not reach the final PASS.
cleanup() {
  local name
  for name in "${containers[@]}"; do
    docker rm -f "${name}" >/dev/null 2>&1 || true
  done
  rm -rf "${work}"
  if [[ "${completed}" != 1 ]]; then
    printf 'FAIL: OpenAI subscription lane: aborted before completion\n' >&2
    exit 1
  fi
}
trap cleanup EXIT
# Print one failure reason and stop.
fail() {
  printf 'FAIL: OpenAI subscription lane: %s\n' "$1" >&2
  exit 1
}
for tool in curl docker go jq kubectl yq; do
  command -v "${tool}" >/dev/null || fail "${tool} is required"
done

kubectl kustomize "${lane}" >"${work}/rendered.yaml"
kubectl kustomize "${agents}" >"${work}/catalog.yaml"
# Print one rendered object, by kind and name, as JSON.
object() { kind="$1" name="$2" yq -o=json -I=0 'select(.kind == strenv(kind) and .metadata.name == strenv(name))' "${work}/rendered.yaml"; }
# The same from the whole agent catalog.
shared() { kind="$1" name="$2" yq -o=json -I=0 'select(.kind == strenv(kind) and .metadata.name == strenv(name))' "${work}/catalog.yaml"; }
# Fail unless a jq condition holds for the object on standard input.
holds() {
  local reason="$1" condition="$2"
  shift 2
  jq -e "$@" "${condition}" >/dev/null || fail "${reason}"
}
store=http://openai-sign-in.kagent-credentials.svc.cluster.local:8080

[[ "$(yq -N '.kind + "/" + .metadata.name' "${work}/rendered.yaml" | sort | paste -sd ' ' -)" == 'Agent/agent-improver-openai-subscription Agent/agentic-engineer-openai-subscription Agent/agentic-engineer-openai-subscription-2 Agent/agentic-engineer-openai-subscription-3 AgentTemplate/openai-subscription CiliumNetworkPolicy/allow-openai-sign-in Deployment/openai-sign-in EgressPolicy/openai-sign-in ExternalSecret/openai-sign-in ModelConfig/openai-subscription PersistentVolumeClaim/openai-sign-in Service/openai-sign-in' ]] ||
  fail 'the lane has another object than its Agents, template, model, plan addresses and sign-in store'

# The model names no address, so a run reaches no per-token endpoint of its own, and its key is none.
object ModelConfig openai-subscription | holds 'the model has an address or a key that could be real' '
  .metadata.namespace == "agentic-engineer" and .spec == {"provider": "OpenAI", "model": "gpt-6.2-sol",
    "apiKeySecret": "model-placeholder", "apiKeySecretKey": "api-key",
    "openAI": {"apiFormat": "responses"}}'
placeholder="$(yq -o=json -I=0 '.spec' "${agents}/shared/external-secret-model-placeholder.yaml")"
holds 'the key kagent requires is not a random one' '.dataFrom[0].sourceRef.generatorRef.kind == "Password" and (has("data") | not) and (has("secretStoreRef") | not)' <<<"${placeholder}"
# The template is the OpenAI API's with the subscription's model: the same context and native package.
api_template="$(shared AgentTemplate openai-api)"
# shellcheck disable=SC2016 # $api is a jq argument.
object AgentTemplate openai-subscription | holds 'the template differs from the API one in more than its model' '
  .spec.modelConfig == {"name": "openai-subscription"} and (.spec | del(.modelConfig)) == ($api.spec | del(.modelConfig))
  and .spec.systemPromptFrom == {"name": "agent-context", "key": "system-prompt"}
' --argjson api "${api_template}"
# Both templates use the same mounted OCI image. The Codex wrapper needs its
# exact reference to locate and verify the installed role.
plugin_oci="$(jq -er '.spec.plugins[0].source.oci' <<<"${api_template}")"
# shellcheck disable=SC2016 # $plugin is a jq argument.
shared Harness openai | holds 'the Codex harness must receive the shared OCI plugin reference' '
  [.spec.env[] | select(.name == "LANE_PLUGIN_OCI")] ==
    [{name: "LANE_PLUGIN_OCI", value: $plugin}]
' --arg plugin "${plugin_oci}"
shared Harness openai | holds 'the subscription is not paced against its week' '
  [.spec.env[] | select(.name | startswith("LANE_PACE_"))] ==
    [{name: "LANE_PACE_LEAD", value: "144h"}, {name: "LANE_PACE_RESERVE", value: "5"},
     {name: "LANE_PACE_SLACK", value: "15"}, {name: "LANE_PACE_FAST", value: "1"}]
'
shared Harness openai | holds "a run holds the plan's sign-in although it could use a copy" '
  [.spec.env[] | select(.name == "LANE_SIGN_IN_SHARE").value] == ["5h"]
'
# The maintainer allowed up to three, and a run's memory limit is shared by all of them.
shared Harness openai | holds 'the Engineers have another number of helpers' '
  [.spec.env[] | select(.name == "LANE_HELPERS").value] == ["1"]
'
# The plan's addresses, reached with the sign-in the run holds: the gateway adds nothing.
# shellcheck disable=SC2016 # $store is a jq argument.
object EgressPolicy openai-sign-in | holds 'the plan or its store is reached another way, or with a credential' \
  '.metadata.namespace == "agentic-engineer" and .spec == {"destinations": [{"origin": $store}, {"origin": "https://chatgpt.com"}, {"origin": "https://auth.openai.com"}]}' \
  --arg store "${store}"
# All share the template and, apart from its store table, the harness. Each reaches only its own role store, and neither
# reaches the API's model proxy.
# The Engineer's store is the OpenAI providers' own, so that a Claude Engineer can work meanwhile.
harness_of() { [[ "$1" == *-[23] ]] && printf openai-2 || printf openai; }
state_store() {
  case "$1" in
    agentic-engineer-openai-subscription-2) printf agentic-engineer-openai-2-lane-store ;;
    agentic-engineer-openai-subscription-3) printf agentic-engineer-openai-3-lane-store ;;
    agentic-engineer-*) printf agentic-engineer-openai-lane-store ;;
    *) printf agent-improver-lane-store ;;
  esac
}
for agent in agentic-engineer-openai-subscription agentic-engineer-openai-subscription-2 agentic-engineer-openai-subscription-3 agent-improver-openai-subscription; do
  # shellcheck disable=SC2016 # $state and $harness are jq arguments.
  object Agent "${agent}" | holds "${agent} does not use the shared template and harness, or reaches another store" '
    .metadata.namespace == "agentic-engineer" and (.spec | keys == ["egressPolicyRefs", "harnessRef", "template"])
    and .spec.template == {"ref": {"name": "openai-subscription"}} and .spec.harnessRef == {"name": $harness}
    and .spec.egressPolicyRefs == [{"name": "openai-sign-in"}, {"name": "github"}, {"name": "cluster-reader"}, {"name": $state}]
  ' --arg state "$(state_store "${agent}")" --arg harness "$(harness_of "${agent}")"
done
# Only the subscription's Agents name its sign-in, and every policy an Agent names is in the catalog.
yq -N -o=json -I=0 'select(.metadata.namespace == "agentic-engineer")' "${work}/catalog.yaml" |
  jq -se '
    (map(select(.kind == "EgressPolicy") | .metadata.name)) as $policies |
    ([.[] | select(.kind == "Agent" and any(.spec.egressPolicyRefs[]; .name == "openai-sign-in")) | .metadata.name] | sort)
      == ["agent-improver-openai-subscription", "agentic-engineer-openai-subscription", "agentic-engineer-openai-subscription-2", "agentic-engineer-openai-subscription-3"] and
    all(.[] | select(.kind == "Agent" and (.metadata.name | test("-openai-subscription(-[23])?$"))); all(.spec.egressPolicyRefs[].name; IN($policies[])))
  ' >/dev/null || fail 'another Agent names the sign-in, or an Agent names a policy the catalog lacks'

# An OpenAI and a Claude Engineer hold different stores, so neither waits for the other.
yq -N -o=json -I=0 'select(.kind == "Agent" and .metadata.namespace == "agentic-engineer")' "${work}/catalog.yaml" |
  jq -se '
    def stores($provider): [.[] | select(.metadata.name | startswith("agentic-engineer-" + $provider)) |
      [.spec.egressPolicyRefs[].name | select(endswith("-lane-store"))]] | sort;
    stores("openai-") == [["agentic-engineer-openai-2-lane-store"], ["agentic-engineer-openai-3-lane-store"], ["agentic-engineer-openai-lane-store"], ["agentic-engineer-openai-lane-store"]] and
    stores("claude-") == [["agentic-engineer-claude-2-lane-store"], ["agentic-engineer-lane-store"], ["agentic-engineer-lane-store"]]
  ' >/dev/null || fail 'an OpenAI and a Claude Engineer share a store, or one reaches another'

# The shared harness gives each OpenAI Agent its role's store, and the subscription's its sign-in.
go -C "${root}/scripts/kagent-harness/cmd/lane-state" build -mod=readonly -o "${work}/lane-state" .
bindings_of() { shared Harness "$1" | jq -er '.spec.env[] | select(.name == "LANE_MEMORY_STORE_BINDINGS").value'; }
# Everything but the table and the place for snapshots is the same in both harnesses.
same='del(.metadata.name, .spec.substrate.snapshotPolicy.location, (.spec.env[] | select(.name == "LANE_MEMORY_STORE_BINDINGS").value))'
[[ "$(shared Harness openai | jq -S "${same}")" == "$(shared Harness openai-2 | jq -S "${same}")" ]] ||
  fail "the further Engineers' harness differs from the first in more than its store table"
for agent in agentic-engineer-openai-api agent-improver-openai-api agentic-engineer-openai-subscription agentic-engineer-openai-subscription-2 agentic-engineer-openai-subscription-3 agent-improver-openai-subscription; do
  role="${agent%-openai-*}"
  want="${role} http://$(state_store "${agent}").agentic-engineer.svc.cluster.local:8080"
  [[ "${agent}" == *-subscription* ]] && want="${want} ${store}"
  bindings="$(bindings_of "$(harness_of "${agent}")")" || fail "the harness of ${agent} has no store table"
  got="$(OTEL_RESOURCE_ATTRIBUTES="gen_ai.main_agent.id=agentic-engineer/${agent}" LANE_MEMORY_STORE_BINDINGS="${bindings}" \
    "${work}/lane-state" --resolve-binding)" || fail "the harness has no valid binding for ${agent}"
  [[ "${got}" == "${want}" ]] || fail "${agent} resolves to '${got}', not '${want}'"
done

# An Agent the harness binds without a role reaches its own sign-in store and public addresses, with no
# credential from the gateway: no role's memory, nothing else in the cluster, and no way to write to GitHub.
# Its template can grant access too, so it may name a model without an address of its own and a prompt, and
# no tool, plugin or shared prompt. Everything is an allow list: what kagent adds later is refused until named.
# Print every such Agent of a catalog (JSON objects on standard input) that could do more.
beyond_no_role() {
  # shellcheck disable=SC2016 # $bindings and the names after it are jq variables.
  jq -rs --argjson bindings "$1" --arg store "${store}" '
    ["https://chatgpt.com", "https://auth.openai.com", "https://github.com", "https://api.github.com",
      "https://codeload.github.com", "https://raw.githubusercontent.com"] as $public |
    def only($allowed): type == "object" and (keys - $allowed) == [];
    (map(select(.kind == "AgentTemplate") | {key: (.metadata.namespace + "/" + .metadata.name), value: .spec}) | from_entries) as $templates |
    (map(select(.kind == "ModelConfig") | {key: (.metadata.namespace + "/" + .metadata.name), value: .spec}) | from_entries) as $models |
    (map(select(.kind == "EgressPolicy") | {key: (.metadata.namespace + "/" + .metadata.name), value: .spec.destinations}) | from_entries) as $policies |
    [.[] | select(.kind == "Agent")] as $agents |
    $bindings[] | select((.role // "") == "") as $binding |
    ([$agents[] | select(.metadata.namespace + "/" + .metadata.name == $binding.agent)]) as $bound |
    select((($bound | length) == 1 and $binding.signIn == $store and
      ($bound[0] | .metadata.namespace as $namespace | .spec |
        only(["egressPolicyRefs", "harnessRef", "template"]) and (.egressPolicyRefs | length) > 0 and
        all(.egressPolicyRefs[]; $policies[$namespace + "/" + .name] as $destinations |
          ($destinations | length) > 0 and all($destinations[]; only(["origin"]) and (.origin | IN($store, $public[])))) and
        (.template | only(["inline", "ref"]) and length == 1) and
        ((.template.inline // $templates[$namespace + "/" + .template.ref.name]) |
          only(["description", "modelConfig", "systemPrompt"]) and
          ($models[$namespace + "/" + .modelConfig.name] |
            only(["apiKeySecret", "apiKeySecretKey", "model", "openAI", "provider"]) and .provider == "OpenAI" and
            .apiKeySecret == "model-placeholder" and .openAI == {apiFormat: "responses"})))) | not) |
    $binding.agent'
}
catalog="$(yq -N -o=json -I=0 '.' "${work}/catalog.yaml")"
[[ -z "$(beyond_no_role "${bindings}" <<<"${catalog}")" ]] || fail 'an Agent without a role can reach more than its sign-in and public addresses'
# Controls: the check accepts an Agent with a sign-in and public addresses, and finds each thing too many.
plain='{"kind":"Agent","metadata":{"namespace":"agentic-engineer","name":"plain"},"spec":{"egressPolicyRefs":[{"name":"openai-sign-in"},{"name":"public"}],"harnessRef":{"name":"openai"},"template":{"ref":{"name":"plain"}}}}
{"kind":"AgentTemplate","metadata":{"namespace":"agentic-engineer","name":"plain"},"spec":{"modelConfig":{"name":"openai-subscription"},"systemPrompt":"Work."}}
{"kind":"EgressPolicy","metadata":{"namespace":"agentic-engineer","name":"public"},"spec":{"destinations":[{"origin":"https://github.com"}]}}'
plain_bindings="$(jq -c --arg store "${store}" '. + [{agent: "agentic-engineer/plain", signIn: $store}]' <<<"${bindings}")"
[[ -z "$(beyond_no_role "${plain_bindings}" <<<"${catalog}"$'\n'"${plain}")" ]] || fail 'test control: a plain Agent without a role is refused'
for extra in github agentic-engineer-lane-store agent-improver-lane-store cluster-reader missing; do
  [[ "$(beyond_no_role "${plain_bindings}" <<<"${catalog}"$'\n'"${plain/\"name\":\"openai-sign-in\"/\"name\":\"${extra}\"}")" == agentic-engineer/plain ]] ||
    fail "test control: an Agent without a role may use the policy ${extra}"
done
# refused <what> <from> <to>: the plain Agent with one thing changed is found.
refused() {
  local changed="${plain/"$2"/"$3"}"
  [[ "${changed}" != "${plain}" ]] || fail "test control: nothing was changed for $1"
  [[ "$(beyond_no_role "${plain_bindings}" <<<"${catalog}"$'\n'"${changed}")" == agentic-engineer/plain ]] || fail "test control: an Agent without a role may have $1"
}
public='{"origin":"https://github.com"}'
template='"systemPrompt":"Work."'
refused 'a public address nobody named' "${public}" '{"origin":"https://example.com"}'
refused 'a credential from the gateway' "${public}" '{"origin":"https://github.com","authentication":{"header":"Authorization"}}'
refused 'a rule nobody knows' "${public}" '{"origin":"https://github.com","rules":[]}'
refused 'a workspace' '"harnessRef"' '"workspace":{},"harnessRef"'
refused 'no address at all' '{"name":"openai-sign-in"},{"name":"public"}' ''
refused 'a missing template' '"ref":{"name":"plain"}' '"ref":{"name":"other"}'
refused 'the portfolio template' '"ref":{"name":"plain"}' '"ref":{"name":"openai-subscription"}'
refused 'an inline template with tools' '"ref":{"name":"plain"}' '"inline":{"modelConfig":{"name":"openai-subscription"},"tools":[]}'
refused 'tools' "${template}" '"tools":[{"mcp":{}}]'
refused 'plugins' "${template}" '"plugins":[{"source":{"oci":"x"}}]'
refused 'a shared prompt' "${template}" '"systemPromptFrom":{"name":"agent-context","key":"system-prompt"}'
refused 'a model with an address of its own' '"modelConfig":{"name":"openai-subscription"}' '"modelConfig":{"name":"openai-api"}'
refused 'a missing model' '"modelConfig":{"name":"openai-subscription"}' '"modelConfig":{"name":"missing"}'
for role in '"role":""' '"role":null'; do
  [[ "$(beyond_no_role "$(jq -c ".[-1] += {${role}}" <<<"${plain_bindings}")" <<<"${catalog}")" == agentic-engineer/plain ]] ||
    fail "test control: a binding with ${role} is not looked at"
done
[[ "$(beyond_no_role "$(jq -c '.[-1].signIn = "http://other-sign-in.test:8080"' <<<"${plain_bindings}")" <<<"${catalog}"$'\n'"${plain}")" == agentic-engineer/plain ]] ||
  fail 'test control: an Agent without a role may hold another sign-in'
[[ "$(beyond_no_role "${plain_bindings}" <<<"${catalog}")" == agentic-engineer/plain ]] || fail 'test control: a binding without its Agent is accepted'

# kagent may read every Secret of the lane's namespace, so the sign-in and its store are in another.
for kind in Deployment Service PersistentVolumeClaim CiliumNetworkPolicy; do
  [[ "$(yq "select(.kind == \"${kind}\").metadata.namespace" "${work}/rendered.yaml")" == kagent-credentials ]] ||
    fail "the store's ${kind} is not in kagent-credentials"
done
# The file, not the render: it stays checked while ending the sign-in has taken it out of the lane.
yq -o=json -I=0 . "${lane}/external-secret-sign-in.yaml" | holds 'the sign-in comes from elsewhere, or goes elsewhere' '
  .metadata.namespace == "kagent-credentials" and .spec == {"refreshInterval": "10m",
  "secretStoreRef": {"kind": "ClusterSecretStore", "name": "openbao"}, "target": {"name": "openai-sign-in", "creationPolicy": "Owner"},
  "data": [{"secretKey": "auth.json", "remoteRef": {"key": "apps/kagent/openai-sign-in", "property": "auth.json"}}]}'
# Ending the sign-in takes the External Secret out of Git before deleting it (README.md), which
# holds only while Flux keeps one that leaves Git.
shared ExternalSecret openai-sign-in | holds 'Flux would delete the External Secret as soon as it leaves Git' \
  '.metadata.annotations["kustomize.toolkit.fluxcd.io/prune"] == "disabled"'
object PersistentVolumeClaim openai-sign-in | holds 'removing the store from Git would delete the sign-in, or backups would copy it' \
  '.metadata.annotations["kustomize.toolkit.fluxcd.io/prune"] == "disabled"
  and .metadata.labels["velero.io/exclude-from-backup"] == "true"'
object CiliumNetworkPolicy allow-openai-sign-in | holds 'something but the egress gateway reaches the store, or it connects out' '
  .spec.endpointSelector == {"matchLabels": {"app.kubernetes.io/name": "openai-sign-in"}}
  and .spec.enableDefaultDeny == {"ingress": true, "egress": true} and (.spec | has("egress") | not)
  and .spec.ingress == [{"fromEndpoints": [{"matchLabels": {"k8s:io.kubernetes.pod.namespace": "ate-system", "app": "atenet-egress"}}],
    "toPorts": [{"ports": [{"port": "8080", "protocol": "TCP"}]}]}]'
object Deployment openai-sign-in | holds 'the store asks for a credential, serves the seed record, misses its seed, or is backed up' '
  .metadata.annotations["reloader.stakater.com/auto"] == "true" and .spec.strategy == {"type": "Recreate"}
  and .spec.template.metadata.annotations["backup.velero.io/backup-volumes-excludes"] == "data"
  and (.spec.template.spec.containers | length) == 1 and (.spec.template.spec.initContainers | map(.name)) == ["seed"]
  and (.spec.template.spec.containers[0].args[0:4] == ["serve", "webdav", "/data/store", "--addr=:8080"])
  and all(.spec.template.spec.containers[0].args[]; test("htpasswd|--user|--pass") | not)
  and any(.spec.template.spec.volumes[]; .name == "seed" and .secret.secretName == "openai-sign-in" and .secret.optional == true)
  and any(.spec.template.spec.volumes[]; .name == "data" and .persistentVolumeClaim.claimName == "openai-sign-in")'
# Only the lane, the shared harness and the OpenBao rule that projects the record name the store.
outside="$(grep -rlF 'openai-sign-in' "${root}/k8s" | grep -v -e "^${lane}/" -e "^${agents}/harness-openai" \
  -e "^${root}/k8s/providers/hetzner/apps/openbao/policy-app-kagent-readonly.yaml$" || true)"
[[ -z "${outside}" ]] || fail "something outside the lane names the sign-in store: ${outside}"

# The store in its own images. The seed step runs as the store's pod runs it.
deployment="$(object Deployment openai-sign-in)"
seed_image="$(jq -er '.spec.template.spec.initContainers[0].image' <<<"${deployment}")"
seed_script="$(jq -er '.spec.template.spec.initContainers[0].args[0]' <<<"${deployment}")"
store_image="$(jq -er '.spec.template.spec.containers[0].image' <<<"${deployment}")"
# shellcheck source=/dev/null
source "${root}/scripts/tests/lib/pinned-download.shlib"
docker_download pull --quiet "${seed_image}" >/dev/null || fail "${seed_image} was not downloaded"
docker_download pull --quiet "${store_image}" >/dev/null || fail "${store_image} was not downloaded"
store_args=()
while IFS= read -r arg; do store_args+=("${arg}"); done < <(jq -er '.spec.template.spec.containers[0].args[]' <<<"${deployment}")
mkdir -p "${work}/data" "${work}/seed" "${work}/memory" "${work}/codex-home"
seed() {
  # The pod mounts the Secret read-only for its owner and group (defaultMode 0440).
  # Rewritten in place: a new file behind the bind mount can read as missing in the container.
  [[ ! -e "${work}/seed/auth.json" ]] || chmod 0640 "${work}/seed/auth.json"
  printf '%s' "$1" >"${work}/seed/auth.json"
  chmod 0440 "${work}/seed/auth.json"
  docker run --pull=never --rm --user "$(id -u):$(id -g)" --read-only --cap-drop ALL --security-opt no-new-privileges \
    --mount "type=bind,src=${work}/data,dst=/data" --mount "type=bind,src=${work}/seed,dst=/seed,readonly" \
    "${seed_image}" /bin/sh -ec "${seed_script}" >/dev/null
}
# Test values in the shape of a Codex sign-in; none is a real credential.
first='{"tokens":{"access_token":"first","refresh_token":"first-refresh"}}'
refreshed='{"tokens":{"access_token":"refreshed","refresh_token":"refreshed-refresh"}}'
second='{"tokens":{"access_token":"second","refresh_token":"second-refresh"}}'
seed "${first}"
[[ "$(cat "${work}/data/store/sign-in/auth.json")" == "${first}" ]] || fail 'the seed step did not take the first sign-in'
[[ ! -e "${work}/data/store/seeded-sha" && -s "${work}/data/seeded-sha" ]] || fail 'the seed record is missing or within the runs'\'' reach'
[[ "$(find "${work}/data/store/sign-in/auth.json" -perm 600)" != '' ]] || fail 'the seeded sign-in is not private'

# Start a store and print its address. It runs in a command substitution, so the caller registers
# the container for cleanup.
serve() {
  local name="$1" data="$2"
  shift 2
  docker run --pull=never -d --name "${name}" --user "$(id -u):$(id -g)" --read-only --tmpfs /tmp --cap-drop ALL \
    --security-opt no-new-privileges --mount "type=bind,src=${data},dst=/data" -p 127.0.0.1::8080 \
    "${store_image}" "$@" >/dev/null
  local address='' attempt
  for attempt in $(seq 1 30); do
    address="$(docker port "${name}" 8080/tcp 2>/dev/null | head -n 1 || true)"
    if [[ -n "${address}" ]] &&
      [[ "$(curl -sS --max-time 5 -o /dev/null -w '%{http_code}' -X OPTIONS "http://${address}/" 2>/dev/null || true)" == 200 ]]; then
      printf 'http://%s' "${address}"
      return
    fi
    sleep 1
  done
  fail "the store ${name} did not answer after ${attempt} tries: $(docker logs "${name}" 2>&1 | tail -c 600)"
}
suffix="$$-${RANDOM}"
containers+=("openai-sign-in-${suffix}" "openai-memory-${suffix}")
sign_in_url="$(serve "openai-sign-in-${suffix}" "${work}/data" "${store_args[@]}")"
memory_url="$(serve "openai-memory-${suffix}" "${work}/memory" serve webdav /data --addr=:8080)"
# The store asks for no credential, and takes the placeholder lane-state always sends.
[[ "$(curl -sS -o /dev/null -w '%{http_code}' -H 'Authorization: Basic kagent-credential-injected' "${sign_in_url}/sign-in/auth.json")" == 200 ]] ||
  fail 'the store refuses the placeholder the gateway passes on'
# A stand-in for Codex: it finds the stored sign-in, refreshes it in place and completes its turn.
cat >"${work}/codex.sh" <<CODEX
IFS= read -r request
test "\$(cat "\$CODEX_HOME/auth.json")" = '${first}'
printf '%s' '${refreshed}' >"\$CODEX_HOME/auth.json"
printf '%s\n' '{"jsonrpc":"2.0","id":3,"result":{"turn":{"id":"main"}}}' \
  '{"jsonrpc":"2.0","method":"turn/completed","params":{"threadId":"root","turn":{"id":"main","status":"completed"}}}'
CODEX
start='{"jsonrpc":"2.0","id":3,"method":"turn/start","params":{"threadId":"root","input":[]}}'
output="$(CODEX_HOME="${work}/codex-home" "${work}/lane-state" "${memory_url}" --codex-stdio --sign-in "${sign_in_url}" \
  /bin/sh -e "${work}/codex.sh" <<<"${start}")" || fail 'the sign-in run failed against the store'
[[ "${output}" == *'"status":"completed"'* ]] || fail 'the sign-in run did not report its completed turn'
[[ "$(cat "${work}/data/store/sign-in/auth.json")" == "${refreshed}" ]] || fail 'the refreshed sign-in was not saved to the store'
[[ ! -e "${work}/codex-home/auth.json" ]] || fail 'the run left the sign-in in its files'

# Each run leaves its report in the role's store. Print the one report there.
run_report() {
  local reports=("${work}"/memory/runs/*/report-*.md)
  [[ "${#reports[@]}" == 1 && -f "${reports[0]}" ]] || fail "want one run report in the role store, found: ${reports[*]}"
  cat "${reports[0]}"
}
# A completed run's report names no Codex error; a refused run's names Codex's class for the
# refusal, and none of the provider's own words.
refusal_text='Usage limit hit. Visit https://chatgpt.com/settings/usage or try again at Dec 11th.'
completion_reported() { grep -Fxq -- '- Outcome: completed' <<<"$1" && ! grep -q '^- Codex error:' <<<"$1"; }
refusal_reported() {
  grep -Fxq -- '- Outcome: failed' <<<"$1" && grep -Fxq -- '- Codex error: usage_limit_exceeded' <<<"$1" &&
    ! grep -Eq 'chatgpt\.com|try again|Usage limit hit' <<<"$1"
}
completed_report="$(run_report)"
completion_reported "${completed_report}" || fail "the completed run's report names an error, or no completion: ${completed_report}"
rm -rf "${work}/memory/runs"
# A stand-in for Codex past the plan's usage limit: the provider refuses the turn before any work.
cat >"${work}/codex-refused.sh" <<CODEX
IFS= read -r request
printf '%s\n' '{"jsonrpc":"2.0","id":3,"result":{"turn":{"id":"main"}}}' \
  '{"jsonrpc":"2.0","method":"error","params":{"threadId":"root","turnId":"main","willRetry":false,"error":{"message":"${refusal_text}","codexErrorInfo":"usageLimitExceeded"}}}' \
  '{"jsonrpc":"2.0","method":"turn/completed","params":{"threadId":"root","turn":{"id":"main","status":"failed","error":{"message":"${refusal_text}","codexErrorInfo":"usageLimitExceeded","additionalDetails":null}}}}'
CODEX
output="$(CODEX_HOME="${work}/codex-home" "${work}/lane-state" "${memory_url}" --codex-stdio --sign-in "${sign_in_url}" \
  /bin/sh -e "${work}/codex-refused.sh" <<<"${start}")" || fail 'the refused run did not pass its failed turn on'
[[ "${output}" == *'"status":"failed"'* ]] || fail 'the refused run did not report its failed turn'
refused_report="$(run_report)"
refusal_reported "${refused_report}" || fail "the refused run's report does not say why, or repeats the provider's text: ${refused_report}"
# Mutation controls: each check must reject a report that says the wrong thing.
without_line="$(grep -Fvx -- '- Codex error: usage_limit_exceeded' <<<"${refused_report}" || true)"
for mutant in "${without_line}" "${refused_report//usage_limit_exceeded/server_overloaded}" \
  "${refused_report}"$'\n'"${refusal_text}"; do
  if refusal_reported "${mutant}"; then fail 'test control: the refusal check accepts a report that does not say why'; fi
done
if completion_reported "${completed_report}"$'\n- Codex error: usage_limit_exceeded'; then
  fail 'test control: the completion check accepts a completed run that names an error'
fi
[[ "$(cat "${work}/data/store/sign-in/auth.json")" == "${refreshed}" ]] || fail 'the refused run changed the stored sign-in'

# A restart with the same seed keeps the sign-in the run refreshed; a new login replaces it.
seed "${first}"
[[ "$(cat "${work}/data/store/sign-in/auth.json")" == "${refreshed}" ]] || fail 'a restart put back a sign-in a run had already spent'
seed "${second}"
[[ "$(cat "${work}/data/store/sign-in/auth.json")" == "${second}" ]] || fail 'a new login did not replace the stored sign-in'

grep -Fq 'bash scripts/tests/test-openai-subscription-lane.sh' "${root}/.github/workflows/ci.yaml" ||
  fail 'CI does not run this test'

completed=1
printf 'PASS: OpenAI subscription lane\n'
