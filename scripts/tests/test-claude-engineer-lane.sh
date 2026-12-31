#!/usr/bin/env bash
# Prove the Claude subscription lane's limits (devantler-tech/monorepo#4940).
#
# 1. Its rendered manifests: one harness and one template serve both roles' Agents, with the pinned
#    harness image and OCI plugin, the shared agent context, the subscription settings, and each
#    role's own state store, chosen by the Agent that runs.
# 2. The whole agent catalog: every provider's Agents, template, harness and model are named after
#    their role and provider, and the Claude API's Agents run kagent's native harness with the roles'
#    shared stores.
# 3. The sign-in store, in its own image: it hands out nothing but the sign-in, takes no change, and is
#    up before the sign-in exists, when it answers that there is none.
# 4. The native harness's report, as lane-state leaves it in the role's own store image: a completed
#    turn names no refusal, a refused one names its class, and a release that names more fails.
set -euo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
lane="${root}/k8s/providers/hetzner/infrastructure/agents/claude-subscription"
# An explicit template also makes BSD mktemp honor a Docker-visible TMPDIR.
work="$(mktemp -d "${TMPDIR:-/tmp}/claude-lane.XXXXXX")"
container=""
store=""
completed=0
# Remove everything on exit, and fail any exit that did not reach the final PASS.
cleanup() {
  if [[ -n "${container}" ]]; then docker rm -f "${container}" >/dev/null 2>&1 || true; fi
  if [[ -n "${store}" ]]; then docker rm -f "${store}" >/dev/null 2>&1 || true; fi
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
for tool in curl docker go jq kubectl yq; do
  command -v "${tool}" >/dev/null || fail "${tool} is required"
done

kubectl kustomize "${lane}" >"${work}/rendered.yaml"
# Print one rendered object, by kind and name, as JSON.
object() { kind="$1" name="$2" yq -o=json -I=0 'select(.kind == strenv(kind) and .metadata.name == strenv(name))' "${work}/rendered.yaml"; }
# The same from the whole agent catalog, for what every provider of a role shares.
shared() { kind="$1" name="$2" yq -o=json -I=0 'select(.kind == strenv(kind) and .metadata.name == strenv(name))' "${work}/catalog.yaml"; }
# Fail unless a jq condition holds for the object on standard input.
holds() {
  local reason="$1" condition="$2"
  shift 2
  jq -e "$@" "${condition}" >/dev/null || fail "${reason}"
}
store=http://claude-sign-in.kagent-credentials.svc.cluster.local:8080
switch=https://api.github.com/repos/devantler-tech/monorepo/issues/5270
role_stores='["agent-improver-lane-store","agentic-engineer-claude-2-lane-store","agentic-engineer-lane-store","agentic-engineer-openai-2-lane-store","agentic-engineer-openai-3-lane-store","agentic-engineer-openai-lane-store"]'
# Each role's Agent finds its own store through the harness, by the Agent's name.
bindings='[
  {"agent":"agentic-engineer/agentic-engineer-claude-subscription","role":"agentic-engineer",
   "origin":"http://agentic-engineer-lane-store.agentic-engineer.svc.cluster.local:8080"},
  {"agent":"agentic-engineer/agentic-engineer-claude-subscription-2","role":"agentic-engineer",
   "origin":"http://agentic-engineer-claude-2-lane-store.agentic-engineer.svc.cluster.local:8080"},
  {"agent":"agentic-engineer/agent-improver-claude-subscription","role":"agent-improver",
   "origin":"http://agent-improver-lane-store.agentic-engineer.svc.cluster.local:8080"},
  {"agent":"agentic-engineer/kturbine-claude-low","signIn":"http://claude-sign-in.kagent-credentials.svc.cluster.local:8080"},
  {"agent":"agentic-engineer/kturbine-claude-medium","signIn":"http://claude-sign-in.kagent-credentials.svc.cluster.local:8080"},
  {"agent":"agentic-engineer/kturbine-claude-closed-low","signIn":"http://claude-sign-in.kagent-credentials.svc.cluster.local:8080"},
  {"agent":"agentic-engineer/kturbine-claude-closed-medium","signIn":"http://claude-sign-in.kagent-credentials.svc.cluster.local:8080"}
]'

object Harness claude-subscription | holds 'the harness is another runtime' '(.spec | keys == ["claude", "env", "substrate", "workload"]) and .spec.claude == {}'
image="$(object Harness claude-subscription | jq -er '.spec.workload.image')"
plugin_image="$(object AgentTemplate claude-subscription | jq -er '.spec.plugins[0].source.oci')"
# shellcheck disable=SC2016 # $-names are jq arguments.
object Harness claude-subscription | holds 'the harness does not use the pinned image, the subscription settings, medium effort with its fallback and both role stores' '
  .spec.workload == {"image": $image}
  and ($image | test("^ghcr[.]io/devantler-tech/platform-kagent-claude-harness@sha256:[0-9a-f]{64}$"))
  and .spec.substrate == {"workerPoolRef": {"name": "agent-workers"},
    "snapshotPolicy": {"location": "gs://ate-snapshots/claude-subscription/"}}
  and (.spec.env | length) == 17
  and (.spec.env | map({(.name): .value}) | add | .LANE_MEMORY_STORE_BINDINGS |= fromjson | .LANE_MODEL_EFFORTS |= fromjson) == {
    "LANE_PLUGIN_OCI": $pluginImage,
    "LANE_SIGN_IN_URL": $signIn,
    "LANE_SWITCH_URL": $switch,
    "LANE_SWITCH_URL_WITHOUT_ROLE": "http://lane-switch.kagent-credentials.svc.cluster.local:8082/claude",
    "CLAUDE_CODE_EFFORT_LEVEL": "medium",
    "LANE_FALLBACK_MODEL": "claude-opus-5-5",
    "LANE_SEND_BACK": "3",
    "LANE_PACE_LEAD": "6h",
    "LANE_PACE_SLACK": "15",
    "LANE_HELPERS": "1",
    "LANE_HELPERS_AGENT": "agentic-engineer/agentic-engineer-claude-subscription",
    "CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC": "1",
    "GH_TOKEN": "kagent-credential-injected",
    "KUBECONFIG": "/opt/kagent-lane/kubeconfig",
    "LANE_MEMORY_STORE_BINDINGS": $bindings,
    "LANE_AGENTS_WITHOUT_TOOLS": "agentic-engineer/mail-reader",
    "LANE_MODEL_EFFORTS": {"agentic-engineer/kturbine-claude-low": "low", "agentic-engineer/kturbine-claude-medium": "medium",
      "agentic-engineer/kturbine-claude-closed-low": "low", "agentic-engineer/kturbine-claude-closed-medium": "medium"}
  }' --arg image "${image}" --arg pluginImage "${plugin_image}" --arg signIn "${store}/token" --arg switch "${switch}" --argjson bindings "${bindings}"
