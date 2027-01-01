#!/usr/bin/env bash
set -euo pipefail

root_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
# shellcheck source=/dev/null
source "${root_dir}/scripts/tests/lib/helm-pull.shlib"
# shellcheck source=/dev/null
source "${root_dir}/scripts/tests/lib/khoist-chart.shlib"
# shellcheck source=scripts/flux-render.shlib
source "${root_dir}/scripts/flux-render.shlib"
# shellcheck source=scripts/tests/lib/operator-placement.shlib
source "${root_dir}/scripts/tests/lib/operator-placement.shlib"
controller_helm="${CONTROLLER_HELM:-}"
operator_placement_init ksail-operator

assert_ordinary_placement() {
  jq -e '
    def workload($kind;$namespace;$name):
      [.[] | select(.kind == $kind and .metadata.namespace == $namespace and .metadata.name == $name)]
      | if length == 1 then .[0] else error("missing or duplicated workload") end;
    workload("HelmRelease";"kubescape";"kubescape") as $kubescape |
    workload("Deployment";"observability";"crossplane-sync-exporter") as $exporter |
    workload("HelmRelease";"policy-reporter";"policy-reporter") as $reporter |
    workload("HelmRelease";"kube-system";"cilium").spec.values.hubble.ui as $hubble |
    workload("HelmRelease";"velero";"velero").spec.values.affinity.nodeAffinity as $veleroAffinity |
    workload("HelmRelease";"cnpg-system";"cloudnative-pg").spec.values as $cnpg |
    workload("HelmRelease";"external-secrets";"external-secrets").spec.values as $secrets |
    workload("HelmRelease";"cert-manager";"cert-manager").spec.values as $certificates |
    workload("Deployment";"data-product-controller";"data-product-controller-contract-probe") as $probe |
    workload("PodDisruptionBudget";"data-product-controller";"data-product-controller-contract-probe") as $probeBudget |
    workload("Deployment";"data-product-controller";"data-product-controller-publisher-review") as $publisherReview |
    $kubescape.spec.values.kubevuln.nodeSelector["kubernetes.io/hostname"] as $scannerHost |
    $kubescape.spec.values.kubevuln.affinity as $scannerAffinity |
    $exporter.spec.template.spec as $exporterPod |
    $reporter.spec.values.ui.affinity.nodeAffinity as $reporterAffinity |
    $hubble.affinity.nodeAffinity as $hubbleAffinity |
    $probe.spec.template.spec.affinity as $probeAffinity |
    $scannerHost == null and
    $scannerAffinity == null and
    $exporterPod.nodeSelector == null and $exporterPod.affinity == null and $reporterAffinity == null and
    $hubble.replicas == 2 and $hubble.podDisruptionBudget.maxUnavailable == 1 and
    any($hubble.topologySpreadConstraints[]?;
      .topologyKey == "kubernetes.io/hostname" and .minDomains == 2 and .maxSkew == 1 and
      .whenUnsatisfiable == "DoNotSchedule" and .labelSelector.matchLabels["k8s-app"] == "hubble-ui") and
    $hubbleAffinity == null and $veleroAffinity.requiredDuringSchedulingIgnoredDuringExecution == null and
    $cnpg.affinity == null and $cnpg.updateStrategy.rollingUpdate == {maxSurge:0,maxUnavailable:1} and
    $secrets.affinity == null and $secrets.certController.affinity == null and
    $secrets.strategy == null and $secrets.certController.strategy == null and
    all([$certificates,$certificates.webhook,$certificates.cainjector][];
      .affinity == null and .tolerations == null and
      .strategy.rollingUpdate == {maxSurge:0,maxUnavailable:1}) and
    $secrets.webhook.affinity == null and $secrets.webhook.strategy == null and
    $publisherReview.spec.replicas == 2 and
    all($publisherReview.spec.template.spec.volumes[]?; has("persistentVolumeClaim") | not) and
    $publisherReview.spec.template.spec.affinity == null and
    $probe.spec.replicas == 2 and $probeBudget.spec.maxUnavailable == 1 and
    $probeAffinity == null
  ' "$1" >/dev/null || fail 'a program is tied to certain servers'
}

