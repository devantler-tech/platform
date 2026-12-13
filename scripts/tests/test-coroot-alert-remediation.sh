#!/usr/bin/env bash

set -euo pipefail

root_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
readonly root_dir
readonly policy_dir="${root_dir}/k8s/bases/infrastructure/cluster-policies"
readonly kubescape_release="${root_dir}/k8s/bases/infrastructure/controllers/kubescape/helm-release.yaml"
readonly alertmanager_release="${root_dir}/k8s/providers/hetzner/infrastructure/controllers/alertmanager/helm-release.yaml"
readonly coroot="${root_dir}/k8s/bases/infrastructure/coroot/coroot.yaml"
readonly coroot_patch="${root_dir}/k8s/providers/hetzner/infrastructure/coroot/patches/enable-ha.yaml"
readonly coroot_db="${root_dir}/k8s/providers/hetzner/infrastructure/coroot/cluster.yaml"
readonly vault_snapshot="${root_dir}/k8s/bases/infrastructure/openbao/backup/cron-job.yaml"
readonly heartbeat="${CLUSTER_HEARTBEAT_MANIFEST:-${root_dir}/k8s/bases/infrastructure/healthchecks/heartbeat/cron-job.yaml}"

fail() {
  printf 'FAIL: %s\n' "$1" >&2
  exit 1
}

command -v yq >/dev/null 2>&1 || fail 'yq v4 is required'
command -v kubectl >/dev/null 2>&1 || fail 'kubectl is required'
command -v jq >/dev/null 2>&1 || fail 'jq is required'

# The heartbeat calls a dotted public hostname, not a relative cluster service.
# Keep its resolver change local to that template, without replacing cluster DNS.
yq -e '
  .spec.jobTemplate.spec.template.spec |
  (((.dnsConfig.options | length) == 1) and
  (.dnsConfig.options[0].name == "ndots") and
  (.dnsConfig.options[0].value == "1") and
  ((.dnsPolicy // "ClusterFirst") == "ClusterFirst") and
  (.dnsConfig.nameservers == null) and (.dnsConfig.searches == null))
' "${heartbeat}" >/dev/null ||
  fail 'the heartbeat must try dotted names first without overriding cluster DNS or search domains'

command -v kyverno >/dev/null 2>&1 || fail 'Kyverno CLI is required'

policies="$(kubectl kustomize "${policy_dir}")" ||
  fail 'the cluster-policy bundle must render'
readonly policies

ssa_count="$(
  yq ea -N -r '
    [select(
      .kind == "ClusterPolicy" and
      .metadata.name == "add-default-deny" and
      .spec.useServerSideApply == true
    )] | length
  ' - <<<"${policies}"
)"
readonly ssa_count
[[ "${ssa_count}" == '1' ]] ||
  fail 'add-default-deny must use server-side apply for synchronized generated resources'

node_agent_tag="$(yq -er '.spec.values.nodeAgent.image.tag' "${kubescape_release}")" ||
  fail 'the Kubescape node-agent image tag is missing'
readonly node_agent_tag
[[ "${node_agent_tag}" == 'v0.3.219-alerts.1-nsfd.2-c7f1aacf1df4e20fd568426b2503915a08bfa342@sha256:3c48c3568adc0e14600757aa2e199281d09b6874000716f4445c0d94bf5ff329' ]] ||
  fail 'Kubescape node-agent must use the exact signed alert-remediation and namespace-descriptor build'

node_agent_repository="$(yq -er '.spec.values.nodeAgent.image.repository' "${kubescape_release}")" ||
  fail 'the Kubescape node-agent image repository is missing'
readonly node_agent_repository
[[ "${node_agent_repository}" == 'ghcr.io/devantler-tech/platform-kubescape-node-agent' ]] ||
  fail 'Kubescape node-agent must use the dedicated signed compatibility repository'

kubescape_probe_patch="$(
  yq -er '.spec.postRenderers[].kustomize.patches[] |
    select(.target.kind == "Deployment" and .target.name == "^kubescape$") |
    .patch' "${kubescape_release}"
)" || fail 'the Kubescape liveness-probe patch is missing'
readonly kubescape_probe_patch
[[ "${kubescape_probe_patch}" == *'/spec/template/spec/containers/0/livenessProbe/timeoutSeconds'* &&
  "${kubescape_probe_patch}" == *$'value: 5'* ]] ||
  fail 'Kubescape liveness must tolerate scan-time response latency for five seconds'