object ModelConfig claude-subscription | holds 'the model is not the approved one on its own address, with a key that is none' \
  '.spec == {"provider": "Anthropic", "model": "claude-opus-5-6", "apiKeySecret": "model-placeholder", "apiKeySecretKey": "api-key"}'
placeholder="$(yq -o=json -I=0 '.spec' "${root}/k8s/providers/hetzner/infrastructure/agents/shared/external-secret-model-placeholder.yaml")"
holds 'the key kagent requires is not a random one' '.dataFrom[0].sourceRef.generatorRef.kind == "Password" and (has("data") | not) and (has("secretStoreRef") | not)' <<<"${placeholder}"
# shellcheck disable=SC2016 # $-names are jq arguments.
object AgentTemplate claude-subscription | holds 'the template uses another plugin, model or context, or has tools' '
  (.spec | keys == ["modelConfig", "plugins", "systemPromptFrom"])
  and .spec.modelConfig == {"name": "claude-subscription"}
  and .spec.plugins == [{"source": {"oci": $pluginImage, "path": "opt/agent-plugins/agentic-engineering"}}]
  and ($pluginImage | test("^ghcr[.]io/devantler-tech/platform-kagent-agentic-engineering-plugin@sha256:[0-9a-f]{64}$"))
  and .spec.systemPromptFrom == {"name": "agent-context", "key": "system-prompt"}
' --arg pluginImage "${plugin_image}"
[[ "$(yq -N 'select(.kind == "Agent" or .kind == "AgentTemplate" or .kind == "Harness") | .kind + "/" + .metadata.name' "${work}/rendered.yaml" | sort | paste -sd ' ' -)" == 'Agent/agent-improver-claude-subscription Agent/agentic-engineer-claude-subscription Agent/agentic-engineer-claude-subscription-2 AgentTemplate/claude-subscription Harness/claude-subscription' ]] ||
  fail 'the lane has another Agent, template or harness than its three Agents share'

# The aggregate build can resolve names differently from an individual binding.
kubectl kustomize "${lane}/.." >"${work}/catalog.yaml"
# Each provider has one template and one model named after it, and one Agent of each role named
# <role>-<provider> on them. Each subscription has a second Engineer, and OpenAI a third. The OpenAI providers
# share the harness `openai`, and the further Engineers there use `openai-2`; every other provider
# has its own, named after it.
# KTurbine's Agents and the mail reader are none of them and have rules of their own below.
yq -N -o=json -I=0 '
  select(.metadata.namespace == "agentic-engineer" and
    (.kind == "Agent" or .kind == "AgentTemplate" or .kind == "Harness" or .kind == "ModelConfig"))
' "${work}/catalog.yaml" |
  jq -se '
    map(select((.kind == "Agent" and (.metadata.name | test("^(kturbine-claude-(closed-)?(low|medium)|mail-reader)$")) or
      (.kind == "AgentTemplate" and (.metadata.name | IN("kturbine-claude", "kturbine-claude-closed", "mail-reader")))) | not)) |
    def harness: if startswith("openai-") then "openai" else . end;
    (map(select(.kind == "AgentTemplate") | .metadata.name) | sort) as $providers |
    ($providers | length) > 0 and
    (map(select(.kind == "ModelConfig") | .metadata.name) | sort) == $providers and
    (map(select(.kind == "Harness") | .metadata.name) | sort) == ([$providers[] | harness] + ["openai-2"] | unique) and
    (map(select(.kind == "Agent") | .metadata.name) | sort) ==
      ([($providers[] as $p | "agentic-engineer-" + $p, "agent-improver-" + $p), "agentic-engineer-claude-subscription-2", "agentic-engineer-openai-subscription-2", "agentic-engineer-openai-subscription-3"] | sort) and
    all(.[] | select(.kind == "AgentTemplate");
      (.spec.plugins | length) == 1 and .spec.plugins[0].source.oci == $pluginImage) and
    all(.[] | select(.kind == "AgentTemplate"); .spec.modelConfig == {name: .metadata.name}) and
    all(.[] | select(.kind == "Agent"); (.metadata.name | sub("^(agentic-engineer|agent-improver)-"; "") | sub("^(?<p>claude|openai)-subscription-[23]$"; "\(.p)-subscription")) as $p |
      .spec.template == {ref: {name: $p}} and .spec.harnessRef ==
        {name: (if (.metadata.name | test("^agentic-engineer-openai-subscription-[23]$")) then "openai-2" else ($p | harness) end)})
  ' --arg pluginImage "${plugin_image}" >/dev/null ||
  fail 'a provider binding has unexpected names or does not use the shared OCI plugin'
# The Claude API's Agents run kagent's native harness on the platform's native image, with the API's
# model behind its proxy, the roles from the plugin's native package that the OpenAI API's template
# uses too, and each role's shared store, chosen by the Agent that runs.
api_bindings='[
  {"agent":"agentic-engineer/agentic-engineer-claude-api","role":"agentic-engineer",
   "origin":"http://agentic-engineer-lane-store.agentic-engineer.svc.cluster.local:8080"},
  {"agent":"agentic-engineer/agent-improver-claude-api","role":"agent-improver",
   "origin":"http://agent-improver-lane-store.agentic-engineer.svc.cluster.local:8080"}
]'
# shellcheck disable=SC2016 # $bindings is a jq argument.
shared Harness claude-api | holds 'the API harness is not the native one on its image, workers, snapshots, role stores and medium effort with its fallback' '
  (.spec | keys == ["env", "kagent", "substrate", "workload"]) and .spec.kagent == {}
  and (.spec.workload | keys == ["image"])
  and (.spec.workload.image | test("^ghcr[.]io/devantler-tech/platform-kagent-native-harness@sha256:[0-9a-f]{64}$"))
  and .spec.substrate == {"workerPoolRef": {"name": "agent-workers"},
    "snapshotPolicy": {"location": "gs://ate-snapshots/claude-api/"}}
  and (.spec.env | length) == 4
  and (.spec.env | map({(.name): .value}) | add | .LANE_MEMORY_STORE_BINDINGS |= fromjson) == {
    "GH_TOKEN": "kagent-credential-injected",
    "KUBECONFIG": "/opt/kagent-lane/kubeconfig",
    "LANE_MODEL_EFFORT": "medium",
    "LANE_MEMORY_STORE_BINDINGS": $bindings
  }' --argjson bindings "${api_bindings}"
