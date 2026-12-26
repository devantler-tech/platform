#!/usr/bin/env bash
# The storage priority policies write both the class name and its
# integer value onto a Pod. The Priority admission plugin refuses a Pod whose
# spec.priority differs from its class's value, so if these two files drift
# apart every Pod that mounts an hcloud volume is rejected at creation.
# This check fails CI before that can ship (platform#4031).
set -euo pipefail

script_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
repo_root="$(cd "${script_dir}/../.." && pwd)"
class_file="${repo_root}/k8s/bases/bootstrap/priority-classes/hcloud-volume-workload.yaml"
policy_dir="${repo_root}/k8s/providers/hetzner/infrastructure/cluster-policies"

class_name="$(yq -e 'select(.kind == "PriorityClass") | .metadata.name' "${class_file}")"
class_value="$(yq -e 'select(.kind == "PriorityClass") | .value' "${class_file}")"

# Every value a patch writes, as "<field>=<value>". The database policy must use
# the same class and value: a lower tier remains a victim.
policies=("${policy_dir}/prioritise-hcloud-volume-pods.yaml" "${policy_dir}/prioritise-database-pods.yaml")
patches="$(yq '.spec.mutations[].jsonPatch.expression' "${policies[@]}" |
  grep -oE 'path: "/spec/priority(ClassName)?", value: [^}]+\}' |
  sed -E 's#^path: "/spec/([A-Za-z]+)", value: "?([^"}]+)"?\}$#\1=\2#' | sort)"
expected="$(printf 'priority=%s\npriority=%s\npriorityClassName=%s\npriorityClassName=%s' \
  "${class_value}" "${class_value}" "${class_name}" "${class_name}")"
if [[ "${patches}" != "${expected}" ]]; then
  echo "FAIL: both storage priority policies must set PriorityClass ${class_name}=${class_value} exactly once, got:" >&2
  echo "${patches}" >&2
  exit 1
fi

# Priority is immutable on a running Pod, so an update must never be patched.
# kyverno test reports nothing for an operation a policy does not match.
operations="$(yq -N -o=json -I=0 '[.spec.matchConstraints.resourceRules[] | .operations + .resources]' "${policies[@]}" | sort -u)"
if [[ "${operations}" != '[["CREATE","pods"]]' ]]; then
  echo "FAIL: the storage priority policies must match Pod creation only, got ${operations}" >&2
  exit 1
fi

echo "OK: both policies set ${class_name} with priority ${class_value}, on creation only"

# Admission only handles new Pods. Existing databases need their owning Cluster
# declaration to request the tier so CNPG can roll immutable Pod priority.
databases=''
tenant_patches=''
for layer in apps infrastructure; do
  rendered="$(kubectl kustomize "${repo_root}/k8s/providers/hetzner/${layer}")"
  databases+="$(yq ea -o=json -I=0 'select(.apiVersion == "postgresql.cnpg.io/v1" and .kind == "Cluster")' <<<"${rendered}")"$'\n'
  if [[ "${layer}" == apps ]]; then
    tenant_patches="$(yq ea -e 'select(.apiVersion == "kustomize.toolkit.fluxcd.io/v1" and .kind == "Kustomization" and .metadata.namespace == "wedding-app" and .metadata.name == "wedding-app") | .spec.patches' <<<"${rendered}")"
  fi
done
# The parent render contains only the tenant's Flux wiring, not its database.
# Exercise the delivered patch list as Flux does against an unprioritised tenant
# Cluster; checking the patch source text alone would miss an unwired override.
fixture_dir="$(mktemp -d)"
trap 'rm -r -- "${fixture_dir}"' EXIT
# The source is not named cluster.yaml: MegaLinter's v8r matches that file name to the
# unrelated RKE cluster schema. The copy keeps the name the kustomization lists.
cp "${script_dir}/fixtures/wedding-database-priority/cnpg-cluster.yaml" "${fixture_dir}/cluster.yaml"
printf '%s\n' "${tenant_patches}" >"${fixture_dir}/patches.yaml"
PRIORITY_PATCHES="${fixture_dir}/patches.yaml" yq -n '.apiVersion = "kustomize.config.k8s.io/v1beta1" | .kind = "Kustomization" |
  .resources = ["cluster.yaml"] | .patches = load(strenv(PRIORITY_PATCHES))' \
  >"${fixture_dir}/kustomization.yaml"
