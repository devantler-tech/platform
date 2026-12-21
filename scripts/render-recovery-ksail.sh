#!/usr/bin/env bash
# Render only the native configuration a cold recovery target needs.
set +x
set -Eeuo pipefail
umask 077
export LC_ALL=C
refuse() {
  printf '%s\n' 'RECOVERY_KSAIL=REFUSED' >&3
  exit 1
}
trap refuse ERR
exec 3>&2 2>/dev/null
[[ $# == 5 || $# == 6 ]] || refuse
source_bundle=$1 target=$2 cidr=$3 max_nodes=$4 output=$5 server_profile=${6:-production}
[[ "$target" =~ ^dr-[a-z0-9]([a-z0-9-]{0,40}[a-z0-9])?$ &&
  "$cidr" =~ ^10\.([1-9][0-9]{0,2})\.(0|[1-9][0-9]{0,2})\.0/24$ &&
  "$max_nodes" =~ ^([2-9]|10)$ ]] || refuse
[[ "$server_profile" == production || "$server_profile" == cpx32-cpx42 || "$server_profile" == cpx42-cpx42 ]] || refuse
# Keep the recovery network outside the current production range.
IFS='.' read -r _ second third _ <<<"$cidr"
((second <= 255 && third <= 255)) || refuse
[[ "$output" == /* && -d "$output" && ! -L "$output" && -O "$output" &&
  -f "$source_bundle" && ! -L "$source_bundle" ]] || refuse
shopt -s dotglob nullglob
contents=("$output"/*)
((${#contents[@]} == 0)) || refuse
shopt -u dotglob nullglob

list=$(tar -tf "$source_bundle")
read_member() {
  local member=$1
  awk -v file="$member" '$0 == file {n++} END {exit n != 1}' <<<"$list" || return 1
  tar -xOf "$source_bundle" -- "$member"
}

production=$(read_member ksail.prod.yaml | yq -o=json '.' -)
factory=$(read_member talos/factory-schematic.yaml | sha256sum)
schematic=${factory%% *}
[[ "$schematic" =~ ^[a-f0-9]{64}$ ]] || refuse

mkdir -- "$output/talos" "$output/talos/cluster" "$output/talos/workers"
# Reuse the storage and OS configuration. The private nodes use Talos ingress
# rules. No production public-network, DNS, WireGuard or OIDC patch
# enters the output directory.
patches=(
  cluster/disable-default-cni-and-kube-proxy.yaml
  cluster/enable-apparmor.yaml
  cluster/enable-audit-logging.yaml
  cluster/enable-pod-certificates.yaml
  cluster/enable-user-namespaces.yaml
  cluster/encrypt-ephemeral-volume.yaml
  cluster/encrypt-state-volume.yaml
  cluster/harden-kernel-sysctls.yaml
  cluster/rotate-server-certificates.yaml
  cluster/use-platform-hostname.yaml
  workers/enable-longhorn-v2.yaml
  workers/label-nodes.yaml
  workers/mount-longhorn-data.yaml
  workers/reserve-ephemeral-space.yaml
  workers/reserve-longhorn-data.yaml
)
for patch in "${patches[@]}"; do
  read_member "talos/$patch" >"$output/talos/$patch"
  [[ -s "$output/talos/$patch" ]] || refuse
done

jq -ceS --arg target "$target" --arg cidr "$cidr" --arg schematic "$schematic" --argjson limit "$max_nodes" \
  --arg profile "$server_profile" '
  def count: type=="number" and . == floor and . > 0;
  def version: type=="string" and test("\\Av[0-9]+\\.[0-9]+\\.[0-9]+\\z");
  def size: type=="string" and test("\\A(cx|cpx|ccx)[1-9][0-9]{1,3}\\z");
  .spec.cluster as $cluster | .spec.provider.hetzner as $hetzner
  | select(.apiVersion=="ksail.io/v1alpha1" and .kind=="Cluster"
    and $cluster.distribution=="Talos" and $cluster.provider=="Hetzner" and $cluster.cni=="Cilium"
    and ($cluster.controlPlanes|count) and ($cluster.workers|count)
    and ($cluster.controlPlanes + $cluster.workers <= $limit)
    and ($cluster.kubernetesVersion|version) and ($cluster.talos.version|version)
    and ($hetzner.controlPlaneServerType|size) and ($hetzner.workerServerType|size)
    and ($hetzner.location|IN("fsn1","nbg1","hel1")))
  | ($hetzner | if $profile=="production" then .
       elif $profile=="cpx32-cpx42" then
         select(.controlPlaneServerType=="cx33" and .workerServerType=="cx43") |
         .controlPlaneServerType="cpx32" | .workerServerType="cpx42"
       else
         select(.controlPlaneServerType=="cpx42" and .workerServerType=="cx43") |
         .workerServerType="cpx42"
       end) as $recovery
  | {apiVersion,kind,metadata:{name:$target},spec:{
      cluster:{
        provider:"Hetzner",distribution:"Talos",distributionConfig:"talos",
        connection:{context:("admin@"+$target),kubeconfig:"./kubeconfig",timeout:"25m"},
        controlPlanes:$cluster.controlPlanes,workers:$cluster.workers,
        kubernetesVersion:$cluster.kubernetesVersion,talos:{version:$cluster.talos.version,schematicId:$schematic,config:"./talosconfig"},
        cni:"Cilium",gitOpsEngine:"None",loadBalancer:"Disabled",certManager:"Disabled",csi:"Disabled",
        metricsServer:"Disabled",policyEngine:"None",autoscaler:{node:{enabled:"Disabled"}}
      },
      provider:{hetzner:{
        controlPlaneServerType:$recovery.controlPlaneServerType,workerServerType:$recovery.workerServerType,
        location:$hetzner.location,serverLimit:$limit,networkCidr:$cidr,floatingIPEnabled:false,
        controlPlanePublicIPv4:false,controlPlanePublicIPv6:false,workerPublicIPv4:false,workerPublicIPv6:false,
        ingressFirewall:"Enabled",allowedCidrs:[$cidr],placementGroupStrategy:"Spread"
      }}
    }}' <<<"$production" >"$output/ksail.yaml" || refuse
printf '%s\n' RECOVERY_KSAIL=RENDERED_PRIVATE