shared ModelConfig claude-api | holds 'the API model is not the approved one behind its proxy, with a key that is none' '.spec == {
  provider:"Anthropic", model:"claude-opus-5-6", apiKeySecret:"model-placeholder", apiKeySecretKey:"api-key",
  anthropic:{baseUrl:"http://model-proxy.kagent-credentials.svc.cluster.local:8081"}}'
openai_plugins="$(shared AgentTemplate openai-api | jq -c '.spec.plugins')"
# shellcheck disable=SC2016 # $-names are jq arguments.
shared AgentTemplate claude-api | holds 'the API template uses another model, context or plugin package than the roles need' '
  (.spec | keys == ["modelConfig", "plugins", "systemPromptFrom"])
  and .spec.systemPromptFrom == {"name": "agent-context", "key": "system-prompt"}
  and .spec.plugins == $plugins and (.spec.plugins | length) == 1
  and .spec.plugins[0].source.path == "opt/agent-plugins/agentic-engineering-native"
  and (["agentic-engineer", "agent-improver"] - .spec.plugins[0].skills) == []
' --argjson plugins "${openai_plugins}"
for role in agentic-engineer agent-improver; do
  # shellcheck disable=SC2016 # $state is a jq argument.
  shared Agent "${role}-claude-api" |
    holds "the API ${role} reaches something other than GitHub, the opt-in upstream route, package downloads, our public websites, the page reader, the cluster view and its role's store" '
      (.spec | keys == ["egressPolicyRefs", "harnessRef", "template"])
      and .spec.egressPolicyRefs == [{"name": "github"}, {"name": "cluster-reader"}, {"name": $state}, {"name": "github-upstream"}, {"name": "packages"}, {"name": "public-sites"}, {"name": "page-reader"}]
    ' --arg state "${role}-lane-store"
