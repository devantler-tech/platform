#!/usr/bin/env bash

# Exercise the pinned chart and Flux post-renderer, then inspect the workload
# whose pod template Flagger copies to the serving primary.
set -euo pipefail

root_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
# shellcheck source=/dev/null
source "${root_dir}/scripts/tests/lib/helm-pull.shlib"
readonly root_dir
release="${UMAMI_RELEASE_FILE:-${root_dir}/k8s/bases/infrastructure/umami/helm-release.yaml}"
readonly release
repository="${root_dir}/k8s/bases/infrastructure/umami/helm-repository.yaml"
readonly repository
scratch="$(mktemp -d)"
readonly scratch
trap 'rm -rf "${scratch}"' EXIT

fail() {
  printf 'FAIL: %s\n' "$1" >&2
  exit 1
}

for tool in helm jq kubectl yq; do
  command -v "${tool}" >/dev/null || fail "${tool} is required"
done

# A comment inside a patch is part of the release, so editing one starts an upgrade (#8521).
patches="$(yq -r '.spec.postRenderers[].kustomize.patches[].patch' "${release}")"
if grep -qE '^[[:space:]]*#' <<<"${patches}"; then
  fail 'comments in the Umami release must stay outside the patch text'
fi

# In-cluster callers use the Service Flagger owns. Helm rewrites umami-umami on every
# upgrade, and it then refuses connections until Flagger puts it back (#8521).
if grep -rnE '//(umami-umami\.umami|homepage\.homepage)([./:"]|$)' "${root_dir}/k8s" >&2; then
  fail 'in-cluster callers must use the -primary Service of a canary that Helm installs'
fi

chart="$(yq -r '.spec.chart.spec.chart' "${release}")"
version="$(yq -r '.spec.chart.spec.version' "${release}")"
url="$(yq -r '.spec.url' "${repository}")"
helm_pull "${chart}" --repo "${url}" --version "${version}" --destination "${scratch}" >/dev/null
yq -o=json '.spec.values' "${release}" >"${scratch}/values.json"
helm template umami "${scratch}/${chart}-${version}.tgz" --namespace umami \
  --values "${scratch}/values.json" >"${scratch}/resources.yaml"

renderer_count="$(yq '.spec.postRenderers | length' "${release}")"
for ((index = 0; index < renderer_count; index++)); do
  yq -o=json ".spec.postRenderers[${index}].kustomize" "${release}" >"${scratch}/renderer.json"
  jq -n --slurpfile renderer "${scratch}/renderer.json" \
    '{apiVersion: "kustomize.config.k8s.io/v1beta1", kind: "Kustomization",
      resources: ["resources.yaml"]} + $renderer[0]' >"${scratch}/kustomization.yaml"
  kubectl kustomize "${scratch}" >"${scratch}/next.yaml"
  mv "${scratch}/next.yaml" "${scratch}/resources.yaml"
done

yq ea -o=json '[.]' "${scratch}/resources.yaml" | jq -e '
  [.[] | select(.kind == "Deployment" and .metadata.name == "umami-umami") | (
    (.spec | has("replicas") | not) and
    .spec.strategy.type == "RollingUpdate" and
    .spec.strategy.rollingUpdate.maxSurge == 0 and
    .spec.strategy.rollingUpdate.maxUnavailable == 1 and
    .spec.template.metadata.labels["app.kubernetes.io/name"] == "umami" and
    .spec.template.metadata.labels["app.kubernetes.io/instance"] == "umami" and
    ([.spec.template.spec.topologySpreadConstraints[]? | select(
      .topologyKey == "kubernetes.io/hostname" and
      .maxSkew == 1 and
      .minDomains == 2 and
      .nodeTaintsPolicy == "Honor" and
      .whenUnsatisfiable == "DoNotSchedule" and
      .labelSelector.matchLabels["app.kubernetes.io/name"] == "umami-primary" and
      (has("matchLabelKeys") | not)
    )] | length) == 1 and
    (.spec.template.spec.topologySpreadConstraints | length) == 1 and
    ([.spec.template.spec.affinity.podAntiAffinity.requiredDuringSchedulingIgnoredDuringExecution[]?] | length) == 0
  )] == [true]
' >/dev/null || fail 'rendered Umami source must leave the replica count to KEDA and spread every primary revision across the nodes it can use without blocking scale-out'

# The API server rejects a pod template whose spread constraints repeat a
# {topologyKey, whenUnsatisfiable} pair, so check every rendered pod template.
yq ea -o=json '[.]' "${scratch}/resources.yaml" | jq -e '
  [.[] | .spec.template.spec.topologySpreadConstraints? // empty
    | [.[] | [.topologyKey, .whenUnsatisfiable]] | (length == (unique | length))] | all
' >/dev/null || fail 'rendered pod templates must not repeat a topologyKey and whenUnsatisfiable pair'

# Reloader restarts the serving primary only if the policy names the Secret that
# the source reads, so the two values must not drift apart.
reload_secret="$(yq ea -r '
  select(.kind == "Deployment" and .metadata.name == "umami-umami")
  | .metadata.annotations["secret.reloader.stakater.com/reload"] // ""
' "${scratch}/resources.yaml")"
[[ -n "${reload_secret}" ]] || fail 'rendered Umami source must name the Secret that restarts it'

# The policy's Kyverno fixture proves what its patch does to a Deployment. This
# pins that patched result to the source rendered above.
yq -o=json '.' "${root_dir}/tests/propagate-reloader-to-flagger-primary/patched-resources.yaml" |
  jq -e --arg secret "${reload_secret}" '
    .metadata.name == "umami-umami-primary" and .metadata.namespace == "umami" and
    .metadata.annotations["secret.reloader.stakater.com/reload"] == $secret and
    .spec.strategy == {
      "type": "RollingUpdate", "rollingUpdate": {"maxSurge": 0, "maxUnavailable": 1}
    }
  ' >/dev/null || fail 'Umami primary policy must set the reload annotation of the source and the no-surge strategy on the serving Deployment'

printf 'PASS: rendered Umami source and existing primary keep both spread constraints and no-surge rollout\n'
