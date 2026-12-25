#!/usr/bin/env bash

# Actual Budget runs in its own user namespace in production (#3604, permanent
# since #3605). Exercise the deployed chart and every Flux post-renderer: a
# HelmRelease-only assertion cannot detect a chart value that never reaches its
# pod template.
set -euo pipefail

root_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
# shellcheck source=/dev/null
source "${root_dir}/scripts/tests/lib/helm-pull.shlib"
readonly root_dir
scratch_dir="$(mktemp -d)"
readonly scratch_dir
trap 'rm -rf "${scratch_dir}"' EXIT

# Print the supplied failure message to stderr and stop the regression.
fail() {
  printf 'FAIL: %s\n' "$1" >&2
  exit 1
}

for tool in kubectl yq jq helm; do
  command -v "${tool}" >/dev/null || fail "${tool} is required"
done

cp -R "${root_dir}/k8s" "${scratch_dir}/k8s"
readonly apps_dir="${scratch_dir}/k8s/providers/hetzner/apps"
# The two patch entries that together make up the setting: the namespace label
# for the admission rule and the post-renderer that sets hostUsers.
readonly label_patch='actual-budget/patches/enable-user-namespaces.yaml'
readonly pod_patch='actual-budget/patches/disable-host-users.yaml'

# Render the overlay directory in $1 to a sorted JSON resource array at $2.
render_overlay() {
  kubectl kustomize "$1" | yq ea -o=json '[.]' | jq -S . >"$2"
}

# Write the Actual Budget HelmRelease from resource array $1 to file $2.
# Fail when the overlay does not contain the expected release.
extract_release() {
  jq -e '.[] | select(.kind == "HelmRelease" and
    .metadata.namespace == "actual-budget" and .metadata.name == "actual-budget")' "$1" >"$2"
}

# Production must reference each patch exactly once; the pod patch must target
# exactly the Actual Budget HelmRelease.
LABEL="${label_patch}" yq -e '[.patches[] | select(.path == strenv(LABEL))] | length == 1' \
  "${apps_dir}/kustomization.yaml" >/dev/null 2>&1 ||
  fail 'production must reference the Actual Budget namespace label patch exactly once'
POD="${pod_patch}" yq -o=json '[.patches[] | select(.path == strenv(POD))]' "${apps_dir}/kustomization.yaml" 2>/dev/null |
  jq -e 'length == 1 and .[0].target == {"group": "helm.toolkit.fluxcd.io", "version": "v2",
    "kind": "HelmRelease", "name": "actual-budget", "namespace": "actual-budget"}' >/dev/null ||
  fail 'production must reference the Actual Budget hostUsers patch exactly once, targeting only its HelmRelease'
# Keep both entries so re-enabling after the rollback below restores them as committed.
LABEL="${label_patch}" POD="${pod_patch}" yq -o=json \
  '[.patches[] | select(.path == strenv(LABEL) or .path == strenv(POD))]' \
  "${apps_dir}/kustomization.yaml" >"${scratch_dir}/entries.json"

render_overlay "${apps_dir}" "${scratch_dir}/on.json"
render_overlay "${scratch_dir}/k8s/providers/docker/apps" "${scratch_dir}/local-before.json"
# The setting is production-only: the local overlay must carry neither the
# namespace enforcement label nor a post-renderer that sets hostUsers.
jq -e '([.[] | select(.kind == "Namespace" and .metadata.name == "actual-budget") |
    .metadata.labels["pod-security.devantler.tech/user-namespaces"] | select(. != null)] | length == 0) and
  ([.[] | select(.kind == "HelmRelease" and .metadata.namespace == "actual-budget" and
      .metadata.name == "actual-budget") | .spec.postRenderers[]? | tostring |
    select(test("hostUsers"))] | length == 0)' \
  "${scratch_dir}/local-before.json" >/dev/null || fail 'the setting must not reach the local overlay'
extract_release "${scratch_dir}/on.json" "${scratch_dir}/on-release.json"
jq -e '[.[] | select(.kind == "Namespace" and .metadata.name == "actual-budget") |
  .metadata.labels["pod-security.devantler.tech/user-namespaces"]] == ["enabled"]' \
  "${scratch_dir}/on.json" >/dev/null || fail 'production must enable the namespace enforcement policy'

# Build the disabled state by removing both patch entries, which is exactly
# the documented rollback.
LABEL="${label_patch}" POD="${pod_patch}" \
  yq -i '.patches |= map(select(.path != strenv(LABEL) and .path != strenv(POD)))' \
  "${apps_dir}/kustomization.yaml"
