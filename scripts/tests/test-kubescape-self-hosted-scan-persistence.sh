#!/usr/bin/env bash

set -euo pipefail

root_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
# shellcheck source=/dev/null
source "${root_dir}/scripts/tests/lib/helm-pull.shlib"
readonly root_dir
readonly helm_release="${root_dir}/k8s/bases/infrastructure/controllers/kubescape/helm-release.yaml"
readonly network_policy="${root_dir}/k8s/bases/infrastructure/controllers/kubescape/cilium-network-policy.yaml"

fail() {
  printf 'FAIL: %s\n' "$1" >&2
  exit 1
}

command -v yq >/dev/null 2>&1 || fail 'yq v4 is required to inspect the Kubescape HelmRelease'
command -v helm >/dev/null 2>&1 || fail 'helm is required to render the pinned Kubescape chart'
command -v jq >/dev/null 2>&1 || fail 'jq is required to read the rendered scanner configuration'
command -v kubectl >/dev/null 2>&1 || fail 'kubectl is required to exercise the Flux Helm post-renderer'

# Compare decimal strings because Bash arithmetic can overflow on a version
# component. Canonical decimal components compare by length, then lexically.
component_lt() {
  local left="$1" right="$2"
  if [[ ${#left} -ne ${#right} ]]; then
    [[ ${#left} -lt ${#right} ]]
    return
  fi
  [[ "${left}" < "${right}" ]]
}

scanner_predates() {
  local want_major="$1" want_minor="$2" want_patch="$3"
  if [[ "${major}" != "${want_major}" ]]; then
    component_lt "${major}" "${want_major}"
    return
  fi
  if [[ "${minor}" != "${want_minor}" ]]; then
    component_lt "${minor}" "${want_minor}"
    return
  fi
  component_lt "${patch}" "${want_patch}"
}

# kubevuln v0.3.159 swallows an exhausted conflict retry while updating a
# VulnerabilityManifestSummary: it logs the original AlreadyExists result and
# returns success. kubescape/kubevuln#745 fixed both error reporting and
# propagation, first released in v0.3.404. The HelmRelease pins the audited,
# signed digest of the chart's own default release (#5553). Verify the rendered
# images below so neither a later chart nor a dropped override can regress
# silently.
readonly kubevuln_tag='v0.3.615@sha256:97c9d75060586255ceb3bb447cdf72199a884c87490f5eb1cfb634e4e38232da'

keep_local="$(yq -er '
  .spec.values.kubescapeScheduler.requestBody.commands[] |
  select(.CommandName == "kubescapeScan") |
  .args.scanV1.keepLocal |
  select(tag == "!!bool")
' "${helm_release}")" || fail 'the scheduled Kubescape scan has no explicit keepLocal setting'
readonly keep_local
[[ "${keep_local}" == "true" ]] ||
  fail 'the scheduled Kubescape scan must remain local-only in this self-hosted deployment'

offline="$(yq -er '.spec.values.capabilities.kubescapeOffline' "${helm_release}")" ||
  fail 'capabilities.kubescapeOffline is missing'
readonly offline
[[ "${offline}" == "disable" ]] ||
  fail 'Kubescape offline mode must stay disabled so the scanner can fetch policy artifacts'

# The scanner's API-server persistence handler stores detailed
# WorkloadConfigurationScan objects only when clusterData.continuousPostureScan
# is true. Chart 1.41.0 derives that flag from this capability.
continuous_scan="$(yq -er '.spec.values.capabilities.continuousScan' "${helm_release}")" ||
  fail 'capabilities.continuousScan is missing'
readonly continuous_scan
[[ "${continuous_scan}" == "enable" ]] ||
  fail 'continuousScan must be enabled so scheduled scans persist detailed posture results'

# Enabling the capability also starts the operator's event-driven scanner. Keep
# its resource set empty: the pinned operator turns an empty match list into an
# empty watch pool, preserving scheduled persistence without scan-on-change
# traffic that omits keepLocal.
continuous_match_count="$(yq -er '
  .spec.values.continuousScanning.matchingRules.match |
  select(tag == "!!seq") |
  length
' "${helm_release}")" || fail 'continuous-scanning matchingRules.match must be an explicit list'
readonly continuous_match_count
[[ "${continuous_match_count}" == "0" ]] ||
  fail 'continuous-scanning matchingRules.match must stay empty in this self-hosted deployment'

continuous_namespace_count="$(yq -er '
  .spec.values.continuousScanning.matchingRules.namespaces |
  select(tag == "!!seq") |
  length
' "${helm_release}")" || fail 'continuous-scanning matchingRules.namespaces must be an explicit list'
readonly continuous_namespace_count
[[ "${continuous_namespace_count}" == "0" ]] ||
  fail 'continuous-scanning matchingRules.namespaces must stay empty in this self-hosted deployment'

# Kubescape's posture scan is bursty: the live scanner repeatedly saturated the
# 120m CPU limit produced when VPA preserved the chart default's 600m:250m
# ratio, accumulating more than two seconds of CPU delay per second of wall
# time. Keep VPA in charge of the request while authoring enough burst ratio for
# the scheduled scan to run without sustained throttling.
scanner_cpu_request="$(yq -er '.spec.values.kubescape.resources.requests.cpu' "${helm_release}")" ||
  fail 'the Kubescape scanner CPU request is missing'
readonly scanner_cpu_request
[[ "${scanner_cpu_request}" == "250m" ]] ||
  fail 'the Kubescape scanner CPU request must retain the chart baseline for VPA ratio scaling'

scanner_cpu_limit="$(yq -er '.spec.values.kubescape.resources.limits.cpu' "${helm_release}")" ||
  fail 'the Kubescape scanner CPU limit is missing'
readonly scanner_cpu_limit
[[ "${scanner_cpu_limit}" == "4" ]] ||
  fail 'the Kubescape scanner must retain the reviewed 16:1 CPU burst ratio'

# Vulnerability scans need a separate burst envelope from posture scans. Keep
# the idle request unchanged: VPA preserves this 40:1 ratio, giving kubevuln
# one core at a 25m request instead of squeezing bursts into half a core.
kubevuln_cpu_request="$(yq -er '.spec.values.kubevuln.resources.requests.cpu' "${helm_release}")" ||
  fail 'the kubevuln CPU request is missing'
readonly kubevuln_cpu_request
[[ "${kubevuln_cpu_request}" == "50m" ]] ||
  fail 'kubevuln must preserve its authored idle CPU request for VPA ratio scaling'

kubevuln_cpu_limit="$(yq -er '.spec.values.kubevuln.resources.limits.cpu' "${helm_release}")" ||
  fail 'the kubevuln CPU limit is missing'
readonly kubevuln_cpu_limit
[[ "${kubevuln_cpu_limit}" == "2" ]] ||
  fail 'kubevuln must retain the reviewed 40:1 CPU burst ratio'

# The chart hashes one shared cluster seed for both default schedules, so its
# nominally different posture/vulnerability defaults render to the same cron
# instant. Both scans are high-volume writers to one SQLite-backed storage API;
# keep their authored windows separated so detailed posture writes do not lose
# the single-writer lock to vulnerability results. These value paths and their
# CronJob mapping were verified against immutable chart 1.43.0; fail on a chart
# bump so the new chart must be rendered and this contract deliberately renewed.
# Charts 1.42.0 and 1.43.0 render the same two CronJobs; their schedulers run
# kubescape-ops-tool create-operator-command (kubectl until 1.41.0) to create
# OperatorCommand objects from the same request body (kubescape/helm-charts#964).
chart_version="$(yq -er '
  .spec.chart.spec.version |
  select(tag == "!!str" and length > 0)
' "${helm_release}")" || fail 'the Kubescape chart version must be an exact string'
readonly chart_version
[[ "${chart_version}" == "1.43.0" ]] ||
  fail 'the Kubescape chart changed; revalidate both rendered scheduler CronJobs before updating this guard'

posture_schedule="$(yq -er '
  .spec.values.kubescapeScheduler.scanSchedule |
  select(tag == "!!str" and length > 0)
' "${helm_release}")" || fail 'the Kubescape posture schedule must be explicit'
readonly posture_schedule
[[ "${posture_schedule}" == "12 9 * * *" ]] ||
  fail 'the Kubescape posture scan must stay in its authored daily window'

vulnerability_schedule="$(yq -er '
  .spec.values.kubevulnScheduler.scanSchedule |
  select(tag == "!!str" and length > 0)
' "${helm_release}")" || fail 'the Kubescape vulnerability schedule must be explicit'
readonly vulnerability_schedule
[[ "${vulnerability_schedule}" == "12 1 * * *" ]] ||
  fail 'the Kubescape vulnerability scan must stay separated from posture persistence'

[[ "${posture_schedule}" != "${vulnerability_schedule}" ]] ||
  fail 'posture and vulnerability scans must not contend for storage in the same window'

# Exercise the immutable chart contract rather than trusting value-path names.
# The K8s validation job already fetches Helm sources through KSail; this direct
# render additionally proves that the reviewed chart maps each authored value to
# the intended CronJob. Pin the archive bytes so a republished tag fails closed.
readonly chart_repository='https://kubescape.github.io/helm-charts/'
readonly chart_archive_sha256='2cf108f7ebcf71b1ec47942762314ad396123876ff358d977e61371f7fcfba23'
chart_dir="$(mktemp -d "${TMPDIR:-/tmp}/kubescape-chart.XXXXXX")" ||
  fail 'could not create a temporary directory for the Kubescape chart'
readonly chart_dir
cleanup() {
  rm -rf -- "${chart_dir}"
}
trap cleanup EXIT

helm_pull kubescape-operator \
  --repo "${chart_repository}" \
  --version "${chart_version}" \
  --destination "${chart_dir}" >/dev/null || fail 'could not fetch the pinned Kubescape chart'
readonly chart_archive="${chart_dir}/kubescape-operator-${chart_version}.tgz"

if command -v sha256sum >/dev/null 2>&1; then
  chart_archive_actual_sha256="$(sha256sum "${chart_archive}" | cut -d ' ' -f 1)"
else
  chart_archive_actual_sha256="$(shasum -a 256 "${chart_archive}" | cut -d ' ' -f 1)"
fi
readonly chart_archive_actual_sha256
[[ "${chart_archive_actual_sha256}" == "${chart_archive_sha256}" ]] ||
  fail 'the pinned Kubescape chart archive checksum changed'

readonly chart_values="${chart_dir}/values.yaml"
readonly rendered_chart="${chart_dir}/rendered.yaml"
yq '.spec.values' "${helm_release}" >"${chart_values}"
helm template kubescape "${chart_archive}" \
  --namespace kubescape \
  --values "${chart_values}" >"${rendered_chart}" || fail 'the pinned Kubescape chart did not render'

rendered_scanner_cpu_request="$(yq ea -er '
  select(.kind == "Deployment" and .metadata.name == "kubescape") |
  .spec.template.spec.containers[] |
  select(.name == "kubescape") |
  .resources.requests.cpu
' "${rendered_chart}")" || fail 'the rendered Kubescape scanner CPU request is missing'
readonly rendered_scanner_cpu_request
[[ "${rendered_scanner_cpu_request}" == "250m" ]] ||
  fail 'the rendered Kubescape scanner does not retain the authored CPU request'

rendered_scanner_cpu_limit="$(yq ea -er '
  select(.kind == "Deployment" and .metadata.name == "kubescape") |
  .spec.template.spec.containers[] |
  select(.name == "kubescape") |
  .resources.limits.cpu
' "${rendered_chart}")" || fail 'the rendered Kubescape scanner CPU limit is missing'
readonly rendered_scanner_cpu_limit
[[ "${rendered_scanner_cpu_limit}" == "4" ]] ||
  fail 'the rendered Kubescape scanner does not retain the reviewed CPU burst ceiling'

rendered_kubevuln_cpu_request="$(yq ea -er '
  select(.kind == "Deployment" and .metadata.name == "kubevuln") |
  .spec.template.spec.containers[] |
  select(.name == "kubevuln") |
  .resources.requests.cpu
' "${rendered_chart}")" || fail 'the rendered kubevuln CPU request is missing'
readonly rendered_kubevuln_cpu_request
[[ "${rendered_kubevuln_cpu_request}" == "${kubevuln_cpu_request}" ]] ||
  fail 'the rendered kubevuln Deployment does not preserve its authored idle CPU request'

rendered_kubevuln_cpu_limit="$(yq ea -er '
  select(.kind == "Deployment" and .metadata.name == "kubevuln") |
  .spec.template.spec.containers[] |
  select(.name == "kubevuln") |
  .resources.limits.cpu
' "${rendered_chart}")" || fail 'the rendered kubevuln CPU limit is missing'
readonly rendered_kubevuln_cpu_limit
[[ "${rendered_kubevuln_cpu_limit}" == "${kubevuln_cpu_limit}" ]] ||
  fail 'the rendered kubevuln Deployment does not retain the reviewed CPU burst ceiling'

# Chart 1.40.4 removed the node-agent's existing read-only profile rule while
# node-agent still lists ApplicationProfiles during its storage readiness gate.
# Exercise the platform post-renderer against a synthetic copy with that rule
# removed so a future chart refactor cannot silently reintroduce the startup
# failure observed during the 1.40.4 production rollout.
readonly regressed_chart="${chart_dir}/rendered-without-node-agent-profile-read.yaml"
yq ea '
  (select(.kind == "ClusterRole" and .metadata.name == "node-agent").rules) |=
    map(select(
      (.apiGroups[0] // "") != "spdx.softwarecomposition.kubescape.io" or
      ((.resources // []) | sort | join(",")) != "applicationprofiles,networkneighborhoods"
    ))
' "${rendered_chart}" >"${regressed_chart}" || fail 'could not construct the chart RBAC regression fixture'

readonly postrenderer_kustomization="${chart_dir}/kustomization.yaml"
HELM_RELEASE="${helm_release}" yq -n '
  .apiVersion = "kustomize.config.k8s.io/v1beta1" |
  .kind = "Kustomization" |
  .resources = ["rendered-without-node-agent-profile-read.yaml"] |
  .patches = (load(strenv(HELM_RELEASE)).spec.postRenderers[0].kustomize.patches // [])
' >"${postrenderer_kustomization}" || fail 'could not construct the Flux post-renderer fixture'

readonly postrendered_chart="${chart_dir}/postrendered.yaml"
kubectl kustomize "${chart_dir}" >"${postrendered_chart}" || fail 'the Flux Helm post-renderer did not apply'

scanner_image="$(yq ea -er '
  select(.kind == "Deployment" and .metadata.name == "kubescape") |
  .spec.template.spec |
  select(.serviceAccountName == "kubescape") |
  .containers[] | select(.name == "kubescape") | .image
' "${postrendered_chart}")" || fail 'the rendered scanner image or ServiceAccount is missing'
[[ "${scanner_image}" =~ ^[^[:space:]@]+:(v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*))$ ]] ||
  fail "rendered Kubescape image ${scanner_image} does not have an exact vMAJOR.MINOR.PATCH tag"
readonly scanner_tag="${BASH_REMATCH[1]}"
readonly major="${BASH_REMATCH[2]}" minor="${BASH_REMATCH[3]}" patch="${BASH_REMATCH[4]}"

# v4.0.16 clears stale exception summaries (kubescape#4044) and includes
# the earlier fixes for local persistence, the CEL bundle and concurrent CEL lookups.
if scanner_predates 4 0 16; then
  fail "rendered Kubescape scanner ${scanner_tag} predates v4.0.16"
fi

scanner_role="$(yq ea -er '
  select(.kind == "ClusterRoleBinding" and .metadata.name == "kubescape") |
  select(.roleRef.kind == "ClusterRole" and .roleRef.apiGroup == "rbac.authorization.k8s.io") |
  select([.subjects[] | select(.kind == "ServiceAccount" and .name == "kubescape" and .namespace == "kubescape")] | length > 0) |
  .roleRef.name | select(tag == "!!str" and length > 0)
' "${postrendered_chart}")" || fail 'the rendered scanner exception-reader binding is missing'
exception_rule_count="$(SCANNER_ROLE="${scanner_role}" yq ea -er '
  select(.kind == "ClusterRole" and .metadata.name == strenv(SCANNER_ROLE)) |
  [.rules[] | select(
    (.apiGroups | join(",")) == "kubescape.io" and
    (.resources | sort | join(",")) == "clustersecurityexceptions,securityexceptions" and
    (.verbs | sort | join(",")) == "get,list,watch"
  )] | length
' "${postrendered_chart}")" || fail 'the rendered scanner exception-reader role is missing'
[[ "${exception_rule_count}" == "1" ]] ||
  fail 'the rendered scanner role must grant read access to both exception resources'

node_agent_profile_reader_count="$(yq ea -er '
  select(.kind == "ClusterRole" and .metadata.name == "node-agent") |
  [.rules[] | select(
    .apiGroups[0] == "spdx.softwarecomposition.kubescape.io" and
    (.apiGroups | length) == 1 and
    (.resources | sort | join(",")) == "applicationprofiles,networkneighborhoods" and
    (.verbs | sort | join(",")) == "get,list,watch"
  )] | length
' "${postrendered_chart}")" || fail 'the post-rendered node-agent ClusterRole is missing'
readonly node_agent_profile_reader_count
[[ "${node_agent_profile_reader_count}" == "1" ]] ||
  fail 'the Helm post-renderer must restore exactly the node-agent profile read rule removed by chart 1.40.4'

# Chart 1.42.0 runs both schedulers with a mounted token for the scanner's and
# kubevuln's ServiceAccounts, whose ClusterRoles reach far beyond creating one
# OperatorCommand. Require the post-renderer to move both onto the dedicated
# kubescape-scheduler identity and a digest-pinned scheduler image.
for scheduler in kubescape-scheduler kubevuln-scheduler; do
  scheduler_identity="$(SCHEDULER="${scheduler}" yq ea -er '
    select(.kind == "CronJob" and .metadata.name == strenv(SCHEDULER)) |
    .spec.jobTemplate.spec.template.spec |
    .serviceAccountName + " " + .containers[0].image
  ' "${postrendered_chart}")" || fail "the post-rendered ${scheduler} CronJob is missing"
  [[ "${scheduler_identity}" == 'kubescape-scheduler quay.io/kubescape/kubescape-ops-tool:0.2.0-r1@sha256:2f1d8c9a76f05049f73ebefa292d4b65ce3ef3811317c4cc023b4df792a592e4' ]] ||
    fail "the ${scheduler} CronJob must run as kubescape-scheduler with the digest-pinned scheduler image (got: ${scheduler_identity})"
done

readonly scheduler_role="${root_dir}/k8s/bases/infrastructure/controllers/kubescape/role-scheduler.yaml"
scheduler_rules="$(yq -er -o=json -I=0 '
  [.rules[] | {
    "groups": (.apiGroups | sort | join(",")),
    "resources": (.resources | sort | join(",")),
    "verbs": (.verbs | sort | join(","))
  }] | sort_by(.groups)
' "${scheduler_role}")" || fail 'the kubescape-scheduler Role is missing'
readonly scheduler_rules
[[ "${scheduler_rules}" == '[{"groups":"batch","resources":"jobs","verbs":"get"},{"groups":"kubescape.io","resources":"operatorcommands","verbs":"create"}]' ]] ||
  fail "the kubescape-scheduler Role must grant only operatorcommands create and jobs get (got: ${scheduler_rules})"

# Chart 1.41.0 fixes GOMEMLIMIT at a fraction of the authored memory limit. The
# VPA resizes limits below that, so keep the three Go servers that followed
# their real limit in 1.40.5 on resourceFieldRef.
for workload in kubescape:kubescape operator:operator storage:apiserver; do
  deployment="${workload%%:*}"
  container="${workload#*:}"
  gomemlimit_source="$(DEPLOYMENT="${deployment}" CONTAINER="${container}" yq ea -er '
    select(.kind == "Deployment" and .metadata.name == strenv(DEPLOYMENT)) |
    .spec.template.spec.containers[] | select(.name == strenv(CONTAINER)) |
    [.env[] | select(.name == "GOMEMLIMIT")] |
    select(length == 1) | .[0] |
    ((.value // "") + "|" + (.valueFrom.resourceFieldRef.resource // ""))
  ' "${postrendered_chart}")" || fail "the post-rendered ${deployment} GOMEMLIMIT is missing or duplicated"
  [[ "${gomemlimit_source}" == '|limits.memory' ]] ||
    fail "${deployment} GOMEMLIMIT must follow the container's memory limit (got: ${gomemlimit_source})"
done

rendered_posture_schedule="$(yq ea -er '
  select(.kind == "CronJob" and .metadata.name == "kubescape-scheduler") |
  .spec.schedule |
  select(tag == "!!str")
' "${rendered_chart}")" || fail 'the rendered posture CronJob schedule is missing'
readonly rendered_posture_schedule
[[ "${rendered_posture_schedule}" == "${posture_schedule}" ]] ||
  fail 'the rendered posture CronJob does not use the authored schedule'

rendered_vulnerability_schedule="$(yq ea -er '
  select(.kind == "CronJob" and .metadata.name == "kubevuln-scheduler") |
  .spec.schedule |
  select(tag == "!!str")
' "${rendered_chart}")" || fail 'the rendered vulnerability CronJob schedule is missing'
readonly rendered_vulnerability_schedule
[[ "${rendered_vulnerability_schedule}" == "${vulnerability_schedule}" ]] ||
  fail 'the rendered vulnerability CronJob does not use the authored schedule'

[[ "${rendered_posture_schedule}" != "${rendered_vulnerability_schedule}" ]] ||
  fail 'the rendered posture and vulnerability CronJobs must use separate windows'

storage_repository="$(yq -er '
  .spec.values.storage.image.repository |
  select(tag == "!!str" and length > 0)
' "${helm_release}")" || fail 'the authored Kubescape storage image repository is missing'
readonly storage_repository
storage_tag="$(yq -er '
  .spec.values.storage.image.tag |
  select(tag == "!!str" and length > 0)
' "${helm_release}")" || fail 'the authored Kubescape storage image tag is missing'
readonly storage_tag
rendered_storage_image="$(yq ea -er '
  select(.kind == "Deployment" and .metadata.name == "storage") |
  .spec.template.spec.containers[] |
  select(.name == "apiserver") |
  .image |
  select(tag == "!!str")
' "${rendered_chart}")" || fail 'the rendered Kubescape storage image is missing'
readonly rendered_storage_image
[[ "${rendered_storage_image}" == "${storage_repository}:${storage_tag}" ]] ||
  fail 'the rendered Kubescape storage Deployment does not use the signed compatibility digest'

rendered_kubevuln_image="$(yq ea -er '
  select(.kind == "Deployment" and .metadata.name == "kubevuln") |
  .spec.template.spec.containers[] |
  select(.name == "kubevuln") |
  .image |
  select(tag == "!!str")
' "${rendered_chart}")" || fail 'the rendered kubevuln image is missing'
readonly rendered_kubevuln_image
[[ "${rendered_kubevuln_image}" == "quay.io/kubescape/kubevuln:${kubevuln_tag}" ]] ||
  fail 'the rendered kubevuln Deployment does not use the conflict-safe image'

# One program lists the packages in an image. If the node agent did it too, the
# two would replace each other's lists (#6947).
node_agent_lists="$(yq -er '
  select(.kind == "ConfigMap" and .metadata.name == "node-agent") |
  .data["config.json"] | from_json | .sbomGenerationEnabled | tostring
' "${rendered_chart}")" || fail 'the rendered node-agent configuration has no package-list setting'
[[ "${node_agent_lists}" == 'false' ]] ||
  fail 'the node agent must leave package lists to kubevuln'
kubevuln_defers="$(yq -er '
  select(.kind == "ConfigMap" and .metadata.name == "ks-cloud-config") |
  .data.clusterData | from_json | has("nodeSbomGeneration") | tostring
' "${rendered_chart}")" || fail 'the rendered cluster configuration is missing'
[[ "${kubevuln_defers}" == 'false' ]] || fail 'kubevuln must keep listing packages itself'

# A digest pin does not move with the chart, so both must name the same release
# (#5553).
chart_kubevuln_tag="$(helm show values "${chart_archive}" | yq -er '.kubevuln.image.tag | select(tag == "!!str")')" ||
  fail 'the default kubevuln release of the chart is missing'
readonly chart_kubevuln_tag
[[ "${kubevuln_tag%%@*}" == "${chart_kubevuln_tag}" ]] ||
  fail "the pinned kubevuln ${kubevuln_tag%%@*} is not the chart's default ${chart_kubevuln_tag}: verify and audit that release, then move the pin"

# From v0.3.615 kubevuln by default leaves out matches that kernel-header packages
# get through the kernel source package, and matches fewer packages by name in
# Red Hat-family images. Both settings have to reach the mounted configuration.
scanner_config="$(yq ea -er '
  select(.kind == "ConfigMap" and .metadata.name == "ks-cloud-config") |
  .data.clusterData | select(tag == "!!str")
' "${rendered_chart}")" || fail 'the rendered scanner configuration is missing'
readonly scanner_config
jq -e '.matchUpstreamKernelHeaders == true' <<<"${scanner_config}" >/dev/null ||
  fail 'the rendered scanner configuration does not keep kernel-header findings'
jq -e '.cveMatchingMode == "adaptive" and
  .trustedVendors == ["echo", "chainguard", "wolfi", "minimos"]' <<<"${scanner_config}" >/dev/null ||
  fail 'the rendered scanner configuration does not keep name matching for Red Hat-family images'

# Registry blob pulls can redirect from their API hosts to separate CDN hosts.
# If a redirect host is blocked, kubevuln retries timeouts for hours and keeps
# the SQLite storage backend contended while posture results try to persist.
assert_https_fqdn() {
  local fqdn="$1"
  local description="$2"
  local matches
  local https_rules

  matches="$(REQUIRED_FQDN="${fqdn}" yq -er '
    [.spec.egress[].toFQDNs[]? |
      select(.matchName == strenv(REQUIRED_FQDN))] |
    length
  ' "${network_policy}")" || fail "could not inspect ${description} in the Kubescape egress policy"
  [[ "${matches}" == "1" ]] ||
    fail "Kubescape egress must allow ${description} exactly once"

  https_rules="$(REQUIRED_FQDN="${fqdn}" yq -er '
    [.spec.egress[] |
      select(
        (.toFQDNs // []) |
        map(.matchName) |
        contains([strenv(REQUIRED_FQDN)])
      ) |
      select(
        (.toPorts | length) == 1 and
        (.toPorts[0].ports | length) == 1 and
        .toPorts[0].ports[0].port == "443" and
        .toPorts[0].ports[0].protocol == "TCP"
      )] |
    length
  ' "${network_policy}")" || fail "could not inspect ${description} port restriction"
  [[ "${https_rules}" == "1" ]] ||
    fail "Kubescape ${description} egress must be restricted to TCP port 443"
}

assert_https_fqdn 'production.cloudfront.docker.com' 'Docker Hub CloudFront blob redirect host'
assert_https_fqdn 'cdn.registry.k8s.io' 'Kubernetes registry CDN redirect host'

printf 'Kubescape self-hosted scan persistence contract is valid (%s).\n' "${scanner_tag}"
