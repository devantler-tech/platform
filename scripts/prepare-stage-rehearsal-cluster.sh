#!/usr/bin/env bash
set -euo pipefail

if [[ $# != 2 || ! ${GITHUB_RUN_ID:-} =~ ^[1-9][0-9]{0,14}$ ||
  ! ${GITHUB_RUN_ATTEMPT:-} =~ ^[1-9][0-9]{0,5}$ ]]; then
  echo 'Usage: prepare-stage-rehearsal-cluster.sh <upgrade|fresh> <runner IPv4>' >&2
  exit 1
fi

case "$1" in
  upgrade) network_cidr=10.70.0.0/16 ;;
  fresh) network_cidr=10.71.0.0/16 ;;
  *)
    echo 'Unknown Stage rehearsal phase.' >&2
    exit 1
    ;;
esac
if ! jq --exit-status --null-input --arg ip "$2" '
  $ip | test("^[1-9][0-9]{0,2}(\\.(0|[1-9][0-9]{0,2})){3}$")
  and (split(".") | map(tonumber) | all(. <= 255))
  and (split(".")[0] | tonumber < 224)
' >/dev/null; then
  echo 'A single IPv4 address is required for the Stage API firewall.' >&2
  exit 1
fi

cluster_name="stage-recovery-$GITHUB_RUN_ID-$GITHUB_RUN_ATTEMPT-$1"
repo_root=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd -P)
runner_temp=$(cd -- "${RUNNER_TEMP:?RUNNER_TEMP must name the private runner temp directory}" && pwd -P)
umask 077
work_dir=$(mktemp -d "$runner_temp/$cluster_name.XXXXXXXX")
trap 'rm -rf -- "$work_dir"' EXIT

mkdir -p "$work_dir/talos/cluster" "$work_dir/talos/control-planes" "$work_dir/talos/workers" "$work_dir/k8s"
for patch in disable-default-cni encrypt-ephemeral-volume encrypt-state-volume keep-workload-isolation-off; do
  cp "$repo_root/talos/cluster/$patch.yaml" "$work_dir/talos/cluster/"
done
cp "$repo_root/talos/control-planes/disable-kube-proxy.yaml" "$work_dir/talos/control-planes/"
for patch in drop-generated-kubelet-document enable-longhorn-v2 label-nodes mount-longhorn-data reserve-ephemeral-space reserve-longhorn-data restore-kubelet-defaults; do
  cp "$repo_root/talos/workers/$patch.yaml" "$work_dir/talos/workers/"
done

STAGE_CLUSTER="$cluster_name" STAGE_DIR="$work_dir" STAGE_CIDR="$2/32" STAGE_NETWORK="$network_cidr" \
  yq eval --no-doc '
    {
      "apiVersion": .apiVersion,
      "kind": .kind,
      "metadata": {"name": strenv(STAGE_CLUSTER)},
      "spec": {
        "cluster": {
          "distribution": "Talos",
          "distributionConfig": "talos",
          "provider": "Hetzner",
          "cni": "Cilium",
          "controlPlanes": 1,
          "workers": 3,
          "loadBalancer": "Disabled",
          "gitOpsEngine": "None",
          "connection": {
            "context": ("admin@" + strenv(STAGE_CLUSTER)),
            "kubeconfig": (strenv(STAGE_DIR) + "/kubeconfig.yaml"),
            "timeout": "35m"
          },
          "kubernetesVersion": .spec.cluster.kubernetesVersion,
          "talos": (.spec.cluster.talos | pick(["version", "iso", "extensions"]))
        },
        "provider": {
          "hetzner": {
            "serverLimit": 5,
            "allowedCidrs": [strenv(STAGE_CIDR)],
            "ingressFirewall": "Enabled",
            "networkCidr": strenv(STAGE_NETWORK),
            "placementGroupStrategy": "None",
            "controlPlaneServerType": .spec.provider.hetzner.controlPlaneServerType,
            "workerServerType": .spec.provider.hetzner.workerServerType,
            "location": .spec.provider.hetzner.location,
            "fallbackLocations": .spec.provider.hetzner.fallbackLocations
          }
        },
        "workload": {"sourceDirectory": "k8s", "kustomizationFile": "kustomization.yaml"}
      }
    }
  ' "$repo_root/ksail.prod.yaml" >"$work_dir/ksail.yaml"

# Install the rehearsal's Flux source separately after verifying cluster ownership.
cat >"$work_dir/k8s/kustomization.yaml" <<'EOF'
---
apiVersion: kustomize.config.k8s.io/v1beta1
kind: Kustomization
resources: []
EOF

trap - EXIT
printf '%s\n' "$work_dir"