render_overlay "${apps_dir}" "${scratch_dir}/off.json"
extract_release "${scratch_dir}/off.json" "${scratch_dir}/off-release.json"
jq -e '[.[] | select(.kind == "Namespace" and .metadata.name == "actual-budget") |
  .metadata.labels["pod-security.devantler.tech/user-namespaces"]] == [null]' \
  "${scratch_dir}/off.json" >/dev/null || fail 'rollback must remove the namespace enforcement label'

# The complete overlay may differ only by this namespace label and one appended
# post-renderer on this release. This catches collateral changes to other apps,
# storage declarations, security contexts, or existing authentication patches.
jq -S 'map(if .kind == "Namespace" and .metadata.name == "actual-budget" then
    del(.metadata.labels["pod-security.devantler.tech/user-namespaces"])
  elif .kind == "HelmRelease" and .metadata.namespace == "actual-budget" and
      .metadata.name == "actual-budget" then
    .spec.postRenderers |= .[:-1]
  else . end)' "${scratch_dir}/on.json" >"${scratch_dir}/normalized.json"
diff -u "${scratch_dir}/off.json" "${scratch_dir}/normalized.json" ||
  fail 'the setting changes resources beyond the pod and namespace user-namespace settings'

render_overlay "${scratch_dir}/k8s/providers/docker/apps" "${scratch_dir}/local-after.json"
cmp "${scratch_dir}/local-before.json" "${scratch_dir}/local-after.json" ||
  fail 'the production setting must not affect the local overlay'

# Re-enabling after a rollback must reproduce the committed render exactly.
ENTRIES="$(cat "${scratch_dir}/entries.json")" yq -i '.patches += (strenv(ENTRIES) | from_json)' \
  "${apps_dir}/kustomization.yaml"
render_overlay "${apps_dir}" "${scratch_dir}/reenabled.json"
cmp "${scratch_dir}/on.json" "${scratch_dir}/reenabled.json" ||
  fail 're-enabling after rollback must restore the committed resources exactly'

chart_name="$(jq -r '.spec.chart.spec.chart' "${scratch_dir}/off-release.json")"
chart_version="$(jq -r '.spec.chart.spec.version' "${scratch_dir}/off-release.json")"
chart_repo="$(yq -r '.spec.url' "${root_dir}/k8s/bases/apps/actual-budget/helm-repository.yaml")"
helm_pull "${chart_name}" --repo "${chart_repo}" --version "${chart_version}" \
  --destination "${scratch_dir}"
readonly chart_archive="${scratch_dir}/${chart_name}-${chart_version}.tgz"

# Render the off/on release named by $1 with its production replica count and
# ordered Flux post-renderers, saving the resulting workload as sorted JSON.
render_workload() {
  local mode="$1" renderer_count index replicas configured_replicas
  local release="${scratch_dir}/${mode}-release.json"
  local render_dir="${scratch_dir}/${mode}"
  mkdir -p "${render_dir}"
  # Resolve the declared default and production ConfigMap instead of forcing
  # one replica: the assertion below must catch an unsafe production increase.
  replicas="$(jq -r '.spec.values.replicaCount' "${release}")"
  if [[ "${replicas}" =~ ^\$\{actual_budget_replicas:=([0-9]+)\}$ ]]; then
    replicas="${BASH_REMATCH[1]}"
    configured_replicas="$(yq -r '.data.actual_budget_replicas // ""' \
      "${scratch_dir}/k8s/clusters/prod/bootstrap/config-map.yaml")"
    replicas="${configured_replicas:-${replicas}}"
  fi
  [[ "${replicas}" =~ ^[0-9]+$ ]] || fail 'production replica count must resolve to an integer'
  jq --arg replicas "${replicas}" '.spec.values | .replicaCount = ($replicas | tonumber)' \
    "${release}" >"${render_dir}/values.json"
  helm template actual-budget "${chart_archive}" --namespace actual-budget \
    --values "${render_dir}/values.json" >"${render_dir}/resources.yaml"
  renderer_count="$(jq '.spec.postRenderers | length' "${release}")"
  for ((index = 0; index < renderer_count; index++)); do
    jq --argjson index "${index}" '{apiVersion: "kustomize.config.k8s.io/v1beta1",
      kind: "Kustomization", resources: ["resources.yaml"]} +
      .spec.postRenderers[$index].kustomize' "${release}" >"${render_dir}/kustomization.yaml"
    kubectl kustomize "${render_dir}" >"${render_dir}/next.yaml"
    mv "${render_dir}/next.yaml" "${render_dir}/resources.yaml"
  done
  yq ea -o=json '[.]' "${render_dir}/resources.yaml" | jq -S . >"${scratch_dir}/${mode}-workload.json"
}