done
# Every Agent names a template, harness and egress policies that exist, and every template's
# context is there to read.
yq -N -o=json -I=0 'select(.metadata.namespace == "agentic-engineer")' "${work}/catalog.yaml" |
  jq -se '
    (map(select(.kind == "AgentTemplate") | .metadata.name)) as $templates |
    (map(select(.kind == "Harness") | .metadata.name)) as $harnesses |
    (map(select(.kind == "EgressPolicy") | .metadata.name)) as $policies |
    (map(select(.kind == "ConfigMap") | {(.metadata.name): (.data | keys)}) | add) as $maps |
    any(.[]; .kind == "Agent") and
    all(.[] | select(.kind == "Agent");
      (.spec.template.ref.name | IN($templates[])) and (.spec.harnessRef.name | IN($harnesses[])) and
      all(.spec.egressPolicyRefs[].name; IN($policies[]))) and
    all(.[] | select(.kind == "AgentTemplate" and (.spec | has("systemPromptFrom")));
      .spec.systemPromptFrom as $from | $from.key | IN(($maps[$from.name] // [])[]))
  ' >/dev/null || fail 'an Agent or template names something the catalog does not have'
# kagent's Codex harness compiles an OpenAI model with an address and the Responses API, and refuses
# anything more (kagent v1.1.1, translator/codex): its Agents would never become ready.
yq -N -o=json -I=0 'select(.metadata.namespace == "agentic-engineer")' "${work}/catalog.yaml" |
  jq -se '
    (map(select(.kind == "Harness" and (.spec | has("codex"))) | .metadata.name)) as $codex |
    (map(select(.kind == "AgentTemplate") | {(.metadata.name): .spec.modelConfig.name}) | add) as $models |
    (map(select(.kind == "ModelConfig") | {(.metadata.name): .spec}) | add) as $specs |
    [.[] | select(.kind == "Agent" and (.spec.harnessRef.name | IN($codex[])))] as $agents |
    ($agents | length) > 0 and
    all($agents[]; $specs[$models[.spec.template.ref.name]] |
      .provider == "OpenAI" and .openAI.apiFormat == "responses" and
      (.openAI | keys - ["apiFormat", "baseUrl"]) == [] and
      (has("defaultHeaders") or has("tls") or has("tokenPassthrough") | not))
  ' >/dev/null || fail 'a Codex Agent uses a model kagent cannot compile for Codex'
# The roles act on GitHub with the engineer token, and read the cluster through the read-only view.
yq -o=json -I=0 'select(.kind == "EgressPolicy" and .metadata.name == "github")' "${work}/catalog.yaml" |
  holds 'GitHub is reached with another token than the engineer one' '
    ([.spec.destinations[] | select(.origin == "https://api.github.com" or .origin == "https://github.com")] | length) == 2 and
    ([.spec.destinations[].authentication.secretKeyRef.name | select(. != null)] | unique) == ["brokered-github-token"]'
# Actions logs come from GitHub's results service through a signed redirect, so it gets no credential.
# No policy reaches blob storage: the only origin there would be a wildcard over every storage account.
yq -o=json -I=0 'select(.kind == "EgressPolicy" and .metadata.name == "github")' "${work}/catalog.yaml" |
  holds 'Actions logs are unreadable, or the results service is sent a credential' '
    [.spec.destinations[] | select(.origin == "https://results-receiver.actions.githubusercontent.com")] ==
      [{"origin": "https://results-receiver.actions.githubusercontent.com"}]'
yq -o=json -I=0 'select(.kind == "EgressPolicy")' "${work}/catalog.yaml" |
  holds 'an egress policy reaches blob storage' -s '
    length > 0 and ([.[].spec.destinations[].origin | select(test("windows[.]net"))] == [])'
yq -o=json -I=0 'select(.kind == "ConfigMap" and .metadata.name == "agent-context")' "${work}/catalog.yaml" |
  holds 'the shared agent context is not there, or Flux would substitute it' '
    .metadata.namespace == "agentic-engineer" and
    .metadata.annotations["kustomize.toolkit.fluxcd.io/substitute"] == "disabled" and
    (.data | keys) == ["system-prompt"] and (.data["system-prompt"] | contains("kagent-credential-injected"))'
# A run that goes over its memory is lost, and it may not have read the guide by then.
yq -o=json -I=0 'select(.kind == "ConfigMap" and .metadata.name == "agent-context")' "${work}/catalog.yaml" |
  holds 'the shared agent context does not name the memory limit and the runner that keeps to it' '
    .data["system-prompt"] | contains("4 GiB of memory") and contains("small-go-test-go")'
yq -o=json -I=0 '[select(.kind == "EgressPolicy").spec.destinations[].origin]' "${work}/rendered.yaml" |
  jq -se --arg sign_in "${store}" '(add | sort) == ([$sign_in, "http://lane-switch.kagent-credentials.svc.cluster.local:8082"] | sort)' >/dev/null ||
  fail 'the subscription lane names another origin than its sign-in store and its switch'
# Several providers share a role store, so the stores live beside the lanes.
yq -o=json -I=0 'select(.kind == "EgressPolicy")' "${work}/catalog.yaml" |
  jq -se --argjson role_stores "${role_stores}" '
    [.[] | select(.metadata.name | IN($role_stores[])) | {(.metadata.name): [.spec.destinations[].origin]}] | add ==
      ($role_stores | map({(.): ["http://" + . + ".agentic-engineer.svc.cluster.local:8080"]}) | add)
  ' >/dev/null || fail 'a role store is missing from the catalog or reached at another origin'
# The lane has no GitHub token of its own: the read-only one it had before it did real work is retired.
[[ -z "$(find "${lane}" "${root}/k8s/bases/infrastructure/github-credentials/runtime/tokens" -name '*.yaml' -exec grep -l -e brokered-claude-github-token -e claude-credentials {} +)" ]] ||
  fail 'the retired read-only GitHub token or its namespace is back'
[[ -z "$(yq 'select(.kind == "GithubAccessToken").metadata.name' "${work}/rendered.yaml")" ]] ||
  fail 'the lane mints a GitHub token of its own again'
[[ -z "$(yq 'select(.kind == "ExternalSecret" and (.spec | has("dataFrom"))).metadata.name' "${work}/rendered.yaml")" ]] ||
  fail 'the subscription lane generates a credential of its own'
yq -o=json -I=0 'select(.kind == "ExternalSecret" and (.spec | has("dataFrom")))' "${work}/catalog.yaml" |
  jq -se --argjson role_stores "${role_stores}" '
    map(select(.metadata.name | IN($role_stores[]))) | (map(.metadata.name) | sort) == $role_stores and all(.[];
      .metadata.namespace == "agentic-engineer" and (.spec | has("data") or has("secretStoreRef") | not) and
      .spec.refreshInterval == "0" and .spec.target.name == .metadata.name and
      (.spec.target.template.data | keys) == ["basic", "htpasswd"] and
      .spec.dataFrom == [{sourceRef:{generatorRef:{
        apiVersion:"generators.external-secrets.io/v1alpha1", kind:"Password", name:.metadata.name}}}])
  ' >/dev/null || fail 'a role store has no generated credential of its own'
object EgressPolicy claude-sign-in | holds 'the store is reached another way' ".spec == {\"destinations\": [{\"origin\": \"${store}\"}]}"
# Both roles share the template and harness, and each reaches only its own state store.
for role in agentic-engineer agent-improver; do
  agent="${role}-claude-subscription"
  state_store="${role}-lane-store"
  # shellcheck disable=SC2016 # $state is a jq argument.
  object Agent "${agent}" |
    holds "${role} does not use the shared template and harness, or reaches another state store" '
      (.spec | keys == ["egressPolicyRefs", "harnessRef", "template"])
      and .spec.template == {"ref": {"name": "claude-subscription"}} and .spec.harnessRef == {"name": "claude-subscription"}
      and .spec.egressPolicyRefs == [{"name": "claude-sign-in"}, {"name": "github"}, {"name": "cluster-reader"}, {"name": $state}]
    ' --arg state "${state_store}"
  shared EgressPolicy "${state_store}" |
    holds "${role} has another store's origin or credential" "
      .metadata.namespace == \"agentic-engineer\" and .spec.destinations == [{
        origin:(\"http://\" + \$state + \".agentic-engineer.svc.cluster.local:8080\"),
        authentication:{header:\"Authorization\", prefix:\"Basic \", secretKeyRef:{name:\$state,key:\"basic\"}}}]
    " --arg state "${state_store}"
  shared Deployment "${state_store}" |
    holds "${role} shares a selector, claim, or credential" "
      .spec.selector.matchLabels == {\"app.kubernetes.io/name\":\$state} and
      .spec.template.metadata.labels[\"app.kubernetes.io/name\"] == \$state and
      ([.spec.template.spec.volumes[] | .persistentVolumeClaim.claimName? | select(.!=null)] == [\$state]) and
      ([.spec.template.spec.volumes[] | .secret.secretName? | select(.!=null)] == [\$state])
    " --arg state "${state_store}"
  shared Service "${state_store}" |
    holds "${role} exposes another role's pods" ".spec.selector == {\"app.kubernetes.io/name\":\$state}" --arg state "${state_store}"
  shared CiliumNetworkPolicy "${state_store}" |
    jq -se --arg state "${state_store}" '
      {"app.kubernetes.io/name":$state} as $labels |
      [{ports:[{port:"8080",protocol:"TCP"}]}] as $port |
      [{ports:[{port:"8081",protocol:"TCP"}]}] as $reader |
      length == 2 and
      any(.[]; .metadata.namespace == "agentic-engineer" and
        .spec.endpointSelector.matchLabels == $labels and
        .spec.enableDefaultDeny == {ingress:true,egress:true} and (.spec | has("egress") | not) and
        .spec.egressDeny == [{toEntities:["all"]}] and
        .spec.ingress == [{fromEndpoints:[{matchLabels:{"k8s:io.kubernetes.pod.namespace":"ate-system",app:"atenet-egress"}}],toPorts:$port},
          {fromEntities:["kube-apiserver","remote-node","host"],toPorts:$reader}]) and
      any(.[]; .metadata.namespace == "ate-system" and .spec.endpointSelector.matchLabels == {app:"atenet-egress"} and
        .spec.egress == [{toEndpoints:[{matchLabels:($labels+{"k8s:io.kubernetes.pod.namespace":"agentic-engineer"})}],toPorts:$port}])
    ' >/dev/null || fail "${role} is reachable outside the gateway's dedicated route and the API server's view of its runs"
done
# KTurbine's Agents, whole: one model at two reasoning levels, with the sign-in, the lane's switch, public code and a prompt.
# The closed ones repeat merged changes, so they get the code from the engine instead and can look nothing up.
# The harness test above gives each its own level and nobody else one, and no schedule starts them.
for level in low medium; do
  shared Agent "kturbine-claude-${level}" | holds "KTurbine's Agent at ${level} is not the reviewed one" '
    .metadata.namespace == "agentic-engineer" and .spec == {"template": {"ref": {"name": "kturbine-claude"}},
      "harnessRef": {"name": "claude-subscription"}, "egressPolicyRefs": [{"name": "claude-sign-in"}, {"name": "lane-switch"}, {"name": "public-code"}]}'
  shared Agent "kturbine-claude-closed-${level}" | holds "KTurbine's closed Agent at ${level} is not the reviewed one, or can look something up" '
    .metadata.namespace == "agentic-engineer" and .spec == {"template": {"ref": {"name": "kturbine-claude-closed"}},
      "harnessRef": {"name": "claude-subscription"}, "egressPolicyRefs": [{"name": "claude-sign-in"}, {"name": "lane-switch"}, {"name": "kturbine-code"}]}'
done
for template in kturbine-claude kturbine-claude-closed; do
  shared AgentTemplate "${template}" | holds "KTurbine's template ${template} has more than a model and a prompt" \
    '(.spec | keys == ["modelConfig", "systemPrompt"]) and .spec.modelConfig == {"name": "claude-subscription"}'
done
shared EgressPolicy kturbine-code | holds "KTurbine's closed Agents reach more than the engine's code, or with a credential" \
  '.spec == {"destinations": [{"origin": "http://kturbine-code.kturbine.svc.cluster.local:8093"}]}'
shared EgressPolicy public-code | holds "KTurbine's Agents reach more than public code, or with a credential" \
  '.spec == {"destinations": (["github.com", "codeload.github.com", "raw.githubusercontent.com", "proxy.golang.org", "sum.golang.org", "storage.googleapis.com"] | map({"origin": ("https://" + .)}))}'
if grep -rq 'kturbine-claude' "${root}/k8s/providers/hetzner/infrastructure/services/agent-schedules"; then
  fail "a schedule names one of KTurbine's Agents"
fi
# The mail reader, whole. The harness test above takes its built-in tools away, and it reaches its sign-in
# and the lane's switch only, so a mail it reads has nothing to use and nowhere to send anything.
shared Agent mail-reader | holds "the mail reader is not the reviewed one, or can reach something" '
  .metadata.namespace == "agentic-engineer" and .spec == {"template": {"ref": {"name": "mail-reader"}},
    "harnessRef": {"name": "claude-subscription"}, "egressPolicyRefs": [{"name": "claude-sign-in"}, {"name": "lane-switch"}]}'
shared AgentTemplate mail-reader | holds "the mail reader has more than a model and a prompt" \
  '(.spec | keys == ["modelConfig", "systemPrompt"]) and .spec.modelConfig == {"name": "claude-subscription"}'
# What production applies: the lane is in its layer, the gateway may reach the store, and no other egress
# policy covers it. An origin is a whole host, or starts with one wildcard label.
# Production is built from an artifact that holds no other files than these, so the layer must not need any.
cp -R "${root}/k8s" "${work}/artifact"
find "${work}/artifact" -type f ! -name '*.yaml' ! -name '*.yml' ! -name '*.json' -delete
for layer in apps infrastructure infrastructure/controllers; do
  kubectl kustomize "${work}/artifact/providers/hetzner/${layer}" >"${work}/${layer##*/}.yaml" ||
    fail "${layer} needs a file that production does not get"
done
[[ "$(yq 'select(.kind == "HelmRelease" and .metadata.name == "kagent-crds").metadata.name' "${work}/controllers.yaml")" == kagent-crds ]] ||
  fail 'the controllers stage does not install the kagent CRDs'
[[ "$(yq 'select(.kind == "HelmRelease" and .metadata.name == "substrate-crds").metadata.name' "${work}/controllers.yaml")" == substrate-crds ]] ||
  fail 'the controllers stage does not install the Substrate CRDs'
[[ "$(yq 'select(.kind == "HelmRelease" and .metadata.name == "kagent").metadata.name' "${work}/infrastructure.yaml")" == kagent ]] ||
  fail 'the infrastructure stage does not have the database-dependent kagent release'
[[ -z "$(yq 'select(.kind == "Agent").metadata.name' "${work}/apps.yaml")" ]] ||
  fail 'the apps stage still applies a shared agent'
[[ "$(yq 'select(.kind == "Agent" and .metadata.name == "agentic-engineer-claude-subscription").metadata.name' "${work}/infrastructure.yaml")" == agentic-engineer-claude-subscription ]] ||
  fail 'the infrastructure stage does not have the subscription Agents'
{
  cat "${work}/apps.yaml"
  printf '\n---\n'
  cat "${work}/infrastructure.yaml"
} >"${work}/consumers.yaml"
# Worker allows are additive with store policies, so the production worker must exclude all role stores.
yq -o=json -I=0 'select(.kind == "CiliumNetworkPolicy" and .metadata.name == "allow-agentic-engineer" and .metadata.namespace == "agentic-engineer")' "${work}/infrastructure.yaml" |
  jq -se 'length == 1 and any(.[0].spec.endpointSelector.matchExpressions[];
    . == {key:"app.kubernetes.io/component",operator:"NotIn",values:["role-state-store"]})' >/dev/null ||
  fail 'the worker network policy does not exclude role stores'
yq -o=json -I=0 'select(.kind == "Deployment" and .metadata.namespace == "agentic-engineer")' "${work}/infrastructure.yaml" |
  jq -se --argjson role_stores "${role_stores}" '
    [ .[] | select(.spec.template.metadata.labels["app.kubernetes.io/component"] == "role-state-store") | .metadata.name ]
    | sort == $role_stores' >/dev/null ||
  fail 'the rendered role store pods lack the worker exclusion label'
yq -o=json -I=0 'select(.kind == "CiliumNetworkPolicy" and .metadata.name == "allow-egress-gateway")' "${work}/infrastructure.yaml" |
  holds 'the gateway may not reach the store' '[.spec.egress[] | select(has("toPorts") | not) | .toEndpoints[]?.matchLabels] | any(. == {"k8s:io.kubernetes.pod.namespace": "kagent-credentials"})'
yq -o=json -I=0 'select(.kind == "EgressPolicy")' "${work}/consumers.yaml" >"${work}/egress.json"
jq -se '(map(select(.metadata.name == "claude-sign-in")) | length == 1) and (length >= 4)' "${work}/egress.json" >/dev/null || fail 'the egress policies were not all examined'
jq -se '[.[] | select(.metadata.name != "claude-sign-in") | .spec.destinations[].origin | select(test("//(claude-sign-in|[*])[.]kagent-credentials[.]svc"))] == []' "${work}/egress.json" >/dev/null ||
  fail 'another egress policy covers the store'
# Both active kagent projections need read access to their own OpenBao records.
# Crossplane writes that policy from the apps layer (platform#7304); the
# vault-config Job must no longer write it as well.
kagent_policy="$(
  yq -o=json -I=0 'select(.apiVersion == "vault.vault.m.upbound.io/v1alpha1" and .kind == "Policy" and .metadata.name == "app-kagent-readonly")' "${work}/apps.yaml" |
    jq -ser '
      if length == 1 and .[0].metadata.namespace == "openbao" and
        .[0].metadata.annotations["crossplane.io/external-name"] == "app-kagent-readonly" and
        .[0].spec.forProvider.name == "app-kagent-readonly"
      then .[0].spec.forProvider.policy else error("missing or duplicate policy") end
    '
)" || fail 'could not read the deployed kagent credential policy'
vault_script="$(
  yq -N 'select(.kind == "Job" and .metadata.name == "vault-config" and .metadata.namespace == "openbao") |
    .spec.template.spec.containers[] | select(.name == "vault-config") | .command[2]' "${work}/infrastructure.yaml"
)"
[[ "${vault_script}" == *"bao policy write openbao-crossplane - <<'POLICY'"* ]] ||
  fail 'could not read the deployed OpenBao configuration'
if grep -Eq '^[[:space:]]*bao policy write app-kagent-readonly([[:space:]]|$)' <<<"${vault_script}"; then
  fail 'both the Job and Crossplane write the kagent credential policy'
fi
expected_kagent_policy="$(
  cat <<'POLICY'
path "secret/data/apps/kagent/anthropic-federation-ids" {
  capabilities = ["read"]
}
path "secret/data/apps/kagent/claude-sign-in" {
  capabilities = ["read"]
}
path "secret/data/apps/kagent/openai-sign-in" {
  capabilities = ["read"]
}
POLICY
)"
[[ "${kagent_policy}" == "${expected_kagent_policy}" ]] ||
  fail 'the OpenBao kagent policy must grant read access to exactly the three active records'

# The OpenBao rule above grants the projection access to the record. Only the
# lane, KTurbine's Agents and the mail reader, which run on it, may reference the sign-in store itself.
policy_rule="${root}/k8s/providers/hetzner/apps/openbao/policy-app-kagent-readonly.yaml:      path \"secret/data/apps/kagent/claude-sign-in\" {"
kturbine_agent="${root}/k8s/providers/hetzner/infrastructure/agents/kturbine/agent-claude-"
mail_agent="${root}/k8s/providers/hetzner/infrastructure/agents/mail-reader/agent.yaml:    - name: claude-sign-in"
outside_lane_references="$(
  grep -rH --include='*.yaml' -F 'claude-sign-in' "${root}/k8s" |
    awk -v lane="${lane}/" -v policy_rule="${policy_rule}" -v agent="${kturbine_agent}" -v mail_agent="${mail_agent}" '
      index($0, lane) != 1 && $0 != policy_rule && $0 != mail_agent &&
      $0 != agent "low.yaml:    - name: claude-sign-in" && $0 != agent "medium.yaml:    - name: claude-sign-in" &&
      $0 != agent "closed-low.yaml:    - name: claude-sign-in" && $0 != agent "closed-medium.yaml:    - name: claude-sign-in"'
)" || fail 'could not check sign-in store references'
[[ -z "${outside_lane_references}" ]] || fail 'something outside the lane names the sign-in store'
# Nothing runs on its own. The sign-in comes from the one place it was stored in, to the namespace kagent may
# not read.
[[ -z "$(yq 'select(.kind == "Job" or .kind == "CronJob").metadata.name' "${work}/rendered.yaml")" ]] || fail 'the lane runs something on its own'
object ExternalSecret claude-sign-in | holds 'the sign-in comes from elsewhere, or goes elsewhere' '.metadata.namespace == "kagent-credentials" and .spec == {"refreshInterval": "10m", "secretStoreRef": {"kind": "ClusterSecretStore", "name": "openbao"}, "target": {"name": "claude-sign-in", "creationPolicy": "Owner"}, "data": [{"secretKey": "token", "remoteRef": {"key": "apps/kagent/claude-sign-in", "property": "token"}}]}'
[[ "$(yq -o=json -I=0 'select(.kind == "ExternalSecret" and .spec.secretStoreRef) | .metadata.name' "${work}/rendered.yaml")" == '"claude-sign-in"' ]] || fail 'the lane reads another stored value'
# kagent may read every Secret of the lane's namespace, so the sign-in and its store are in another, whose
# Secrets it has no right to; and nothing that belongs to the store is left behind.
object Deployment claude-sign-in | holds 'kagent can read the Deployment namespace' '.metadata.namespace == "kagent-credentials"'
object Service claude-sign-in | holds 'the sign-in Service uses another namespace' '.metadata.namespace == "kagent-credentials"'
[[ -z "$(yq 'select(.kind == "Secret").metadata.name' "${work}/rendered.yaml")" ]] ||
  fail 'the lane defines a direct Secret'
[[ -z "$(yq 'select(.kind == "Password").metadata.name' "${work}/rendered.yaml")" ]] ||
  fail 'the subscription lane creates a password of its own'
yq -o=json -I=0 'select(.kind == "Password")' "${work}/catalog.yaml" |
  jq -se --argjson role_stores "${role_stores}" '
    map(select(.metadata.name | IN($role_stores[]))) |
    (map(.metadata.name) | sort) == $role_stores and all(.[]; .metadata.namespace == "agentic-engineer")' >/dev/null ||
  fail 'a role store has no password of its own'
network="$(object CiliumNetworkPolicy allow-claude-sign-in)"
holds 'the sign-in store reaches something, takes requests from more than the gateway, or uses another namespace' '.metadata.namespace == "kagent-credentials" and .spec.enableDefaultDeny == {"ingress": true, "egress": true} and (.spec | has("egress") | not) and .spec.ingress == [{"fromEndpoints": [{"matchLabels": {"app": "atenet-egress", "k8s:io.kubernetes.pod.namespace": "ate-system"}}], "toPorts": [{"ports": [{"port": "8080", "protocol": "TCP"}]}]}] and .spec.endpointSelector == {"matchLabels": {"app.kubernetes.io/name": "claude-sign-in"}}' <<<"${network}"
[[ "$(
  yq -o=json -I=0 'select(.kind == "CiliumNetworkPolicy" or .kind == "NetworkPolicy" or .kind == "CiliumClusterwideNetworkPolicy")' "${work}/consumers.yaml" | jq -r '
  select(.metadata.namespace == "kagent-credentials" or .kind == "CiliumClusterwideNetworkPolicy") |
  select(
    .kind != "CiliumClusterwideNetworkPolicy" or .metadata.name != "deny-workload-instance-metadata-egress" or
    ([.specs[]?, .spec | select(. != null)] |
      length == 0 or any(.[]; has("ingress") or has("egress") or (has("egressDeny") | not)))
  ) |
  select((.spec.endpointSelector // .spec.podSelector) as $selector |
    (($selector.matchLabels // {}) | with_entries(.key |= sub("^(k8s|any):"; ""))) as $labels |
    ($labels | length) == 0 or $labels["app.kubernetes.io/name"] == "claude-sign-in") | .metadata.name'
)" == allow-claude-sign-in ]] || fail 'another network policy can grant traffic to the store'
deployment="$(object Deployment claude-sign-in)"
pod="$(jq -c '.spec.template.spec' <<<"${deployment}")"
holds 'the store is not selected by its policy, or gets a Kubernetes token' '.spec.template.metadata.labels["app.kubernetes.io/name"] == "claude-sign-in" and .spec.template.spec.automountServiceAccountToken == false' <<<"${deployment}"
holds 'the store waits for the sign-in, or shows more than it' '[.volumes[] | select(.name == "sign-in").secret | .optional == true and .secretName == "claude-sign-in" and .items == [{"key": "token", "path": "token"}]] == [true]' <<<"${pod}"
holds 'the store can be written to, or shows another folder' '[.containers[].args[]] | any(. == "--read-only") and any(. == "/sign-in")' <<<"${pod}"
holds 'the store mounts more than the sign-in' '[.volumes[].name] == ["sign-in", "tmp"] and ([.containers[].volumeMounts[] | select(.name == "sign-in") | .readOnly] == [true])' <<<"${pod}"
image="$(jq -r '.containers[0].image' <<<"${pod}")"
[[ "${image}" =~ @sha256:[0-9a-f]{64}$ ]] || fail "the store's image is not pinned: ${image}"

# The store as it runs, with the link a mounted Secret has.
mkdir -p "${work}/box/data"
jq -r '.containers[0].args | map(@sh) | join(" ")' <<<"${pod}" >"${work}/box/args"
cat >"${work}/box/driver.sh" <<'DRIVER'
#!/bin/sh
set -eu
mkdir -p /sign-in /tmp/cache
eval "rclone $(cat /box/args)" >/box/log 2>&1 &
ask() { wget -q -O - "$@" "http://127.0.0.1:8080/token" 2>&1; }
tries=0
until ask 2>&1 | grep -q 404; do
  tries=$((tries + 1)); test "${tries}" -lt 50 || { echo "the store is not up before the sign-in exists"; cat /box/log; exit 1; }
  sleep 0.2
done
mkdir /sign-in/..data; printf 'the-sign-in' >/sign-in/..data/token; ln -s ..data/token /sign-in/token
sleep 1
test "$(ask)" = the-sign-in || { echo "the sign-in is not handed out: $(ask)"; exit 1; }
wget -q -O - --post-data=x http://127.0.0.1:8080/token >/dev/null 2>&1 && { echo "the store can be written to"; exit 1; }
test "$(cat /sign-in/..data/token)" = the-sign-in || { echo "the sign-in was changed"; exit 1; }
echo done
DRIVER
# shellcheck source=/dev/null
source "${root}/scripts/tests/lib/pinned-download.shlib"
docker_download pull --quiet "${image}" >/dev/null || fail "${image} was not downloaded"
container="$(docker create --pull=never --network none --entrypoint sh "${image}" /box/driver.sh)"
docker cp -q "${work}/box" "${container}:/box"
docker start -a "${container}" >"${work}/out" 2>&1 || {
  cat "${work}/out" >&2
  fail 'a case of the store failed'
}
[[ "$(tail -n 1 "${work}/out")" == 'done' ]] || {
  cat "${work}/out" >&2
  fail 'the cases of the store did not all run'
}

# The native harness ends each turn of lane-state's session with `save` or `release`, and a turn the
# model provider refused with `release <class>`. The class is the one the schedule gives the same
# failure, from the same words; only the class leaves the harness.
words='credit balance is too low|spend limit|spending limit'
grep -Fq "{\"credit-or-spend-limit\", regexp.MustCompile(\`(?i)${words}\`)}," "${root}/scripts/kagent-harness/lane/executor.go" ||
  fail "the native harness no longer knows a credit or spend limit by the schedule's words"
grep -Fq "elif test(\"${words}\"; \"i\") then \"credit-or-spend-limit\"" \
  "${root}/k8s/providers/hetzner/infrastructure/services/agent-schedules/kustomization.yaml" ||
  fail 'the schedule no longer knows a credit or spend limit by the words the native harness uses'
# lane-state takes exactly the classes of the harness's table, and no other name.
harness_classes="$(grep -oE '^	\{"[a-z-]+", regexp\.MustCompile' "${root}/scripts/kagent-harness/lane/executor.go" |
  cut -d'"' -f2 | paste -sd, -)"
state_classes="$(sed -nE 's/^var refusalClasses = \[\]string\{(.*)\}$/\1/p' \
  "${root}/scripts/kagent-harness/cmd/lane-state/session.go" | tr -d ' "')"
[[ -n "${harness_classes}" && "${harness_classes}" == "${state_classes}" ]] ||
  fail "lane-state takes the classes '${state_classes}', the harness names '${harness_classes}'"
# lane-state against the role store's own pinned image, minus the credential the egress gateway adds.
store_image="$(yq '.spec.template.spec.containers[] | select(.name == "webdav") | .image' \
  "${root}/k8s/bases/infrastructure/lane-store/deployment-lane-store.yaml")"
[[ "${store_image}" =~ ^docker\.io/rclone/rclone:[^@]+@sha256:[0-9a-f]{64}$ ]] ||
  fail "the role store does not run a digest-pinned rclone: ${store_image}"
go -C "${root}/scripts/kagent-harness/cmd/lane-state" build -mod=readonly -o "${work}/lane-state" .
# The harness takes these tables as they are: one mistake in a table stops every Agent it names.
for table in "${bindings}" "${api_bindings}"; do
  while IFS=$'\t' read -r agent want; do
    got="$(OTEL_RESOURCE_ATTRIBUTES="gen_ai.main_agent.id=${agent}" LANE_MEMORY_STORE_BINDINGS="${table}" \
      "${work}/lane-state" --resolve-binding)" || fail "the harness has no valid binding for ${agent}"
    [[ "${got}" == "${want}" ]] || fail "${agent} resolves to '${got}', not '${want}'"
  done < <(jq -r '.[] | [.agent, ([.role // "-", .origin // "-", (.signIn // empty)] | join(" "))] | @tsv' <<<"${table}")
done
mkdir -p "${work}/memory"
docker_download pull --quiet "${store_image}" >/dev/null || fail "${store_image} was not downloaded"
store="claude-api-memory-$$-${RANDOM}"
docker run --pull=never -d --name "${store}" --user "$(id -u):$(id -g)" --read-only --tmpfs /tmp --cap-drop ALL \
  --security-opt no-new-privileges --mount "type=bind,src=${work}/memory,dst=/data" -p 127.0.0.1::8080 \
  "${store_image}" serve webdav /data --addr=:8080 >/dev/null
memory_url=''
for attempt in $(seq 1 30); do
  address="$(docker port "${store}" 8080/tcp 2>/dev/null | head -n 1 || true)"
  if [[ -n "${address}" ]] &&
    [[ "$(curl -sS --max-time 5 -o /dev/null -w '%{http_code}' -X OPTIONS "http://${address}/" 2>/dev/null || true)" == 200 ]]; then
    memory_url="http://${address}"
    break
  fi
  sleep 1
done
[[ -n "${memory_url}" ]] || fail "the role store did not answer after ${attempt} tries: $(docker logs "${store}" 2>&1 | tail -c 600)"
# turn <command>: one turn of the API's Agentic Engineer, as the native harness runs it, ended with
# <command>. Prints lane-state's acknowledgment; fails as lane-state does.
turn() {
  local output
  output="$(OTEL_RESOURCE_ATTRIBUTES='gen_ai.main_agent.id=agentic-engineer%2Fagentic-engineer-claude-api' \
    "${work}/lane-state" "${memory_url}" --session <<<"$1")" || return 1
  sed 1d <<<"${output}"
}
# Each turn leaves its report in the role's store. Print the one report there, and remove it.
run_report() {
  local reports=("${work}"/memory/runs/*/report-*.md)
  [[ "${#reports[@]}" == 1 && -f "${reports[0]}" ]] || fail "want one run report in the role store, found: ${reports[*]}"
  cat "${reports[0]}"
  rm -rf "${work}/memory/runs"
}
native_reported() {
  grep -Fxq -- '- Agent: agentic-engineer/agentic-engineer-claude-api' <<<"$1" &&
    grep -Fxq -- '- Harness: kagent-native' <<<"$1" && grep -Fxq -- '- Transcript: none' <<<"$1"
}
completion_reported() { native_reported "$1" && grep -Fxq -- '- Outcome: completed' <<<"$1" && ! grep -q '^- Refusal:' <<<"$1"; }
refusal_reported() {
  native_reported "$1" && grep -Fxq -- '- Outcome: failed' <<<"$1" &&
    [[ "$(grep '^- Refusal:' <<<"$1")" == '- Refusal: credit-or-spend-limit' ]]
}
[[ "$(turn save)" == saved ]] || fail 'a completed native turn was not saved'
completed_report="$(run_report)"
completion_reported "${completed_report}" || fail "the completed native turn's report names a refusal, or no completion: ${completed_report}"
[[ "$(turn 'release credit-or-spend-limit')" == released ]] || fail 'a refused native turn was not released'
refused_report="$(run_report)"
refusal_reported "${refused_report}" || fail "the refused native turn's report does not say why: ${refused_report}"
# A release that names more than a class is refused, and its words are kept nowhere.
refusal_text='Your credit balance is too low to access the Anthropic API.'
if turn "release ${refusal_text}" >/dev/null; then fail "lane-state took a release that names the provider's words"; fi
worded_report="$(run_report)"
grep -Fxq -- '- Outcome: failed' <<<"${worded_report}" || fail "the worded release's report does not say the turn failed: ${worded_report}"
! grep -Eq 'Refusal|credit balance|Anthropic' <<<"${worded_report}" || fail "the worded release's report keeps its words: ${worded_report}"
# Mutation controls: each check must reject a report that says the wrong thing.
without_line="$(grep -Fvx -- '- Refusal: credit-or-spend-limit' <<<"${refused_report}" || true)"
for mutant in "${without_line}" "${refused_report//credit-or-spend-limit/unclassified}" \
  "${refused_report}"$'\n'"- Refusal: ${refusal_text}" "${refused_report//kagent-native/claude-code}"; do
  if refusal_reported "${mutant}"; then fail 'test control: the refusal check accepts a report that does not say why'; fi
done
if completion_reported "${completed_report}"$'\n- Refusal: credit-or-spend-limit'; then
  fail 'test control: the completion check accepts a completed turn that names a refusal'
fi

completed=1
printf 'PASS: Claude lane\n'