node_agent_probe_patch="$(
  yq -er '.spec.postRenderers[].kustomize.patches[] |
    select(
      .target.kind == "DaemonSet" and
      .target.name == "^node-agent$" and
      (.patch | contains("/startupProbe/timeoutSeconds"))
    ) | .patch' "${kubescape_release}"
)" || fail 'the node-agent probe-latency patch is missing'
readonly node_agent_probe_patch
[[ "${node_agent_probe_patch}" == *'/spec/template/spec/containers/0/startupProbe/timeoutSeconds'* &&
  "${node_agent_probe_patch}" == *'/spec/template/spec/containers/0/startupProbe/initialDelaySeconds'* &&
  "${node_agent_probe_patch}" == *$'value: 120'* &&
  "${node_agent_probe_patch}" == *'/spec/template/spec/containers/0/readinessProbe/timeoutSeconds'* &&
  "${node_agent_probe_patch}" == *'/spec/template/spec/containers/0/lifecycle'* &&
  "${node_agent_probe_patch}" == *$'preStop:\n      sleep:\n        seconds: 10'* &&
  "$(grep -c 'value: 5' <<<"${node_agent_probe_patch}")" == '2' ]] ||
  fail 'node-agent must have startup headroom, five-second probes, and a ten-second graceful pre-stop'

# One node agent is replaced at a time and takes about 2.5 minutes, so a rollout
# over the six workers needs more than 15 minutes. The release must wait longer
# than that, and give up before the Kustomization that waits on it does.
release_timeout="$(yq -er '.spec.timeout' "${kubescape_release}")" ||
  fail 'the Kubescape release timeout is missing'
controllers_timeout="$(yq -er '
  .patches[].patch | from_yaml |
  select(tag == "!!map" and .kind == "Kustomization" and .metadata.name == "infrastructure-controllers") |
  .spec.timeout' "${root_dir}/k8s/clusters/prod/kustomization.yaml")" ||
  fail 'the production infrastructure-controllers timeout is missing'
[[ "${release_timeout}" =~ ^[0-9]+m$ && "${controllers_timeout}" =~ ^[0-9]+m$ ]] ||
  fail 'the Kubescape rollout timeouts must be whole minutes'
((10#${release_timeout%m} >= 20)) ||
  fail 'the Kubescape release must wait for a full six-node agent rollout'
((10#${release_timeout%m} < 10#${controllers_timeout%m})) ||
  fail 'the Kubescape release must time out before the Kustomization that waits on it'

alertmanager_probe="$(yq -o=json -I=0 '.spec.values.readinessProbe' "${alertmanager_release}")" ||
  fail 'the Alertmanager readiness probe values are missing from its owning HelmRelease'
readonly alertmanager_probe
[[ "${alertmanager_probe}" == '{"httpGet":{"path":"/","port":"http"},"initialDelaySeconds":30,"timeoutSeconds":5}' ]] ||
  fail 'Alertmanager readiness must keep the chart endpoint, wait thirty seconds, and tolerate five-second responses'

alertmanager_peer_service_patch="$(
  yq -er '.spec.postRenderers[].kustomize.patches[] |
    select(.target.kind == "Service" and .target.name == "^alertmanager-headless$") |
    .patch' "${alertmanager_release}"
)" || fail 'the Alertmanager headless peer-service patch is missing'
readonly alertmanager_peer_service_patch
[[ "${alertmanager_peer_service_patch}" == *'/spec/publishNotReadyAddresses'* &&
  "${alertmanager_peer_service_patch}" == *$'value: true'* ]] ||
  fail 'Alertmanager peer DNS must publish stable names before readiness'

alertmanager_noop_patch_count="$(
  yq -r '[.spec.postRenderers[].kustomize.patches[] |
    select(.target.kind == "StatefulSet" and .target.name == "^alertmanager$")] | length' \
    "${kubescape_release}"
)" || fail 'the Kubescape post-renderer patches could not be inspected'
readonly alertmanager_noop_patch_count
[[ "${alertmanager_noop_patch_count}" == '0' ]] ||
  fail 'the Kubescape HelmRelease must not carry a no-op patch for separately owned Alertmanager'

summary_workers="$(
  yq -er '.spec.values.storage.kindQueues.vulnerabilitymanifestsummaries.workerCount' \
    "${kubescape_release}"
)" || fail 'the vulnerability-manifest-summary queue worker count is missing'
readonly summary_workers
[[ "${summary_workers}" == '1' ]] ||
  fail 'vulnerability-manifest-summary writes must be serialized'