render_workload off
render_workload on
jq -e '[.[] | select(.kind == "Deployment") | .spec.template.spec.hostUsers] == [false]' \
  "${scratch_dir}/on-workload.json" >/dev/null || fail 'production must reach the rendered Deployment'
jq -e '[.[] | select(.kind == "Deployment") | .spec.template.spec.hostUsers] == [null]' \
  "${scratch_dir}/off-workload.json" >/dev/null || fail 'rollback must restore host user namespaces'
jq -S 'map(if .kind == "Deployment" then del(.spec.template.spec.hostUsers) else . end)' \
  "${scratch_dir}/on-workload.json" >"${scratch_dir}/normalized-workload.json"
diff -u "${scratch_dir}/off-workload.json" "${scratch_dir}/normalized-workload.json" ||
  fail 'the setting must preserve the complete workload, including PVCs and both containers'
jq -e '[.[] | select(.kind == "Deployment") |
  .spec.strategy.type == "Recreate" and .spec.replicas == 1 and
  (.spec.template.spec.containers | length) == 2 and
  .spec.template.spec.volumes[0].name == "data" and
  (.spec.template.spec.volumes | map(select(has("persistentVolumeClaim")) |
      {(.name): .persistentVolumeClaim}) | add) == {
    "data": {"claimName": "actual-budget-data-v2"}} and
  (.spec.template.spec | has("initContainers") | not)] == [true]' \
  "${scratch_dir}/on-workload.json" >/dev/null || fail 'one writer must serve only the V2 claim'
# The server must present the client that Dex registers for it, and both must
# take its credential from the same place. A mix locks everyone out.
readonly dex_patch="${scratch_dir}/k8s/providers/hetzner/infrastructure/controllers/dex/patches/stage-actual-budget-oidc-client.yaml"
readonly app_credential="${apps_dir}/actual-budget/oidc/external-secret-actual-budget-oidc-v1.yaml"
readonly dex_credential="${apps_dir}/actual-budget/oidc/external-secret-dex-actual-budget-oidc-v1.yaml"
dex_client="$(yq -r '.[] | select(.path == "/spec/values/config/staticClients/-") | .value.id' "${dex_patch}")"
app_secret="$(yq -r '.spec.target.name' "${app_credential}")"
app_source="$(yq -o=json -I=0 '.spec.data' "${app_credential}")"
[[ "$(yq '.spec.data | length' "${app_credential}")" == 1 &&
"${app_source}" == "$(yq -o=json -I=0 '.spec.data' "${dex_credential}")" ]] ||
  fail 'Actual Budget and Dex must read the same stored credential'
yq -o=json '.' "${dex_patch}" | jq -e \
  --arg secret "$(yq -r '.spec.target.name' "${dex_credential}")" '
  (.[] | select(.path == "/spec/values/config/staticClients/-") | .value) as $client |
  [.[] | select(.path == "/spec/values/envVars/-") | .value |
    select(.name == $client.secretEnv) | .valueFrom.secretKeyRef |
    {name, key}] == [{"name": $secret, "key": "client-secret"}]' >/dev/null ||
  fail 'the Dex client must use the credential that Dex reads for Actual Budget'
hostname="$(jq -r '[.[] | select(.kind == "Deployment") | .spec.template.spec.containers[].env[]? |
  select(.name == "ACTUAL_OPENID_SERVER_HOSTNAME") | .value] | join(" ")' "${scratch_dir}/on-workload.json")"
CALLBACK="${hostname}/openid/callback" yq -e '[.[] | select(.path == "/spec/values/config/staticClients/-") |
  .value.redirectURIs[] | select(. == strenv(CALLBACK))] | length == 1' "${dex_patch}" >/dev/null 2>&1 ||
  fail 'the Dex client must accept the address Actual Budget returns to'
jq -e --arg client "${dex_client}" --arg secret "${app_secret}" '[.[] | select(.kind == "Deployment") |
  .spec.template.spec |
  ([.containers[] | select(any(.volumeMounts[]; .mountPath == "/var/run/actual-openid")) |
      .env[] | select(.name == "ACTUAL_OPENID_CLIENT_ID") | .value] == [$client]) and
  ([.volumes[] | select(.name == "openid-client-credential") | .secret |
      {secretName, items}] == [{"secretName": $secret,
        "items": [{"key": "client-secret", "path": "client-secret"}]}])] == [true]' \
  "${scratch_dir}/on-workload.json" >/dev/null ||
  fail 'production must sign in through its own Dex client and credential'
