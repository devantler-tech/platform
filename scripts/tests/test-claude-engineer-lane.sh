#!/usr/bin/env bash
# Prove the Claude subscription binding's limits (devantler-tech/monorepo#4940).
#
# 1. Its rendered manifests: the subscription wrapper is switched on, the effort is set, the Claude
#    lanes share a pinned harness and OCI plugin, and each lane keeps its own provider and destinations.
# 2. The sign-in store, in its own image: it hands out nothing but the sign-in, takes no change, and is
#    up before the sign-in exists, when it answers that there is none.
set -euo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
lane="${root}/k8s/providers/hetzner/infrastructure/agents/claude-subscription"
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
holds() {
  local reason="$1" condition="$2"
  shift 2
  jq -e "$@" "${condition}" >/dev/null || fail "${reason}"
}
store=http://claude-sign-in.kagent-credentials.svc.cluster.local:8080
switch=https://api.github.com/repos/devantler-tech/monorepo/issues/5270
role_stores='["agent-improver-claude-lane-store","agentic-engineer-claude-lane-store"]'

object Harness claude-subscription | holds 'the harness is another runtime' '(.spec | keys == ["claude", "env", "substrate", "workload"]) and .spec.claude == {}'
image="$(object Harness claude-subscription | jq -er '.spec.workload.image')"
plugin_image="$(object AgentTemplate claude-subscription | jq -er '.spec.plugins[0].source.oci')"
[[ "${plugin_image}" =~ ^ghcr\.io/devantler-tech/platform-kagent-agentic-engineering-plugin@sha256:[0-9a-f]{64}$ ]] ||
  fail 'the role plugin needs its own signed OCI artifact'