vex_capacity="$(
  yq -er '.spec.values.storage.kindQueues.openvulnerabilityexchangecontainers.maxObjectSize' \
    "${kubescape_release}"
)" || fail 'the VEX queue object-size limit is missing'
readonly vex_capacity
# The record grows with the vulnerability feed: the same Backstage 1.52.0 image went
# from 6,604,551 bytes (2026-09-20) to 8,551,938 bytes (2026-10-06), which passed the
# former 8 MB ceiling after sixteen days and had every later write refused (#3955).
# Require the ceiling the chart gives the vulnerability manifests a VEX record is
# derived from, and at least twice the largest record seen, so a limit set a few
# percent above one day's payload cannot come back.
readonly vex_largest_observed=8551938
readonly vulnerability_manifest_capacity=50000000
[[ "${vex_capacity}" =~ ^[1-9][0-9]*$ ]] ||
  fail "the VEX queue object-size limit must be a finite byte count, not '${vex_capacity}'"
((vex_capacity >= 2 * vex_largest_observed)) ||
  fail "the VEX queue limit ${vex_capacity} leaves less than twice the largest observed record (${vex_largest_observed} bytes)"
((vex_capacity == vulnerability_manifest_capacity)) ||
  fail "the VEX queue limit must equal the ${vulnerability_manifest_capacity}-byte ceiling of the vulnerability manifests it is derived from, not ${vex_capacity}"

coroot_node_agent_image="$(yq -er '.spec.nodeAgent.image.name' "${coroot}")" ||
  fail 'the Coroot node-agent image pin is missing'
readonly coroot_node_agent_image
[[ "${coroot_node_agent_image}" == 'ghcr.io/devantler-tech/platform-coroot-node-agent:v1.38.1-alerts.1-96d1430793015a59161241edef3707cca2bdfbab@sha256:914dcffceed9178446b43207c6137e4590b94c83228dd9c106bb54b8a6479509' ]] ||
  fail 'the Coroot node-agent must use the exact signed alert-remediation build'

coroot_provider="$(yq -er '.spec.nodeAgent.env[] | select(.name == "PROVIDER") | .value' "${coroot}")" ||
  fail 'the Coroot node-agent provider is missing'
readonly coroot_provider
[[ "${coroot_provider}" == 'Hetzner' ]] ||
  fail 'the Coroot node-agent must skip non-Hetzner cloud metadata discovery'

snapshot_success_history="$(yq -er '.spec.successfulJobsHistoryLimit' "${vault_snapshot}")" ||
  fail 'the OpenBao snapshot successful Job history limit is missing'
readonly snapshot_success_history
[[ "${snapshot_success_history}" == '1' ]] ||
  fail 'the OpenBao snapshot CronJob must retain only its latest successful Job object'

