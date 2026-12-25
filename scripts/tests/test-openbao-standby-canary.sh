#!/usr/bin/env bash
set -euo pipefail

root_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
# shellcheck source=/dev/null
source "${root_dir}/scripts/tests/lib/helm-pull.shlib"
readonly root_dir
scratch="$(mktemp -d "${TMPDIR:-/tmp}/openbao-canary.XXXXXX")"
readonly scratch
trap 'rm -rf -- "${scratch}"' EXIT

fail() {
  printf 'FAIL: %s\n' "$1" >&2
  exit 1
}

checked_postrenderer_changes() {
  jq -en --slurpfile before "$1" --slurpfile after "$2" '
    ($before | length) == 1 and ($after | length) == 1 and
    $after[0].spec.replicas == 3 and
    $after[0].spec.updateStrategy == {type: "OnDelete"} and
    $after[0].spec.template.spec.automountServiceAccountToken == false and
    $before[0].spec.template.metadata.labels["platform.devantler.tech/arc-transport"] == null and
    $after[0].spec.template.metadata.labels["platform.devantler.tech/arc-transport"] == "tls" and
    ($before[0].spec | del(.updateStrategy, .template.spec.automountServiceAccountToken)) ==
    ($after[0].spec | del(.updateStrategy, .template.spec.automountServiceAccountToken,
                         .template.metadata.labels["platform.devantler.tech/arc-transport"]))
  ' >/dev/null
}

resolve_replica_placeholder() {
  OPENBAO_REPLICA_PLACEHOLDER="\${openbao_replicas:=1}" OPENBAO_CANARY_REPLICAS="$2" yq -i '
    (.server.replicas | select(. == strenv(OPENBAO_REPLICA_PLACEHOLDER))) = env(OPENBAO_CANARY_REPLICAS) |
    (.server.ha.replicas | select(. == strenv(OPENBAO_REPLICA_PLACEHOLDER))) = env(OPENBAO_CANARY_REPLICAS)
  ' "$1"
}

kubectl kustomize "${root_dir}/k8s/providers/hetzner/infrastructure/controllers" |
  yq ea 'select(.kind == "HelmRelease" and .metadata.name == "openbao")' - >"${scratch}/release.yaml"
readonly release="${scratch}/release.yaml"
chart_version="$(yq -er '.spec.chart.spec.version' "${release}")"
readonly chart_version
[[ "${chart_version}" == '0.30.8' ]] ||
  fail 'the OpenBao chart changed; revalidate the staged rollout before updating this guard'

helm_pull openbao --repo https://openbao.github.io/openbao-helm \
  --version "${chart_version}" --destination "${scratch}" >/dev/null
readonly archive="${scratch}/openbao-${chart_version}.tgz"
readonly expected_sha='a1a202d6300de36b3be9d924d52ba7dd24c6a1c7cd5b660b9bbda975f725f02b'
if command -v sha256sum >/dev/null 2>&1; then
  actual_sha="$(sha256sum "${archive}" | cut -d ' ' -f 1)"
else
  actual_sha="$(shasum -a 256 "${archive}" | cut -d ' ' -f 1)"
fi
[[ "${actual_sha}" == "${expected_sha}" ]] || fail 'the pinned OpenBao chart checksum changed'

# Exercise this exact server's listener parsing and SIGHUP reload behavior,
# without starting Kubernetes, initializing a vault or accessing credentials.
case "$(uname -s)/$(uname -m)" in
  Linux/x86_64)
    native_asset=openbao_2.7.3_linux_amd64.tar.gz
    native_sha=131df9a21cf3dd2dff47107110b369c9974cbdaa482bcbc723b81b3403c68ecd
    ;;
  Darwin/arm64)
    native_asset=openbao_2.7.3_darwin_arm64.tar.gz
    native_sha=1189f85499b36c0134e8e6bf0bffe71dfe1b085ab5d223324a5bccc2a59d62f7
    ;;
  *) fail 'the native TLS regression needs a reviewed server archive for this host' ;;
esac
curl --proto '=https' --proto-redir '=https' --location --tlsv1.2 --fail --silent --show-error --retry 2 --max-time 120 \
  "https://github.com/openbao/openbao/releases/download/v2.7.3/${native_asset}" \
  --output "${scratch}/native.tar.gz"
