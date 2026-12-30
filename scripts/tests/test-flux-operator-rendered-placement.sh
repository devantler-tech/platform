#!/usr/bin/env bash
set -euo pipefail

root_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
# shellcheck source=/dev/null
source "${root_dir}/scripts/tests/lib/helm-pull.shlib"
# shellcheck source=scripts/flux-render.shlib
source "${root_dir}/scripts/flux-render.shlib"
# shellcheck source=scripts/tests/lib/operator-placement.shlib
source "${root_dir}/scripts/tests/lib/operator-placement.shlib"
controller_helm="${CONTROLLER_HELM:-}"
operator_placement_init flux-operator

kube_version="$(yq -er '.spec.cluster.kubernetesVersion' "${root_dir}/ksail.prod.yaml")"
for cluster in prod local; do
  tree="${root_dir}/k8s"
  work="${scratch}/${cluster}"
  flux_render_cluster "$tree" "$tree/clusters/${cluster}" "$work"
  jq -e '[.[] | select(.kind == "HelmRelease" and .metadata.name == "flux-operator" and .metadata.namespace == "flux-system")]
    | if length == 1 then .[0] else error("missing or duplicated operator release") end' "$work/resolved.json" >"$work/release.json"
  jq -e '.spec.valuesFrom == null and .spec.postRenderStrategy == "nohooks" and
    .spec.chartRef == {kind:"OCIRepository",name:"flux-operator"}' "$work/release.json" >/dev/null ||
    fail 'requalify the operator renderer if its value or source contract changes'
  jq -e '[.[] | select(.kind == "OCIRepository" and .metadata.name == "flux-operator" and .metadata.namespace == "flux-system")]
    | if length == 1 then .[0] else error("missing or duplicated operator source") end' "$work/resolved.json" >"$work/source.json"
  jq -e '.spec.url == "oci://ghcr.io/controlplaneio-fluxcd/charts/flux-operator" and
    (.spec.ref | keys) == ["tag"] and (.spec.ref.tag | test("^[0-9]+[.][0-9]+[.][0-9]+$")) and
    .spec.layerSelector == {mediaType:"application/vnd.cncf.helm.chart.content.v1.tar+gzip",operation:"copy"}' "$work/source.json" >/dev/null ||
    fail 'the operator chart must remain bound to its reviewed source'
  version="$(jq -r '.spec.ref.tag' "$work/source.json")"
  chart="${scratch}/flux-operator-${version}.tgz"
  if [[ ! -f "$chart" ]]; then
    helm_pull oci://ghcr.io/controlplaneio-fluxcd/charts/flux-operator --version "$version" --destination "$scratch" >/dev/null
  fi
  operator_placement_prepare_release "$work"
  for mode in install upgrade; do
    set --
    [[ "$mode" != upgrade ]] || set -- --is-upgrade
    HELM_GUARD_CAPTURE="$work/$mode.wire.yaml" "$controller_helm" template flux-operator "$chart" --namespace flux-system \
      --kube-version "$kube_version" --values "$work/values.json" "$@" --post-renderer guard-input-capture >"$work/$mode.yaml"
    operator_placement_render "$work" "$mode" 'Flux operator placement' 'a native operator post-renderer did not apply'
    actual="$work/$mode.actual.json"
    jq -e '[.[] | select(.kind == "Deployment" and .metadata.name == "flux-operator" and .metadata.namespace == "flux-system")] as $operators |
      ($operators | length) == 1 and $operators[0].spec.template.spec.affinity.nodeAffinity.requiredDuringSchedulingIgnoredDuringExecution.nodeSelectorTerms ==
      [{matchExpressions:[{key:"kubernetes.io/os",operator:"In",values:["linux"]}]}]' "$actual" >/dev/null ||
      fail 'the operator is missing or tied to certain servers'
  done
done
printf 'PASS: native operator install and upgrade keep the operator free of ties to certain servers\n'