kube_version="$(yq -er '.spec.cluster.kubernetesVersion' "${root_dir}/ksail.prod.yaml")"
khoist_chart="$(khoist_pull_chart "$scratch")" || fail 'the KHoist chart must be available'
for cluster in prod local; do
  tree="${root_dir}/k8s"
  work="$scratch/$cluster"
  flux_render_cluster "$tree" "$tree/clusters/$cluster" "$work"
  if [[ "$cluster" == local ]]; then
    # The operator's OIDC-dependent HelmRelease is deliberately prod-only.
    jq -e '[.[] | select(.kind == "HelmRelease" and .metadata.name == "ksail-operator" and .metadata.namespace == "ksail-operator")]
      | length == 0' "$work/resolved.json" >/dev/null || fail 'local inherited the production-only operator release'
    continue
  fi
  # The KHoist chart renders the probe and the publisher page.
  mkdir -p "$work/khoist"
  jq -e '[.[] | select(.kind == "HelmRelease" and .metadata.name == "data-product-controller")] |
    if length == 1 then .[0] else error("missing or duplicated KHoist release") end' "$work/resolved.json" >"$work/khoist-release.json"
  khoist_render_release "$work/khoist-release.json" "$khoist_chart" "$work/khoist" || fail 'the KHoist release must render'
  yq ea -o=json '[.]' "$work/khoist/resources.yaml" | jq --slurpfile resolved "$work/resolved.json" '$resolved[0] + .' >"$work/workloads.json"
  assert_ordinary_placement "$work/workloads.json"
  jq -e '[.[] | select(.kind == "HelmRelease" and .metadata.name == "ksail-operator" and .metadata.namespace == "ksail-operator")]
    | if length == 1 then .[0] else error("missing or duplicated operator release") end' "$work/resolved.json" >"$work/release.json"
  jq -e '.spec.valuesFrom == null and .spec.postRenderStrategy == "nohooks" and .spec.chartRef == {kind:"OCIRepository",name:"ksail-operator"}' "$work/release.json" >/dev/null ||
    fail 'the operator renderer value or source contract changed'
  jq -e '[.[] | select(.kind == "OCIRepository" and .metadata.name == "ksail-operator" and .metadata.namespace == "ksail-operator")]
    | if length == 1 then .[0] else error("missing or duplicated operator source") end' "$work/resolved.json" >"$work/source.json"
  jq -e '.spec.url == "oci://ghcr.io/devantler-tech/charts/ksail-operator" and (.spec.ref | keys) == ["tag"] and
    (.spec.ref.tag | test("^[0-9]+[.][0-9]+[.][0-9]+$")) and .spec.verify.provider == "cosign" and
    .spec.layerSelector == {mediaType:"application/vnd.cncf.helm.chart.content.v1.tar+gzip",operation:"copy"}' "$work/source.json" >/dev/null ||
    fail 'the chart must remain bound to its signed reviewed source'
  version="$(jq -r '.spec.ref.tag' "$work/source.json")"
  chart="$scratch/ksail-operator-$version.tgz"
  if [[ ! -f "$chart" ]]; then
    helm_pull oci://ghcr.io/devantler-tech/charts/ksail-operator --version "$version" --destination "$scratch" >/dev/null
  fi
  operator_placement_prepare_release "$work"
  for mode in install upgrade; do
    set --
    [[ "$mode" != upgrade ]] || set -- --is-upgrade
    HELM_GUARD_CAPTURE="$work/$mode.wire.yaml" "$controller_helm" template ksail-operator "$chart" --namespace ksail-operator \
      --kube-version "$kube_version" --values "$work/values.json" "$@" --post-renderer guard-input-capture >"$work/$mode.yaml"
    operator_placement_render "$work" "$mode" 'KSail operator placement' 'a native post-renderer did not apply'
    actual="$work/$mode.actual.json"
    jq -e '[.[] | select(.kind == "Deployment" and .metadata.name == "ksail-operator" and .metadata.namespace == "ksail-operator")]
      | length == 1 and .[0].spec.template.spec.affinity.nodeAffinity.requiredDuringSchedulingIgnoredDuringExecution == null and
        .[0].spec.template.spec.affinity.podAntiAffinity.requiredDuringSchedulingIgnoredDuringExecution == null' "$actual" >/dev/null ||
      fail 'the operator is missing or tied to certain servers'
  done
done
printf 'PASS: native KSail operator install and upgrade keep the programs free of ties to certain servers\n'