if command -v sha256sum >/dev/null 2>&1; then
  actual_native_sha="$(sha256sum "${scratch}/native.tar.gz" | cut -d ' ' -f 1)"
else
  actual_native_sha="$(shasum -a 256 "${scratch}/native.tar.gz" | cut -d ' ' -f 1)"
fi
[[ "${actual_native_sha}" == "${native_sha}" ]] || fail 'the pinned native OpenBao archive checksum changed'
mkdir "${scratch}/native"
tar -xzf "${scratch}/native.tar.gz" -C "${scratch}/native"
OPENBAO_TLS_TEST_BINARY="${scratch}/native/bao" go test \
  "${root_dir}/scripts/tests/openbao-transport-runtime" -count=1
# Drive three servers of the same release through the states a replacement
# meets and require the health judge's verdict in each (#4969).
OPENBAO_HEALTH_TEST_BINARY="${scratch}/native/bao" go test \
  "${root_dir}/scripts/tests/openbao-health-native" -count=1 -timeout 10m

replicas="$(yq -er '.data.openbao_replicas' "${root_dir}/k8s/clusters/prod/bootstrap/config-map.yaml")"
readonly replicas
[[ "${replicas}" == '3' ]] || fail 'the OpenBao canary requires revalidation when replica count changes'
yq '.spec.values' "${release}" >"${scratch}/values.yaml"
# Substitute only the configured Flux placeholder; literal effective values must
# remain visible to the rendered replica-count guard rather than being overridden.
resolve_replica_placeholder "${scratch}/values.yaml" "${replicas}"
# The real API validates quantities and selector values too. Resolve the two
# remaining public cluster placeholders exactly as Flux does, without replacing
# literal chart values or changing the strategy under test.
OPENBAO_STORAGE_PLACEHOLDER="\${openbao_storage_size:=1Gi}" \
  OPENBAO_CANARY_STORAGE="$(yq -er '.data.openbao_storage_size' "${root_dir}/k8s/clusters/prod/bootstrap/config-map.yaml")" \
  OPENBAO_CANARY_CLUSTER="$(yq -er '.data.cluster_name' "${root_dir}/k8s/clusters/prod/bootstrap/config-map.yaml")" \
  yq -i '
  (.server.dataStorage.size | select(. == strenv(OPENBAO_STORAGE_PLACEHOLDER))) = strenv(OPENBAO_CANARY_STORAGE) |
  .server.affinity |= sub("\\$\\{cluster_name\\}", strenv(OPENBAO_CANARY_CLUSTER))
' "${scratch}/values.yaml"
helm template openbao "${archive}" --namespace openbao --values "${scratch}/values.yaml" \
  >"${scratch}/rendered.yaml"

claim_class="$(yq -er '.server.dataStorage.storageClass' "${scratch}/values.yaml")"
case "${claim_class}" in
  hcloud) adoption_target=legacy ;;
  longhorn-v2)
    adoption_target=longhorn-v2
    # RetryOnFailure selects forward retries even with the declared remediation defaults.
    yq -o=json '.' "${release}" | jq -e '.spec.upgrade.strategy == {name: "RetryOnFailure", retryInterval: "30s"}
      and .spec.upgrade.remediation == {retries: 3, remediateLastFailure: true}' >/dev/null ||
      fail 'OpenBao must retry the forward template transition without automatic rollback'
    ;;
  *) fail 'the OpenBao template transition has an unknown claim class' ;;
esac
yq ea -o=json -I=0 'select(.metadata.name == "openbao-v2-template-adoption")' "${scratch}/rendered.yaml" |
  jq -se --arg target "${adoption_target}" '
    (map(select(.kind=="Job"))|.[0].spec.template.spec) as $pod |
    (map(.kind)|sort)==["Job","Role","RoleBinding","ServiceAccount"] and
    all(.[]; .metadata.namespace=="openbao" and
      .metadata.annotations["helm.sh/hook"]=="pre-upgrade,pre-rollback") and
    all(.[]|select(.kind!="Job"); .metadata.annotations["helm.sh/hook-delete-policy"]=="before-hook-creation,hook-succeeded") and
    $pod.serviceAccountName=="openbao-v2-template-adoption" and $pod.automountServiceAccountToken==true and
    ($pod.containers|length)==1 and
    any($pod.containers[0].env[]; .name=="OPENBAO_TEMPLATE_TARGET" and .value==$target) and
    $pod.containers[0].securityContext.runAsNonRoot==true and
    $pod.containers[0].securityContext.readOnlyRootFilesystem==true' >/dev/null ||
  fail 'the prepared release must carry the restricted template hook for upgrade and rollback'