tenant_render="$(kubectl kustomize "${fixture_dir}")"
tenant_database="$(yq ea -o=json -I=0 'select(.apiVersion == "postgresql.cnpg.io/v1" and .kind == "Cluster" and .metadata.name == "wedding-db" and .metadata.namespace == "wedding-app")' <<<"${tenant_render}")"
if [[ "$(jq -s 'length' <<<"${tenant_database}")" -ne 1 ]]; then
  echo 'FAIL: tenant delivery must cover exactly one Wedding database' >&2
  exit 1
fi
databases+="${tenant_database}"$'\n'
database_count="$(jq -s 'length' <<<"${databases}")"
if [[ "${database_count}" -le 1 ]]; then
  echo 'FAIL: no platform CNPG Cluster was checked alongside the tenant database' >&2
  exit 1
fi
missing="$(jq -sr --arg n "${class_name}" '.[] | select(.spec.priorityClassName != $n) | .metadata.name' <<<"${databases}")"
if [[ -n "${missing}" ]]; then
  echo "FAIL: production databases do not declare ${class_name}: ${missing}" >&2
  exit 1
fi
# CNPG 1.30.1 compares container environments, but ignores priorityClassName.
# A stable environment marker makes old Pods differ from the desired template,
# including Pods created after a fixed timestamp but before this deployment.
missing_rollout="$(jq -sr --arg n "${class_name}" '.[] | select(
  ([.spec.env[]? | select(.name == "PLATFORM_DATABASE_PRIORITY_CLASS" and .value == $n)] | length) != 1
) | .metadata.name' <<<"${databases}")"
if [[ -n "${missing_rollout}" ]]; then
  echo "FAIL: production databases lack a priority-bound template rollout: ${missing_rollout}" >&2
  exit 1
fi
echo "OK: ${database_count} production databases declare the storage priority tier"

# A store pinned to the baseline workers needs the tier even when its claim is
# not hcloud (#7922). OpenBao's servers and Fleet's MySQL moved to longhorn-v2,
# so prioritise-hcloud-volume-pods no longer matches them, but their pins still
# keep them off every other node. At priority 0 they can neither preempt the
# stateless Pods that fill the baseline workers nor resist a Pod in the tier:
# on 2026-12-18 a rescheduled Coroot server preempted both. Render each release
# as Flux deploys it (prod values, the real chart, then its own post-render
# patches) and check the StatefulSet that results, so a value the chart ignores
# or a patch that misses its target fails here.
# shellcheck source=/dev/null
source "${script_dir}/lib/helm-pull.shlib"
# shellcheck source=/dev/null
source "${repo_root}/scripts/flux-render.shlib"
kube_version="$(yq -e '.spec.cluster.kubernetesVersion' "${repo_root}/ksail.prod.yaml")"
prod_variables="${repo_root}/k8s/clusters/prod/bootstrap/config-map.yaml"
cluster_name="$(yq -e 'select(.kind == "ConfigMap" and .metadata.name == "variables-cluster") | .data.cluster_name' "${prod_variables}")"
yq -e -o=json 'select(.kind == "ConfigMap" and .metadata.name == "variables-cluster") | .data' "${prod_variables}" |
  jq -er 'to_entries[] | "\(.key)\t\(.value | tostring)"' >"${fixture_dir}/variables.tsv"

