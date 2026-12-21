#!/usr/bin/env bash
set +x
set -euo pipefail

cd "$(dirname "${BASH_SOURCE[0]}")/.."
# shellcheck source=scripts/stage-rehearsal-workflow.shlib
source scripts/stage-rehearsal-workflow.shlib
mode=${3:-standalone}
if [[ $# -lt 2 || $# -gt 3 || ! $2 =~ ^(upgrade|fresh)$ ||
  ( $mode != standalone && ( $2 != fresh || ! $mode =~ ^(prepare|verify)$ ) ) ]] ||
  ! require_stage_rehearsal_workflow; then
  echo 'Stage storage setup requires the protected rehearsal workflow.' >&2
  exit 1
fi

work=$(cd -- "$1" && pwd -P)
identity=$(bash scripts/verify-stage-rehearsal-cluster.sh "$work" "$2")
unset HCLOUD_TOKEN
if ! jq -e --argjson actual "$identity" '. == $actual' "$work/cluster.json" >/dev/null; then
  echo 'The Stage cluster changed identity since provisioning.' >&2
  exit 1
fi
cluster_name=$(jq -er '.name' <<<"$identity")

kube=(kubectl --kubeconfig "$work/kubeconfig.yaml" --context "admin@$cluster_name")
umask 077
instance=k8s/bases/bootstrap/flux-instance/flux-instance.yaml
operator=k8s/bases/infrastructure/controllers/flux-operator/oci-repository.yaml
if ! yq -o=json '.' "$instance" | jq -e '
  .kind == "FluxInstance" and .metadata.name == "flux" and .metadata.namespace == "flux-system"
  and .spec.sync == null and (.spec.distribution.version | test("^2\\.[0-9]+\\.[0-9]+$"))
' >/dev/null; then
  echo 'The shared Flux instance has an unexpected source or version.' >&2
  exit 1
fi
if [[ $(yq -r '.spec.ref.tag' "$operator") != 0.64.0 ]]; then
  echo 'Update the Stage Flux Operator chart digest to match the Platform version.' >&2
  exit 1
fi
version=$(yq -er '.spec.distribution.version' "$instance")
apply_manifest() {
  "${kube[@]}" apply --server-side --field-manager=stage-rehearsal --request-timeout=30s -f "$1"
}

if [[ $mode != verify ]]; then
  bash scripts/render-stage-rehearsal-storage.sh bootstrap >"$work/bootstrap.yaml"
  bash scripts/render-stage-rehearsal-storage.sh controllers >"$work/controllers.yaml"
  bash scripts/render-stage-rehearsal-storage.sh storage >"$work/storage.yaml"

  # Keep the root unsynced until the rehearsal supplies its own isolated source.
  helm upgrade --install flux-operator \
    oci://ghcr.io/controlplaneio-fluxcd/charts/flux-operator@sha256:bfa2e5544943ae2430874f6cb3a25609c83e950207d34987b81b867a31503ca3 \
    --kubeconfig "$work/kubeconfig.yaml" --kube-context "admin@$cluster_name" \
    --create-namespace --namespace flux-system --wait --timeout 5m >"$work/operator.log" 2>&1
  apply_manifest "$instance"
  "${kube[@]}" -n flux-system wait fluxinstance/flux --for=condition=Ready --timeout=5m
  "${kube[@]}" -n flux-system get fluxinstance/flux --request-timeout=15s -o json |
    jq -e --arg version "v$version" '
      .spec.sync == null and (.status.lastAppliedRevision | startswith($version + "@"))
    ' >/dev/null
fi

# The full fresh rehearsal lets the candidate Flux stages create these objects.
if [[ $mode == prepare ]]; then
  "${kube[@]}" get helmreleases.helm.toolkit.fluxcd.io --all-namespaces --request-timeout=15s -o json |
    jq -e '.items == []' >/dev/null
  "${kube[@]}" get storageclasses.storage.k8s.io --request-timeout=15s -o json |
    jq -e 'all(.items[]; .metadata.name | IN("longhorn-v2", "email-encrypted-v2") | not)' >/dev/null
  exit 0
fi
if [[ $mode == standalone ]]; then
  apply_manifest "$work/bootstrap.yaml"
  apply_manifest "$work/controllers.yaml"
fi
yq -Nr 'select(.kind == "HelmRelease") | [.metadata.namespace, .metadata.name] | @tsv' \
  "$work/controllers.yaml" >"$work/controllers.tsv"
while IFS=$'\t' read -r namespace release; do
  "${kube[@]}" -n "$namespace" wait "helmrelease/$release" --for=condition=Ready --timeout=12m
done <"$work/controllers.tsv"
if [[ $mode == standalone ]]; then
  apply_manifest "$work/storage.yaml"
fi

for attempt in {1..18}; do
  if "${kube[@]}" -n longhorn-system get nodes.longhorn.io --request-timeout=15s -o json |
    jq -e --arg name "$cluster_name" '
      def ready: any(.conditions[]?; .type == "Ready" and .status == "True");
      def schedulable: any(.conditions[]?; .type == "Schedulable" and .status == "True");
      [.items[] | select(.metadata.name | startswith($name + "-worker-"))] as $workers |
      ($workers | map(.metadata.name) | sort) == [$name+"-worker-1", $name+"-worker-2", $name+"-worker-3"] and
      all($workers[];
        .spec.allowScheduling == true and (.spec.disks | keys) == ["longhorn-v2"] and
        (.spec.disks["longhorn-v2"] | .allowScheduling == true and .path == "/dev/mapper/luks2-r-longhorn"
          and .diskType == "block" and .diskDriver == "aio") and
        (.status | ready) and (.status.diskStatus["longhorn-v2"] | ready and schedulable and (.diskUUID | length > 0))
      ) and ($workers | map(.status.diskStatus["longhorn-v2"].diskUUID) | unique | length) == 3
    ' >/dev/null; then
    jq --arg version "$version" '. + {fluxVersion: $version, schedulableLonghornV2Disks: 3}' \
      <<<"$identity" >"$work/infrastructure.json"
    echo 'Verified the pinned Flux distribution and three encrypted Longhorn V2 disks on Stage.'
    exit 0
  fi
  if ((attempt < 18)); then sleep 10; fi
done
echo 'Three schedulable Longhorn V2 disks did not become ready on Stage.' >&2
exit 1