object Harness claude-subscription | holds 'the shared harness does not use the pinned image and subscription settings' "
  .spec.workload == {\"image\": \$image}
  and (\$image | test(\"^ghcr[.]io/devantler-tech/platform-kagent-claude-harness@sha256:[0-9a-f]{64}$\"))
  and .spec.substrate.workerPoolRef.name == \"claude-engineer\"
  and .spec.substrate.snapshotPolicy.location == \"gs://ate-snapshots/claude-engineer/\"
  and (.spec.env | length) == 6
  and (.spec.env | map({(.name): .value}) | add | del(.LANE_MEMORY_STORE_BINDINGS)) == {
    \"LANE_SIGN_IN_URL\": \$signIn,
    \"LANE_SWITCH_URL\": \$switch,
    \"CLAUDE_CODE_EFFORT_LEVEL\": \"xhigh\",
    \"CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC\": \"1\",
    \"LANE_PLUGIN_OCI\": \$plugin
  }" --arg image "${image}" --arg plugin "${plugin_image}" --arg signIn "${store}/token" --arg switch "${switch}"
bindings="$(object Harness claude-subscription | jq -ec '.spec.env[] | select(.name == "LANE_MEMORY_STORE_BINDINGS") | .value | fromjson')"
holds 'the shared harness defines unexpected role bindings' 'length == 2' <<<"${bindings}"
object ModelConfig claude-subscription | holds 'the model is not the approved one on its own address, with a key that is none' \
  '.spec == {"provider": "Anthropic", "model": "claude-opus-5-5", "apiKeySecret": "model-placeholder", "apiKeySecretKey": "api-key"}'
placeholder="$(yq -o=json -I=0 '.spec' "${root}/k8s/providers/hetzner/infrastructure/agents/claude-api/external-secret-model-placeholder.yaml")"
holds 'the key kagent requires is not a random one' '.dataFrom[0].sourceRef.generatorRef.kind == "Password" and (has("data") | not) and (has("secretStoreRef") | not)' <<<"${placeholder}"
object AgentTemplate claude-subscription | holds 'the shared template uses a different plugin or model, or has tools' "
  (.spec | keys == [\"modelConfig\", \"plugins\", \"systemPrompt\"])
  and .spec.modelConfig.name == \"claude-subscription\"
  and .spec.plugins == [{\"source\": {\"oci\": \$plugin, \"path\": \"opt/agent-plugins/agentic-engineering\"}}]
" --arg plugin "${plugin_image}"

# The aggregate build can resolve names differently from an individual binding.
# The API lane uses the shared OCI image with its own model, state and environment.
kubectl kustomize "${lane}/.." >"${work}/catalog.yaml"
yq -N -o=json -I=0 '
  select(.metadata.namespace == "agentic-engineer")
  | select((.kind == "Agent" and .metadata.name == "agentic-engineer-claude-api")
    or ((.kind == "AgentTemplate" or .kind == "Harness") and .metadata.name == "claude-api")
    or (.kind == "AgentTemplate" and .metadata.name == "claude-api-improver-canary")
    or (.kind == "ModelConfig" and .spec.provider == "Anthropic"))
' "${work}/catalog.yaml" |
  jq -se --arg image "${image}" --arg plugin "${plugin_image}" '
    length == 6 and
    ([.[] | select(.kind == "ModelConfig") | .metadata.name] | sort) == ["claude-api", "claude-subscription"] and
    any(.[]; .kind == "Agent" and .spec.template.ref.name == "claude-api" and .spec.harnessRef.name == "claude-api"
      and ([.spec.egressPolicyRefs[].name] | sort) == ["claude-api-github", "cluster-reader", "lane-store"]) and
    any(.[]; .kind == "AgentTemplate" and .metadata.name == "claude-api" and .spec.modelConfig.name == "claude-api"
      and .spec.plugins == [{"source": {"oci": $plugin, "path": "opt/agent-plugins/agentic-engineering"}}]) and
    any(.[]; .kind == "AgentTemplate" and .metadata.name == "claude-api-improver-canary" and .spec.modelConfig.name == "claude-api") and
    any(.[]; .kind == "ModelConfig" and .metadata.name == "claude-api" and .spec == {
      "provider": "Anthropic",
      "model": "claude-opus-5-5",
      "apiKeySecret": "model-placeholder",
      "apiKeySecretKey": "api-key",
      "anthropic": {"baseUrl": "http://anthropic-proxy.kagent-credentials.svc.cluster.local:8080"}
    }) and
    any(.[]; .kind == "ModelConfig" and .metadata.name == "claude-subscription" and (.spec | has("anthropic") | not)) and
    any(.[]; .kind == "Harness" and .spec.workload == {"image": $image}
      and .spec.substrate.workerPoolRef.name == "agentic-engineer"
      and .spec.substrate.snapshotPolicy.location == "gs://ate-snapshots/agentic-engineer/"
      and (.spec.env | length) == 3
      and (.spec.env | map({(.name): .value}) | add) == {
        "GH_TOKEN": "kagent-credential-injected",
        "KUBECONFIG": "/opt/kagent-lane/kubeconfig",
        "LANE_PLUGIN_OCI": $plugin
      })' >/dev/null ||
  fail 'the full catalog does not bind the shared plugin and isolated Claude API configuration'
yq -o=json -I=0 '[select(.kind == "EgressPolicy").spec.destinations[].origin]' "${work}/rendered.yaml" |
  jq -se --arg sign_in "${store}" --argjson role_stores "${role_stores}" '
    (add | sort) == ([$sign_in, "https://api.github.com", "https://github.com"] +
      ($role_stores | map("http://" + . + ".agentic-engineer.svc.cluster.local:8080")) | sort)
  ' >/dev/null || fail 'the subscription binding names unexpected origins'
object EgressPolicy claude-subscription-github | holds 'GitHub is reached with a credential the run holds, or another than the one that only reads' \
  '.spec.destinations == [{"origin": "https://api.github.com", "authentication": {"header": "Authorization", "prefix": "Bearer ", "secretKeyRef": {"name": "brokered-claude-github-token", "key": "token"}}}, {"origin": "https://github.com", "authentication": {"header": "Authorization", "prefix": "Basic ", "secretKeyRef": {"name": "brokered-claude-github-token", "key": "basic"}}}]'
# The token comes from the token broker, under the policy claude-engineer (devantler-tech/.github), which can only
# read the monorepo. Its refresher is not the agents', and may write this one Secret, which comes empty.
object Secret brokered-claude-github-token | holds 'the Secret comes with a value' '(has("data") or has("stringData") | not) and .metadata.annotations == {"kustomize.toolkit.fluxcd.io/ssa": "IfNotPresent"}'
object Role claude-github-token-writer | holds "the refresher may do more than fill the lane's Secret" \
  '.rules == [{"apiGroups": [""], "resources": ["secrets"], "resourceNames": ["brokered-claude-github-token"], "verbs": ["patch"]}]'
object RoleBinding claude-github-token-writer | holds "something else than the lane's refresher may fill its Secret" \
  '.roleRef.name == "claude-github-token-writer" and .subjects == [{"kind": "ServiceAccount", "name": "github-token-refresher", "namespace": "claude-credentials"}]'
kubectl kustomize "${root}/k8s/providers/hetzner/github-tokens/claude-engineer" |
  yq -o=json -I=0 'select(.kind == "Deployment")' |
  holds 'the Secret is filled with another token' '.spec.template.spec | [.serviceAccountName, (.containers[].env[] | select(.name == "IDENTITY" or .name == "TARGET").value)] == ["github-token-refresher", "claude-engineer", "brokered-claude-github-token"]'
object Namespace claude-credentials | holds "the lane's refresher has no namespace, or one that does not enforce the restricted level" '.metadata.labels["pod-security.kubernetes.io/enforce"] == "restricted"'
[[ -z "$(yq 'select(.kind == "GithubAccessToken").metadata.name' "${work}/rendered.yaml")" ]] ||
  fail 'the lane mints a GitHub token of its own again'
yq -o=json -I=0 'select(.kind == "ExternalSecret" and (.spec | has("dataFrom")))' "${work}/rendered.yaml" |
  jq -se --argjson role_stores "${role_stores}" '
    (map(.metadata.name) | sort) == $role_stores and all(.[];
      .metadata.namespace == "agentic-engineer" and (.spec | has("data") or has("secretStoreRef") | not) and
      .spec.refreshInterval == "0" and .spec.target.name == .metadata.name and
      (.spec.target.template.data | keys) == ["basic", "htpasswd"] and
      .spec.dataFrom == [{sourceRef:{generatorRef:{
        apiVersion:"generators.external-secrets.io/v1alpha1", kind:"Password", name:.metadata.name}}}])
  ' >/dev/null || fail 'the lane generates credentials outside its two state stores'
object EgressPolicy claude-subscription-sign-in | holds 'the store is reached another way' ".spec == {\"destinations\": [{\"origin\": \"${store}\"}]}"
# The roles share the provider template and harness, and keep their own store policies.
while IFS='|' read -r role binding; do
  state_store="${role}-claude-lane-store"
  object Agent "${binding}" |
    holds "${role} does not resolve the shared binding and its own state policy" "
      .spec == {
        template:{ref:{name:\"claude-subscription\"}},
        harnessRef:{name:\"claude-subscription\"},
        egressPolicyRefs:[{name:\"claude-subscription-sign-in\"},{name:\"claude-subscription-github\"},{name:\$state}]
      }" \
      --arg state "${state_store}"
  object EgressPolicy "${state_store}" |
    holds "${role} has another store's origin or credential" "
      .metadata.namespace == \"agentic-engineer\" and .spec.destinations == [{
        origin:(\"http://\" + \$state + \".agentic-engineer.svc.cluster.local:8080\"),
        authentication:{header:\"Authorization\", prefix:\"Basic \", secretKeyRef:{name:\$state,key:\"basic\"}}}]
    " --arg state "${state_store}"
  object Deployment "${state_store}" |
    holds "${role} shares a selector, claim, or credential" "
      .spec.selector.matchLabels == {\"app.kubernetes.io/name\":\$state} and
      .spec.template.metadata.labels[\"app.kubernetes.io/name\"] == \$state and
      ([.spec.template.spec.volumes[] | .persistentVolumeClaim.claimName? | select(.!=null)] == [\$state]) and
      ([.spec.template.spec.volumes[] | .secret.secretName? | select(.!=null)] == [\$state])
    " --arg state "${state_store}"
  object Service "${state_store}" |
    holds "${role} exposes another role's pods" ".spec.selector == {\"app.kubernetes.io/name\":\$state}" --arg state "${state_store}"
  object CiliumNetworkPolicy "${state_store}" |
    jq -se --arg state "${state_store}" '
      {"app.kubernetes.io/name":$state} as $labels |
      [{ports:[{port:"8080",protocol:"TCP"}]}] as $port |
      length == 2 and
      any(.[]; .metadata.namespace == "agentic-engineer" and
        .spec.endpointSelector.matchLabels == $labels and
        .spec.enableDefaultDeny == {ingress:true,egress:true} and (.spec | has("egress") | not) and
        .spec.egressDeny == [{toEntities:["all"]}] and
        .spec.ingress == [{fromEndpoints:[{matchLabels:{"k8s:io.kubernetes.pod.namespace":"ate-system",app:"atenet-egress"}}],toPorts:$port}]) and
      any(.[]; .metadata.namespace == "ate-system" and .spec.endpointSelector.matchLabels == {app:"atenet-egress"} and
        .spec.egress == [{toEndpoints:[{matchLabels:($labels+{"k8s:io.kubernetes.pod.namespace":"agentic-engineer"})}],toPorts:$port}])
    ' >/dev/null || fail "${role} is reachable outside the gateway's dedicated route"
  origin="$(object EgressPolicy "${state_store}" | jq -er '.spec.destinations[0].origin')"
  holds "${role} does not select its own role and origin in the shared harness" "
    [.[] | select(.agent == \$agent)] == [{agent:\$agent,role:\$role,origin:\$origin}]
  " --arg agent "agentic-engineer/${binding}" --arg role "${role}" --arg origin "${origin}" <<<"${bindings}"
done <<'ROLES'
agentic-engineer|agent-engineer-claude-subscription
agent-improver|agent-improver-claude-subscription
ROLES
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
yq -N -o=json -I=0 '
  select(.kind == "Agent" or .kind == "AgentTemplate" or .kind == "Harness")
  | select(.metadata.namespace == "agentic-engineer")
' "${work}/infrastructure.yaml" | jq -se '
  (map([.kind, .metadata.name]) | sort) == ([
    ["Agent","agentic-engineer-claude-api"], ["Agent","agent-engineer-claude-subscription"],
    ["Agent","agent-improver-claude-subscription"], ["Agent","agent-improver-claude-api"],
    ["AgentTemplate","claude-api"], ["AgentTemplate","claude-subscription"], ["AgentTemplate","claude-api-improver-canary"],
    ["Harness","claude-api"], ["Harness","claude-subscription"], ["Harness","claude-api-improver-canary"]
  ] | sort)
' >/dev/null || fail 'the infrastructure stage has an incomplete or duplicate catalog'
api_canary_image="$(yq -er '.spec.workload.image' "${lane}/../claude-api/improver/harness.yaml")"
[[ "${api_canary_image}" =~ ^ghcr\.io/devantler-tech/platform-kagent-claude-harness@sha256:[0-9a-f]{64}$ ]] ||
  fail 'the API Improver canary needs its own pinned harness image'
yq -N -o=json -I=0 '
  select(.metadata.namespace == "agentic-engineer")
  | select(.metadata.name == "agent-improver-claude-api" or .metadata.name == "claude-api-improver-canary"
    or ((.kind == "EgressPolicy" or .kind == "CiliumNetworkPolicy") and
      .metadata.name == "agent-improver-claude-api-lane-store"))
' "${work}/infrastructure.yaml" | jq -se --arg image "${api_canary_image}" '
  "agent-improver-claude-api-lane-store" as $store |
  ([.[] | select(.kind == "EgressPolicy") | .spec.destinations[]]) as $destinations |
  length == 5 and
  any(.[]; .kind == "Agent" and .spec == {
    template:{ref:{name:"claude-api-improver-canary"}}, harnessRef:{name:"claude-api-improver-canary"}, egressPolicyRefs:[{name:$store}]
  }) and
  any(.[]; .kind == "AgentTemplate" and .spec.modelConfig.name == "claude-api" and
    (.spec | has("tools") or has("plugins") | not)) and
  any(.[]; .kind == "CiliumNetworkPolicy" and
    .spec.endpointSelector.matchLabels == {"app.kubernetes.io/name":$store} and
    .spec.egressDeny == [{toEntities:["all"]}]) and
  any(.[]; .kind == "Harness" and .spec.workload == {image:$image} and
    .spec.substrate.snapshotPolicy.location == "gs://ate-snapshots/agent-improver-claude-api/") and
  $destinations == [{
    origin:("http://" + $store + ".agentic-engineer.svc.cluster.local:8080"),
    authentication:{header:"Authorization",prefix:"Basic ",secretKeyRef:{key:"basic",name:$store}}
  }]
' >/dev/null || fail 'the Claude API Improver canary differs from its isolated harness or store'
{
  cat "${work}/apps.yaml"
  printf '\n---\n'
  cat "${work}/infrastructure.yaml"
} >"${work}/consumers.yaml"
# Worker allows are additive with the more narrowly scoped role-store and endpoint policies.
yq -o=json -I=0 'select(.kind == "CiliumNetworkPolicy" and .metadata.name == "allow-agentic-engineer" and .metadata.namespace == "agentic-engineer")' "${work}/infrastructure.yaml" |
  jq -se 'length == 1 and any(.[0].spec.endpointSelector.matchExpressions[];
    . == {key:"app.kubernetes.io/component",operator:"NotIn",values:["role-state-store","private-agent-endpoint"]})' >/dev/null ||
  fail 'the worker network policy does not exclude role stores and private endpoints'
yq -o=json -I=0 'select(.kind == "Deployment" and .metadata.namespace == "agentic-engineer")' "${work}/infrastructure.yaml" |
  jq -se --argjson role_stores "${role_stores}" '
    ($role_stores + ["agent-improver-claude-api-lane-store"] | sort) as $stores |
    [ .[] | select(.spec.template.metadata.labels["app.kubernetes.io/component"] == "role-state-store") | .metadata.name ]
    | sort == $stores' >/dev/null ||
  fail 'the rendered role store pods lack the worker exclusion label'
# The credit-funded state check gets a separate writer and remains disabled
# until the approved schedule windows are configured.
yq -o=json -I=0 'select(.kind == "Agent" and .metadata.name == "agent-improver-claude-api")' "${work}/infrastructure.yaml" |
  holds 'the API Improver can reach something other than its dedicated state store through an explicit policy' '
    .metadata.namespace == "agentic-engineer" and
    .spec.egressPolicyRefs == [{name:"agent-improver-claude-api-lane-store"}] and
    .spec.harnessRef.name == "claude-api-improver-canary" and .spec.template.ref.name == "claude-api-improver-canary"'
yq -o=json -I=0 'select(.kind == "Harness" and .metadata.name == "claude-api-improver-canary")' "${work}/infrastructure.yaml" |
  holds 'the API Improver state check must bind a schedule and keep its run windows disabled' '
    .spec.env | map({key:.name,value:.value}) | from_entries |
    keys == ["LANE_CLAUDE_API_CANARY_SCHEDULE_ID","LANE_CLAUDE_API_CANARY_STARTS","LANE_MEMORY_STORE_BINDINGS"] and
    (.LANE_CLAUDE_API_CANARY_SCHEDULE_ID | test("^[0-9a-f]{8}-([0-9a-f]{4}-){3}[0-9a-f]{12}$")) and
    .LANE_CLAUDE_API_CANARY_STARTS == "" and
    (.LANE_MEMORY_STORE_BINDINGS | fromjson) == [{
      agent:"agentic-engineer/agent-improver-claude-api",
      role:"agent-improver",
      origin:"http://agent-improver-claude-api-lane-store.agentic-engineer.svc.cluster.local:8080"}]'
yq -o=json -I=0 'select(.kind == "CiliumNetworkPolicy" and .metadata.name == "allow-egress-gateway")' "${work}/infrastructure.yaml" |
  holds 'the gateway may not reach the store' '[.spec.egress[] | select(has("toPorts") | not) | .toEndpoints[]?.matchLabels] | any(. == {"k8s:io.kubernetes.pod.namespace": "kagent-credentials"})'
yq -o=json -I=0 'select(.kind == "EgressPolicy")' "${work}/consumers.yaml" >"${work}/egress.json"
jq -se '(map(select(.metadata.name == "claude-subscription-sign-in")) | length == 1) and (length >= 4)' "${work}/egress.json" >/dev/null || fail 'the egress policies were not all examined'
jq -se '[.[] | select(.metadata.name != "claude-subscription-sign-in") | .spec.destinations[].origin | select(test("//(claude-sign-in|[*])[.]kagent-credentials[.]svc"))] == []' "${work}/egress.json" >/dev/null ||
  fail 'another egress policy covers the store'
# Both active kagent projections need read access to their own OpenBao records.
kagent_policy="$(
  yq -N 'select(.kind == "Job" and .metadata.name == "vault-config" and .metadata.namespace == "openbao") |
    .spec.template.spec.containers[] | select(.name == "vault-config") | .command[2]' "${work}/infrastructure.yaml" |
    awk '
      $1 == "bao" && $2 == "policy" && $3 == "write" && $4 == "app-kagent-readonly" {
        count++; reading = 1; next
      }
      $0 == "POLICY" && reading { reading = 0; next }
      reading { print }
      END { if (count != 1 || reading) exit 1 }
    '
)" || fail 'could not read the deployed kagent credential policy'
expected_kagent_policy="$(
  cat <<'POLICY'
path "secret/data/apps/kagent/anthropic-federation" {
  capabilities = ["read"]
}
path "secret/data/apps/kagent/claude-sign-in" {
  capabilities = ["read"]
}
POLICY
)"
[[ "${kagent_policy}" == "${expected_kagent_policy}" ]] ||
  fail 'the OpenBao kagent policy must grant read access to exactly the two active records'

# The OpenBao rule above grants the projection access to the record. Only the
# lane may reference the sign-in store itself.
policy_rule="${root}/k8s/bases/infrastructure/openbao/config/job.yaml:              path \"secret/data/apps/kagent/claude-sign-in\" {"
outside_lane_references="$(
  grep -rH --include='*.yaml' -F 'claude-sign-in' "${root}/k8s" |
    awk -v lane="${lane}/" -v policy_rule="${policy_rule}" 'index($0, lane) != 1 && $0 != policy_rule'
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
[[ "$(yq 'select(.kind == "Secret").metadata.name' "${work}/rendered.yaml")" == brokered-claude-github-token ]] ||
  fail 'the lane defines a direct Secret besides its empty broker token'
yq -o=json -I=0 'select(.kind == "Password")' "${work}/rendered.yaml" |
  jq -se --argjson role_stores "${role_stores}" '(map(.metadata.name) | sort) == $role_stores and all(.[]; .metadata.namespace == "agentic-engineer")' >/dev/null ||
  fail 'the lane creates a password outside its two state stores'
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