yq ea 'select(.kind == "Job" and .metadata.name == "openbao-v2-template-adoption")' \
  "${scratch}/rendered.yaml" >"${scratch}/template-hook-job.yaml"
kyverno apply "${root_dir}/k8s/bases/infrastructure/cluster-policies/best-practices/validate-pod-security.yaml" \
  --resource "${scratch}/template-hook-job.yaml" --detailed-results >"${scratch}/template-hook-admission.log" 2>&1 ||
  {
    cat "${scratch}/template-hook-admission.log" >&2
    fail 'the template hook Job violates production pod security'
  }
grep -Fq 'pass: 1, fail: 0, warn: 0, error: 0, skip: 0' "${scratch}/template-hook-admission.log" ||
  {
    cat "${scratch}/template-hook-admission.log" >&2
    fail 'production pod security did not evaluate the template hook Job'
  }
template_tests="${root_dir}/scripts/tests/openbao-strategy-transition"
shellcheck "${template_tests}/test-template-recovery.sh" "${template_tests}/template-state-machine.shlib"
bash "${template_tests}/test-template-recovery.sh" "${root_dir}" "${scratch}"

# Apply the actual Flux post-renderer patches, not just their declared values.
yq -o=json '.spec.postRenderers' "${release}" | jq -e '
  length == 1 and
  (.[0] | keys) == ["kustomize"] and
  (.[0].kustomize | keys) == ["patches"] and
  (.[0].kustomize.patches | length) == 1 and
  (.[0].kustomize.patches[0] | keys) == ["patch", "target"] and
  .[0].kustomize.patches[0].target == {
    "group": "apps", "version": "v1", "kind": "StatefulSet",
    "name": "openbao", "namespace": "openbao"
  }
' >/dev/null || fail 'production OpenBao must carry exactly one reviewed StatefulSet post-renderer patch'
yq '.spec.postRenderers[0].kustomize.patches // [] |
  {"apiVersion": "kustomize.config.k8s.io/v1beta1", "kind": "Kustomization",
   "resources": ["rendered.yaml"], "patches": .}' "${release}" >"${scratch}/kustomization.yaml"
kubectl kustomize "${scratch}" |
  yq ea 'select(.kind == "StatefulSet" and .metadata.name == "openbao")' - >"${scratch}/statefulset.yaml"
readonly statefulset="${scratch}/statefulset.yaml"

# A clean render alone cannot prove a transition from retained live fields.
OPENBAO_TRANSITION_MANIFEST="${statefulset}" \
  OPENBAO_TRANSITION_RELEASE="${release}" \
  bash "${root_dir}/scripts/tests/test-openbao-strategy-transition.sh"

# A partitioned rolling update recreates a lost lower ordinal from the stored
# current revision, which admission refuses in production (#4391). OnDelete
# recreates it from the newest revision and replaces no running server.
yq -e '.spec.updateStrategy.type == "OnDelete" and
  (.spec.updateStrategy | length) == 1 and
  .spec.replicas == 3' "${statefulset}" >/dev/null ||
  fail 'production OpenBao must recreate a lost server from the newest revision and replace no running one'
yq -e '.spec.template.spec.containers[] | select(.name == "openbao") |
  .image == "quay.io/openbao/openbao:2.7.3"' "${statefulset}" >/dev/null ||
  fail 'a recreated server must use the released standby OIDC repair'

yq -e '.spec.template.spec.automountServiceAccountToken == false' "${statefulset}" >/dev/null ||
  fail 'the certificate reload helper must not receive an injected API token'

yq ea -o=json -I=0 'select(.kind == "StatefulSet" and .metadata.name == "openbao")' \
  "${scratch}/rendered.yaml" >"${scratch}/before.json"