# Both read the credential only at startup, so both must restart when it changes, and
# within minutes of each other: a new sign-in fails while they disagree.
readonly reload='secret.reloader.stakater.com/reload'
jq -e --arg key "${reload}" --arg secret "${app_secret}" '[.[] | select(.kind == "Deployment") |
  .metadata.annotations[$key] // "" | split(",") | index($secret) != null] == [true]' \
  "${scratch_dir}/on-workload.json" >/dev/null ||
  fail 'Actual Budget must restart when its sign-in credential changes'
# Print the Dex HelmRelease that provider $1 deploys.
dex_release() {
  kubectl kustomize "${scratch_dir}/k8s/providers/$1/infrastructure/controllers" | yq ea -o=json '[.]' |
    jq '[.[] | select(.kind == "HelmRelease" and .metadata.name == "dex" and .metadata.namespace == "dex")]'
}
dex_release hetzner >"${scratch_dir}/dex-prod.json"
dex_release docker >"${scratch_dir}/dex-local.json"
jq -e --arg key "${reload}" --arg secret "$(yq -r '.spec.target.name' "${dex_credential}")" '
  [.[].spec.values.deploymentAnnotations[$key] // "" | split(",") | index($secret) != null] == [true]' \
  "${scratch_dir}/dex-prod.json" >/dev/null ||
  fail "Dex must restart when Actual Budget's sign-in credential changes"
[[ "$(yq -r '.spec.refreshInterval' "${app_credential}")" == 5m &&
"$(yq -r '.spec.refreshInterval' "${dex_credential}")" == 5m ]] ||
  fail 'Actual Budget and Dex must both pick up a new credential within 5 minutes'
# Each cluster accepts Actual Budget on exactly one client: its own in production, the shared
# one locally.
for cluster in prod:"${dex_client}" local:public-client; do
  jq -e --arg client "${cluster#*:}" --arg callback "${hostname}/openid/callback" '
    [.[].spec.values.config.staticClients[] | select(any(.redirectURIs[]?; . == $callback)) | .id] == [$client]' \
    "${scratch_dir}/dex-${cluster%%:*}.json" >/dev/null ||
    fail "only the ${cluster#*:} client may accept Actual Budget (${cluster%%:*})"
done
# A new credential is made on a schedule and replaces the stored one that both read.
# Judge what production deploys, so a file that no overlay includes fails here.
for secret in "${app_credential}" "${dex_credential}"; do
  jq -e --argjson want "$(yq -o=json '.' "${secret}")" 'any(.[]; . == $want)' "${scratch_dir}/on.json" >/dev/null ||
    fail "production must deploy $(basename "${secret}")"
done
kubectl kustomize "${scratch_dir}/k8s/providers/hetzner/infrastructure" | yq ea -o=json '[.]' | jq -e \
  --arg key "$(yq -r '.spec.data[0].remoteRef.key' "${app_credential}")" \
  --arg property "$(yq -r '.spec.data[0].remoteRef.property' "${app_credential}")" '
  . as $all |
  [.[] | select(.kind == "PushSecret" and any(.spec.data[]; .match.remoteRef.remoteKey == $key))] as $pushes |
  ($pushes | length) == 1 and ($pushes[0] |
    .spec.updatePolicy == "Replace" and .spec.refreshInterval == "1h" and
    .spec.secretStoreRefs == [{name: "openbao", kind: "ClusterSecretStore"}] and
    [.spec.data[].match] == [{secretKey: "password", remoteRef: {remoteKey: $key, property: $property}}]) and
  ([$all[] | select(.kind == "ExternalSecret" and .metadata.namespace == $pushes[0].metadata.namespace and
      .spec.target.name == $pushes[0].spec.selector.secret.name)] | length == 1 and (.[0] |
    .spec.refreshPolicy == "Periodic" and .spec.refreshInterval == "2160h" and
    (.spec.dataFrom[0].sourceRef.generatorRef as $made |
      any($all[]; .kind == "Password" and .kind == $made.kind and .metadata.name == $made.name))))' >/dev/null ||
  fail "Actual Budget's sign-in credential must be replaced on a schedule where both sides read it"
jq -e 'all(.[]; .kind != "PersistentVolumeClaim")' "${scratch_dir}/on-workload.json" >/dev/null ||
  fail 'the production chart must use its existing V2 claim without provisioning a claim'

printf 'PASS: Actual Budget runs in its own user namespace in production; the setting changes only hostUsers and enforcement, and rollback preserves storage. It signs in through its own Dex client\n'