# Prints one release's rendered StatefulSet as JSON.
render_store() { # <overlay> <namespace> <release> <statefulset>
  local overlay="$1" namespace="$2" release="$3" statefulset="$4"
  local dir="${fixture_dir}/${release}" source_name url tgz
  mkdir -p "${dir}/chart" "${dir}/post"
  kubectl kustomize "${repo_root}/${overlay}" >"${dir}/overlay.yaml"
  NAME="${release}" NAMESPACE="${namespace}" yq ea \
    'select(.kind == "HelmRelease" and .metadata.name == strenv(NAME) and .metadata.namespace == strenv(NAMESPACE))' \
    "${dir}/overlay.yaml" >"${dir}/release.raw.yaml"
  # Flux substitutes the cluster's variables, and their inline defaults, before Helm reads the values.
  flux_render_substitute "${fixture_dir}/variables.tsv" "${dir}/release.raw.yaml" >"${dir}/release.yaml"
  [[ "$(yq ea '[.] | length' "${dir}/release.yaml")" == 1 ]] || {
    echo "FAIL: ${overlay} must render exactly one HelmRelease ${namespace}/${release}" >&2
    return 1
  }
  source_name="$(yq -e '.spec.chart.spec.sourceRef.name' "${dir}/release.yaml")"
  url="$(NAME="${source_name}" NAMESPACE="${namespace}" yq ea \
    'select(.kind == "HelmRepository" and .metadata.name == strenv(NAME) and .metadata.namespace == strenv(NAMESPACE)) | .spec.url' \
    "${dir}/overlay.yaml")"
  [[ "${url}" == https://* ]] || {
    echo "FAIL: ${overlay} has no https HelmRepository ${namespace}/${source_name}" >&2
    return 1
  }
  helm_pull "$(yq -e '.spec.chart.spec.chart' "${dir}/release.yaml")" --repo "${url}" \
    --version "$(yq -e '.spec.chart.spec.version' "${dir}/release.yaml")" --destination "${dir}/chart" >/dev/null
  tgz="$(find "${dir}/chart" -maxdepth 1 -name '*.tgz' -print)"
  [[ -n "${tgz}" && "${tgz}" != *$'\n'* ]] || {
    echo "FAIL: expected one pulled chart for ${release}" >&2
    return 1
  }
  yq '.spec.values' "${dir}/release.yaml" >"${dir}/values.yaml"
  helm template "${release}" "${tgz}" --namespace "${namespace}" --kube-version "${kube_version}" \
    --values "${dir}/values.yaml" >"${dir}/rendered.yaml"
  NAME="${statefulset}" yq ea 'select(.kind == "StatefulSet" and .metadata.name == strenv(NAME))' \
    "${dir}/rendered.yaml" >"${dir}/post/statefulset.yaml"
  [[ "$(yq ea '[.] | length' "${dir}/post/statefulset.yaml")" == 1 ]] || {
    echo "FAIL: the ${release} chart must render exactly one StatefulSet ${statefulset}" >&2
    return 1
  }
  # The release's post-render patches, applied as the controller applies them.
  # A patch aimed at another object matches nothing here.
  yq '{"apiVersion": "kustomize.config.k8s.io/v1beta1", "kind": "Kustomization",
    "resources": ["statefulset.yaml"],
    "patches": [(.spec.postRenderers // []) | .[] | (.kustomize.patches // []) | .[]]}' \
    "${dir}/release.yaml" >"${dir}/post/kustomization.yaml"
  kubectl kustomize "${dir}/post" | yq -o=json -I=0 '.'
}

# The pin is what makes the tier necessary, so an unpinned render must not pass.
store_is_tiered() { # <pin: selector|hostnames>, the StatefulSet on stdin
  jq -e -s --arg n "${class_name}" --arg pin "$1" --arg cluster "${cluster_name}" '
    (.[0].spec.template.spec // {}) as $pod |
    length == 1 and .[0].kind == "StatefulSet" and
    $pod.priorityClassName == $n and
    ($pod.preemptionPolicy // "PreemptLowerPriority") == "PreemptLowerPriority" and
    (if $pin == "selector" then
      $pod.nodeSelector["platform.devantler.tech/baseline-worker"] == "true"
    else
      [$pod.affinity.nodeAffinity.requiredDuringSchedulingIgnoredDuringExecution.nodeSelectorTerms[]?.matchExpressions[]?
        | select(.key == "kubernetes.io/hostname" and .operator == "In") | .values[]]
        | length > 0 and all(startswith($cluster + "-worker-"))
    end)' >/dev/null
}

check_store() { # <label> <pin> <overlay> <namespace> <release> <statefulset>
  local label="$1" pin="$2" rendered="${fixture_dir}/$5.json" mutation
  render_store "$3" "$4" "$5" "$6" >"${rendered}"
  store_is_tiered "${pin}" <"${rendered}" || {
    echo "FAIL: ${label} renders without its baseline pin or ${class_name}" >&2
    exit 1
  }
  for mutation in \
    'del(.spec.template.spec.priorityClassName)' \
    '.spec.template.spec.priorityClassName = "platform-critical"' \
    '.spec.template.spec.preemptionPolicy = "Never"' \
    'del(.spec.template.spec.nodeSelector, .spec.template.spec.affinity.nodeAffinity)'; do
    if jq "${mutation}" "${rendered}" | store_is_tiered "${pin}"; then
      echo "FAIL: the ${label} check accepted mutation: ${mutation}" >&2
      exit 1
    fi
  done
}

check_store 'OpenBao' hostnames k8s/providers/hetzner/infrastructure/controllers openbao openbao openbao
check_store 'Fleet MySQL' selector k8s/providers/hetzner/infrastructure/fleetdm fleetdm fleetdm fleetdm-mysql
echo "OK: baseline-pinned OpenBao and Fleet MySQL render with ${class_name}"