resolver_policy_count="$(
  yq ea -N -r '
    [select(
      .kind == "ClusterPolicy" and
      .metadata.name == "set-observability-dns-ndots" and
      (.spec.rules | length) == 2 and
      ([.spec.rules[] |
        select(
          (.match.any[0].resources.kinds | length) == 1 and
          .match.any[0].resources.kinds[0] == "Pod" and
          (.match.any[0].resources.operations | length) == 1 and
          .match.any[0].resources.operations[0] == "CREATE" and
          (.match.any[0].resources.namespaces | length) == 1 and
          .match.any[0].resources.namespaces[0] == "observability" and
          (.mutate.patchStrategicMerge.spec.dnsConfig.options | length) == 1 and
          .mutate.patchStrategicMerge.spec.dnsConfig.options[0].name == "ndots"
        )] | length) == 2 and
      .spec.rules[0].mutate.patchStrategicMerge.spec.dnsConfig.options[0].value == "3" and
      .spec.rules[1].mutate.patchStrategicMerge.spec.dnsConfig.options[0].value == "1" and
      .spec.rules[0].match.any[0].resources.selector.matchLabels."app.kubernetes.io/part-of" == "coroot" and
      .spec.rules[0].match.any[0].resources.selector.matchLabels."app.kubernetes.io/managed-by" == "coroot-operator" and
      (.spec.rules[0].match.any[0].resources.selector.matchLabels | length) == 2 and
      .spec.rules[1].match.any[0].resources.selector.matchLabels."cnpg.io/cluster" == "coroot-db" and
      (.spec.rules[1].match.any[0].resources.selector.matchLabels | length) == 1
    )] | length
  ' - <<<"${policies}"
)"
readonly resolver_policy_count
[[ "${resolver_policy_count}" == '1' ]] ||
  fail 'the resolver policy must scope ndots:3 to Coroot and preserve ndots:1 for CNPG on creation'

apply_resolver_policy() {
  local labels="$1"
  printf '%s\n' \
    'apiVersion: v1' \
    'kind: Pod' \
    'metadata:' \
    '  name: resolver-contract' \
    '  namespace: observability' \
    '  labels:' \
    "${labels}" \
    'spec:' \
    '  containers:' \
    '    - name: test' \
    '      image: registry.k8s.io/pause:3.10' |
    kyverno apply \
      "${policy_dir}/best-practices/set-observability-dns-ndots.yaml" \
      --resource - \
      --remove-color 2>/dev/null
}

coroot_mutation="$(apply_resolver_policy $'    app.kubernetes.io/part-of: coroot\n    app.kubernetes.io/managed-by: coroot-operator')" ||
  fail 'the Coroot resolver mutation could not be evaluated'
readonly coroot_mutation
[[ "${coroot_mutation}" == *'dnsConfig:'* && "${coroot_mutation}" == *'value: "3"'* ]] ||
  fail 'the Coroot selector must produce an effective ndots:3 Pod mutation'

database_mutation="$(apply_resolver_policy '    cnpg.io/cluster: coroot-db')" ||
  fail 'the Coroot database resolver mutation could not be evaluated'
readonly database_mutation
[[ "${database_mutation}" == *'dnsConfig:'* && "${database_mutation}" == *'value: "1"'* ]] ||
  fail 'the Coroot database selector must produce an effective ndots:1 Pod mutation'

unrelated_mutation="$(apply_resolver_policy '    app.kubernetes.io/part-of: coroot')" ||
  fail 'the unrelated Pod resolver case could not be evaluated'
readonly unrelated_mutation
[[ "${unrelated_mutation}" != *'dnsConfig:'* && "${unrelated_mutation}" == *'pass: 0'* ]] ||
  fail 'the resolver mutation must not change unrelated observability Pods'

authored_options_mutation="$(
  printf '%s\n' \
    'apiVersion: v1' \
    'kind: Pod' \
    'metadata:' \
    '  name: resolver-authored-options' \
    '  namespace: observability' \
    '  labels:' \
    '    app.kubernetes.io/part-of: coroot' \
    '    app.kubernetes.io/managed-by: coroot-operator' \
    'spec:' \
    '  dnsConfig:' \
    '    options:' \
    '      - name: single-request-reopen' \
    '  containers:' \
    '    - name: test' \
    '      image: registry.k8s.io/pause:3.10' |
    kyverno apply \
      "${policy_dir}/best-practices/set-observability-dns-ndots.yaml" \
      --resource - \
      --remove-color 2>/dev/null
)" || fail 'the authored resolver-options case could not be evaluated'
readonly authored_options_mutation
[[ "${authored_options_mutation}" == *'single-request-reopen'* &&
  "${authored_options_mutation}" != *'name: ndots'* &&
  "${authored_options_mutation}" == *'pass: 0'* ]] ||
  fail 'the resolver mutation must preserve an explicitly authored DNS options list'

