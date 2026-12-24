#!/usr/bin/env bash
set -euo pipefail

if [[ $# != 1 || ! $1 =~ ^(bootstrap|controllers|storage)$ ]]; then
  echo 'Usage: render-stage-rehearsal-storage.sh <bootstrap|controllers|storage>' >&2
  exit 1
fi

cd "$(dirname "${BASH_SOURCE[0]}")/.."
case "$1" in
  bootstrap)
    cat k8s/bases/bootstrap/priority-classes/hcloud-volume-workload.yaml
    exit
    ;;
  storage)
    yq eval '.' \
      k8s/providers/hetzner/infrastructure/controllers/longhorn/storage-class-longhorn-v2.yaml \
      k8s/bases/infrastructure/stalwart/encrypted-storage/storage-class-v2.yaml \
      k8s/providers/hetzner/infrastructure/volume-snapshot-classes/longhorn.yaml
    exit
    ;;
esac

umask 077
scratch=$(mktemp -d)
trap 'rm -rf -- "$scratch"' EXIT

kubectl kustomize k8s/providers/hetzner/infrastructure/controllers | yq eval '
  select(
    (.kind == "Namespace" and (.metadata.name | test("^(cert-manager|cnpg-system|longhorn-system|velero)$"))) or
    (.kind == "OCIRepository" and .metadata.name == "longhorn-platform") or
    (.kind == "HelmRepository" and (.metadata.name | test("^(cert-manager|cloudnative-pg|piraeus|vmware-tanzu)$"))) or
    (.kind == "HelmRelease" and
      (.metadata.name | test("^(cert-manager|cloudnative-pg|longhorn|plugin-barman-cloud|snapshot-controller|velero)$")))
  ) |
  (
    select(.kind == "HelmRelease" and .metadata.name == "velero") | .spec.values
  ) |= (
    del(.schedules, .nodeAgent.extraArgs, .nodeAgent.podLabels) |
    .configuration.backupStorageLocation = [] |
    .configuration.volumeSnapshotLocation = [] |
    .credentials = {"useSecret": false} |
    .backupsEnabled = false |
    .snapshotsEnabled = false
  )
' >"$scratch/controllers.yaml"

# Defaults in the checked-in releases apply to Stage. Keep process credentials
# out of Flux substitution, and register the R2 location separately at runtime.
env -i "$(command -v flux)" envsubst --strict <"$scratch/controllers.yaml" >"$scratch/rendered.yaml"
yq -N -o=json -I=0 '.' "$scratch/rendered.yaml" | jq -es '
  def identities($kind): [.[] | select(.kind == $kind) | .metadata.name] | sort;
  identities("Namespace") == ["cert-manager", "cnpg-system", "longhorn-system", "velero"] and
  identities("HelmRepository") == ["cert-manager", "cloudnative-pg", "piraeus", "vmware-tanzu"] and
  identities("OCIRepository") == ["longhorn-platform"] and
  identities("HelmRelease") == ["cert-manager", "cloudnative-pg", "longhorn", "plugin-barman-cloud", "snapshot-controller", "velero"] and
  all(.[] | select(.kind == "HelmRelease");
    (.spec.valuesFrom // []) == [] and
    (.spec.kubeConfig // null) == null and (.spec.targetNamespace // .metadata.namespace) == .metadata.namespace)
' >/dev/null
cat "$scratch/rendered.yaml"