yq -o=json -I=0 '.' "${statefulset}" >"${scratch}/after.json"
checked_postrenderer_changes "${scratch}/before.json" "${scratch}/after.json" ||
  fail 'the canary post-renderer must change only token injection and the exact TLS identity label'

# Exercise rejected mutations against the actual chart and Flux-rendered Pod.
# Allowing one retained identity label must not permit other metadata or spec edits.
for mutation in \
  'del(.spec.template.metadata.labels["platform.devantler.tech/arc-transport"])' \
  '.spec.template.metadata.labels["platform.devantler.tech/arc-transport"] = "other"' \
  '.spec.template.metadata.labels["unreviewed-label"] = "extra"' \
  '.spec.template.metadata.annotations["unreviewed-annotation"] = "extra"' \
  '.spec.template.metadata.labels["app.kubernetes.io/name"] = "other"' \
  '.spec.template.spec.serviceAccountName = "other"' \
  '.spec.template.spec.automountServiceAccountToken = true' \
  '.spec.updateStrategy = {"type": "RollingUpdate"}' \
  '.spec.updateStrategy = {"type": "RollingUpdate", "rollingUpdate": {"partition": 2}}' \
  '.spec.updateStrategy.rollingUpdate = {"partition": 0}' \
  '.spec.replicas = 1'; do
  jq "$mutation" "${scratch}/after.json" >"${scratch}/mutated.json"
  if checked_postrenderer_changes "${scratch}/before.json" "${scratch}/mutated.json"; then
    fail 'the canary post-renderer accepted an unreviewed identity, metadata or Pod-spec mutation'
  fi
done

# Validate the actual pinned chart and post-rendered security boundary. An
# unsupported Helm value must not look like it removed the sidecar's token.
yq -o=json "${statefulset}" | jq -e '.spec.template.spec.shareProcessNamespace == true and
  ((.spec.template.spec.hostPID // false) == false) and
  ((.spec.template.spec.hostNetwork // false) == false)' >/dev/null ||
  fail 'native certificate reload must stay inside the trusted server Pod'
yq -o=json "${statefulset}" | jq -e '.spec.template.spec.containers[] | select(.name == "arc-tls-reload") |
  .image == "quay.io/openbao/openbao:2.7.3" and
  ((.volumeMounts // []) | length == 0) and
  .securityContext.runAsUser == 100 and
  .securityContext.allowPrivilegeEscalation == false and
  .securityContext.readOnlyRootFilesystem == true' >/dev/null ||
  fail 'certificate reload must receive neither credential mounts nor additional privilege'
yq -o=json "${statefulset}" | jq -e '.spec.template.spec.containers[] | select(.name == "openbao") |
  any(.volumeMounts[]; .name == "kube-api-access" and
    .mountPath == "/var/run/secrets/kubernetes.io/serviceaccount" and .readOnly == true)' >/dev/null ||
  fail 'the native server must retain its own explicit Kubernetes API identity'

# Local/default installations keep the chart's deliberate OnDelete behavior.
yq '.spec.values' "${root_dir}/k8s/bases/infrastructure/controllers/openbao/helm-release.yaml" >"${scratch}/base-values.yaml"
# Resolve the base's ${openbao_replicas:=1} Flux default for Helm's integer schema.
resolve_replica_placeholder "${scratch}/base-values.yaml" 1
helm template openbao "${archive}" --namespace openbao --values "${scratch}/base-values.yaml" |
  yq ea -e 'select(.kind == "StatefulSet" and .metadata.name == "openbao") |
    .spec.updateStrategy.type == "OnDelete"' - >/dev/null ||
  fail 'the staged production rollout must not enable local/default automatic replacement'

grep -Fq "'scripts/tests/test-openbao-standby-canary.sh'" "${root_dir}/.github/workflows/ci.yaml" ||
  fail 'the OpenBao canary regression must trigger CI'
grep -Fq 'bash scripts/tests/test-openbao-standby-canary.sh' "${root_dir}/.github/workflows/ci.yaml" ||
  fail 'CI must execute the OpenBao canary regression'

printf 'PASS: rendered OpenBao strategy and in-place Helm transitions preserve the server template and storage; live recreation needs deployment proof\n'