postgres_host="$(yq -er '.spec.postgres.host' "${coroot_patch}")" ||
  fail 'the Coroot PostgreSQL host is missing'
readonly postgres_host
[[ "${postgres_host}" == 'coroot-db-rw' ]] ||
  fail 'Coroot must use the same-namespace PostgreSQL service name without search-path amplification'

rollout_annotation='platform.devantler.tech/dns-policy-rollout'
readonly rollout_annotation
rollout_token="$(yq -er ".spec.podAnnotations.\"${rollout_annotation}\"" "${coroot}")" ||
  fail 'the Coroot server DNS-policy rollout token is missing'
readonly rollout_token
[[ "${rollout_token}" == '2026-09-30-ndots-3' ]] ||
  fail 'the Coroot server must roll after the ndots:3 policy is Ready'

for component_path in \
  nodeAgent \
  prometheus \
  clickhouse \
  clickhouse.keeper; do
  component_token="$(
    yq -er ".spec.${component_path}.podAnnotations.\"${rollout_annotation}\"" "${coroot}"
  )" || fail "the ${component_path} DNS-policy rollout token is missing"
  [[ "${component_token}" == "${rollout_token}" ]] ||
    fail "the ${component_path} DNS-policy rollout token must match the server token"
done

cluster_agent_rollout_token="$(
  yq -er ".spec.clusterAgent.podAnnotations.\"${rollout_annotation}\"" "${coroot}"
)" || fail 'the clusterAgent DNS-policy rollout token is missing'
readonly cluster_agent_rollout_token
[[ "${cluster_agent_rollout_token}" == "${rollout_token}" ]] ||
  fail 'the clusterAgent must use the same post-policy rollout token as the server'

database_rollout_token="$(
  yq -er ".spec.inheritedMetadata.annotations.\"${rollout_annotation}\"" "${coroot_db}"
)" || fail 'the Coroot database DNS-policy rollout token is missing'
readonly database_rollout_token
[[ "${database_rollout_token}" == '2026-09-15-ndots-1' ]] ||
  fail 'the Coroot database must retain its existing ndots:1 rollout token'

database_restart_request="$(
  yq -er '.metadata.annotations."kubectl.kubernetes.io/restartedAt"' "${coroot_db}"
)" || fail 'the Coroot database declarative restart request is missing'
readonly database_restart_request

# A later supported rollout must preserve the DNS-policy restart requirement.
# Round-trip the timestamp so normalized invalid dates cannot pass the floor.
valid_database_restart_request() {
  jq -en --arg request "$1" '
    ($request | fromdateiso8601) as $requested_at |
    ($requested_at | todateiso8601) == $request and
    $requested_at >= ("2026-09-14T22:48:00Z" | fromdateiso8601)
  ' >/dev/null
}

for request in '2026-09-14T22:48:00Z' '2026-10-10T23:35:00Z' '2028-02-29T00:00:00Z'; do
  valid_database_restart_request "${request}" ||
    fail 'the restart guard must accept valid post-policy requests'
done
for request in '2026-09-14T22:47:59Z' '2027-02-30T00:00:00Z' '2026-10-32T00:00:00Z' \
  '2026-10-10T23:35:00' 'later' ''; do
  if valid_database_restart_request "${request}" 2>/dev/null; then
    fail 'the restart guard must reject malformed and pre-policy requests'
  fi
done

valid_database_restart_request "${database_restart_request}" ||
  fail 'the Coroot database must request a valid restart at or after the reviewed post-policy rollout'

printf 'Coroot alert remediation contract is valid.\n'
