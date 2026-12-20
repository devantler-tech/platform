#!/usr/bin/env bash
set +x
set -euo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
# shellcheck source=scripts/dr-rebuild-context.shlib
source "$root/scripts/dr-rebuild-context.shlib"
mode="${1:-}"
[[ $# == 1 && ( "$mode" == install || "$mode" == enable ) ]] ||
  dr_fail 'Expected install or enable for the protected rebuild bootstrap.'
dr_require_fresh_cluster

if [[ "$mode" == install ]]; then
  # Match the protected KSail installer seed. Flux takes over the release
  # using the repository HelmRelease once the workload root can reconcile.
  chart=oci://ghcr.io/controlplaneio-fluxcd/charts/flux-operator
  version=0.65.0
  digest=sha256:dd38b33792591c23b44e12a1ec437b0ce964793d98533fb481fb83ff9cbc05be
  work="$(mktemp -d "${RUNNER_TEMP:?}/dr-flux.XXXXXXXX")"
  trap 'rm -rf "$work"' EXIT

  helm pull "$chart" --version "$version" --destination "$work" >"$work/chart" 2>&1 ||
    dr_fail 'Could not download the pinned Flux Operator chart.'
  grep -Fxq "Digest: $digest" "$work/chart" ||
    dr_fail 'The Flux Operator chart is not the pinned digest.'
  helm_version="$(helm version --template '{{.Version}}')"
  case "$helm_version" in
    v3.*) rollback=--atomic ;;
    v4.*) rollback=--rollback-on-failure ;;
    *) dr_fail 'The rebuild requires Helm 3 or 4.' ;;
  esac
  helm install flux-operator "$work/flux-operator-$version.tgz" --kube-context admin@prod \
    --create-namespace --namespace flux-system "$rollback" --wait --wait-for-jobs --timeout 10m

  dr_kube -n flux-system create secret generic sops-age \
    --from-file="sops.agekey=${SOPS_AGE_KEY_FILE:?}" --field-manager=ksail >/dev/null
  dr_kube kustomize "$root/k8s/clusters/prod/bootstrap/flux-instance" |
    yq -o=json '.' - |
    jq -es --arg hold "$dr_held_flux_path" '
      select(length == 1) | .[0] |
      select(.apiVersion == "fluxcd.controlplane.io/v1" and .kind == "FluxInstance" and
        .metadata.name == "flux" and .metadata.namespace == "flux-system" and .spec.sync == null) |
      .spec.sync = {kind:"OCIRepository",url:"oci://ghcr.io/devantler-tech/platform/manifests",
        ref:"latest",path:$hold,provider:"generic",interval:"1m"}' |
    dr_kube create -f - --field-manager=ksail >/dev/null

  for resource in kustomizations.kustomize.toolkit.fluxcd.io ocirepositories.source.toolkit.fluxcd.io; do
    dr_kube wait "crd/$resource" --for=create --timeout=10m
    dr_kube wait "crd/$resource" --for=condition=Established --timeout=2m
    dr_kube -n flux-system wait "$resource/flux-system" --for=create --timeout=10m
  done
  dr_require_held_flux
  exit 0
fi

dr_require_held_flux

writer="umami-db-dr-$dr_run"
archive="dr-umami-archive-$dr_run"
dr_kube -n flux-system get configmap umami-rebuild-archive -o json |
  jq -e --arg writer "$writer" '.data.umami_backup_server == $writer' >/dev/null ||
  dr_fail 'The fresh cluster has no reserved Umami archive.'
dr_kube get "validatingadmissionpolicybinding/$archive" -o json |
  jq -e --arg archive "$archive" '.spec.policyName == $archive and .spec.validationActions == ["Deny"]' >/dev/null ||
  dr_fail 'The fresh cluster has no Umami archive admission guard.'
dr_kube -n private-mail get pvc email-data-encrypted-1x -o json |
  jq -e --arg run "dr-stalwart-$dr_run" '
    .metadata.deletionTimestamp == null and (.spec.volumeName // "") == "" and
    .spec.selector.matchLabels["velero.io/dynamic-pv-restore"] == $run' >/dev/null ||
  dr_fail 'The fresh cluster has no unbound Stalwart reservation.'

verify="$(yq -o=json '.spec.workload.flux.verify' "$root/ksail.prod.yaml")"
dr_kube -n flux-system wait ocirepositories.source.toolkit.fluxcd.io/flux-system \
  --for=condition=SourceVerified --timeout=10m
dr_kube -n flux-system get ocirepositories.source.toolkit.fluxcd.io flux-system -o json |
  jq -e --argjson verify "$verify" '
    $verify.provider == "cosign" and ($verify.matchOIDCIdentity | length == 1) and .spec.verify == $verify and
    .spec.url == "oci://ghcr.io/devantler-tech/platform/manifests" and .spec.ref.tag == "latest" and
    any(.status.conditions[]?; .type == "SourceVerified" and .status == "True")' >/dev/null ||
  dr_fail 'The bootstrap Flux source has not verified the signed Platform artifact.'

instance="$(dr_kube -n flux-system get fluxinstances.fluxcd.controlplane.io flux -o json)"
patch="$(jq -ce --arg hold "$dr_held_flux_path" '
  select(.spec.sync.path == $hold) | [
    {op:"test",path:"/metadata/uid",value:.metadata.uid},
    {op:"test",path:"/metadata/resourceVersion",value:.metadata.resourceVersion},
    {op:"test",path:"/spec/sync/path",value:$hold},
    {op:"replace",path:"/spec/sync/path",value:"./clusters/prod"}
  ]' <<<"$instance")"
dr_kube -n flux-system patch fluxinstances.fluxcd.controlplane.io flux --field-manager=ksail \
  --type=json --patch "$patch" >/dev/null
dr_kube -n flux-system wait kustomizations.kustomize.toolkit.fluxcd.io/flux-system \
  --for='jsonpath={.spec.path}=./clusters/prod' --timeout=5m
dr_kube -n flux-system wait fluxinstances.fluxcd.controlplane.io/flux --for=condition=Ready --timeout=10m
# The protected publisher reads native Longhorn inventory before promotion.
dr_kube -n longhorn-system wait helmreleases.helm.toolkit.fluxcd.io/longhorn \
  --for=create --for=condition=Ready --timeout=20m
