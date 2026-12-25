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

# Compare the complete native render. The one permitted difference is the
# temporary required node affinity on the operator Deployment.
placement_is_scoped() {
  jq -e --slurpfile baseline "$2" '
    def canonical: sort_by([.apiVersion,.kind,.metadata.namespace,.metadata.name]);
    ([.[] | select(.kind == "Deployment" and .metadata.name == "flux-operator" and .metadata.namespace == "flux-system")]) as $operators |
    ($operators | length) == 1 and
    $operators[0].spec.template.spec.affinity.nodeAffinity.requiredDuringSchedulingIgnoredDuringExecution.nodeSelectorTerms ==
      [{matchExpressions:[{key:"kubernetes.io/os",operator:"In",values:["linux"]},
        {key:"kubernetes.io/hostname",operator:"In",values:["prod-worker-1"]}]},
       {matchExpressions:[{key:"kubernetes.io/os",operator:"In",values:["linux"]},
        {key:"storage.platform.devantler.tech/migration-pool",operator:"In",values:["v2"]}]}] and
    ((map(if .kind == "Deployment" and .metadata.name == "flux-operator" and .metadata.namespace == "flux-system"
      then .spec.template.spec.affinity.nodeAffinity.requiredDuringSchedulingIgnoredDuringExecution.nodeSelectorTerms =
        [{matchExpressions:[{key:"kubernetes.io/os",operator:"In",values:["linux"]}]}] else . end) | canonical) == ($baseline[0] | canonical))
  ' "$1" >/dev/null
}

kube_version="$(yq -er '.spec.cluster.kubernetesVersion' "${root_dir}/ksail.prod.yaml")"
for profile in prod local prod-enabled prod-disabled; do
  cluster="$profile"
  tree="${root_dir}/k8s"
  if [[ "$profile" == prod-enabled || "$profile" == prod-disabled ]]; then
    cluster=prod
    mkdir -p "$scratch/$profile"
    cp -R "${root_dir}/k8s" "$scratch/$profile/k8s"
    tree="$scratch/$profile/k8s"
    selection_file="$tree/providers/hetzner/infrastructure/controllers/kustomization.yaml"
    if [[ "$profile" == prod-disabled ]]; then
      yq -i '.components |= map(select(. != "../../../../bases/components/longhorn-v1-operator-headroom"))' "$selection_file"
    else
      selected="$(yq -r '.components | contains(["../../../../bases/components/longhorn-v1-operator-headroom"])' "$selection_file")" ||
        fail 'cannot classify the explicit operator opt-in fixture'
      case "$selected" in
        true) ;;
        false) yq -i '.components += ["../../../../bases/components/longhorn-v1-operator-headroom"]' "$selection_file" ;;
        *) fail 'the explicit operator opt-in fixture is ambiguous' ;;
      esac
    fi
  fi
  operator_placement_enabled=false
  if [[ "$cluster" == prod ]]; then
    selected="$(yq -r '.components | contains(["../../../../bases/components/longhorn-v1-operator-headroom"])' \
      "$tree/providers/hetzner/infrastructure/controllers/kustomization.yaml")" || fail 'cannot classify the production operator component'
    case "$selected" in
      true) operator_placement_enabled=true ;;
      false) ;;
      *) fail 'the production headroom selection is ambiguous' ;;
    esac
  fi
  work="${scratch}/${profile}"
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
  operator_placement_prepare_release "$work" "$operator_placement_enabled"
  for mode in install upgrade; do
    set --
    [[ "$mode" != upgrade ]] || set -- --is-upgrade
    HELM_GUARD_CAPTURE="$work/$mode.wire.yaml" "$controller_helm" template flux-operator "$chart" --namespace flux-system \
      --kube-version "$kube_version" --values "$work/values.json" "$@" --post-renderer guard-input-capture >"$work/$mode.yaml"
    operator_placement_render_variants "$work" "$mode" 'Flux operator placement' 'a native operator post-renderer did not apply'
    actual="$work/$mode.actual.json"
    baseline="$work/$mode.baseline.json"
    if [[ "$operator_placement_enabled" == true ]]; then
      placement_is_scoped "$actual" "$baseline" || fail 'production must change only the required operator placement'
      for mutation in \
        'map(if .kind == "Deployment" then del(.spec.template.spec.affinity.nodeAffinity.requiredDuringSchedulingIgnoredDuringExecution) else . end)' \
        'map(if .kind == "Deployment" then .spec.template.spec.affinity.nodeAffinity.requiredDuringSchedulingIgnoredDuringExecution.nodeSelectorTerms += [{matchExpressions:[{key:"kubernetes.io/os",operator:"In",values:["linux"]}]}] else . end)' \
        'map(if .kind == "Deployment" then .metadata.name = "wrong-target" else . end)' \
        '. + [{apiVersion:"v1",kind:"ConfigMap",metadata:{name:"unrelated",namespace:"flux-system"}}]'; do
        jq "$mutation" "$actual" >"$work/mutated.json"
        if placement_is_scoped "$work/mutated.json" "$baseline"; then
          fail 'an ineffective or unrelated rendered change passed the placement guard'
        fi
      done
    else
      jq -e '[.[] | select(.kind == "Deployment" and .metadata.name == "flux-operator" and .metadata.namespace == "flux-system")] as $operators |
        ($operators | length) == 1 and $operators[0].spec.template.spec.affinity.nodeAffinity.requiredDuringSchedulingIgnoredDuringExecution.nodeSelectorTerms ==
        [{matchExpressions:[{key:"kubernetes.io/os",operator:"In",values:["linux"]}]}]' "$actual" >/dev/null ||
        fail 'an ordinary operator profile inherited temporary migration placement or lost its Deployment'
    fi
  done
done
printf 'PASS: native operator install and upgrade preserve scoped placement, disabled production and ordinary Docker profiles\n'
