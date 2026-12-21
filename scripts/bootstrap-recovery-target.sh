#!/usr/bin/env bash
# Authorized native creation in a dedicated recovery project. Stdin is supplied by the
# runner's credential broker, and stdout is a typed receipt.
set +x
set -Eeuo pipefail
umask 077
export LC_ALL=C
exec 3>&1 2>/dev/null
report() { printf 'RECOVERY_BOOTSTRAP=%s\n' "$1" >&3; }
refuse() {
  report "$1"
  exit 1
}
trap 'refuse REFUSED' ERR
[[ $# == 6 && ${RECOVERY_HETZNER_CALLS_APPROVED:-} == yes ]] || refuse REFUSED
trust=$1 candidate=$2 cutoff=$3 media=$4 runner=$5 generation=$6
[[ "$generation" =~ ^[0-9a-f]{64}$ ]] || refuse REFUSED
script_dir=$(CDPATH='' cd -- "${BASH_SOURCE[0]%/*}" && pwd -P)

regular() { [[ -f "$1" && ! -L "$1" && -s "$1" && $(stat -c '%s' -- "$1") -le "$2" ]]; }
private() { [[ "$1" == /* && -d "$1" && ! -L "$1" && -O "$1" && $(stat -c '%a' -- "$1") == 700 ]]; }
hash() {
  local result
  result=$(sha256sum <"$1") || return
  printf '%s\n' "${result%% *}"
}
canonical() { cmp -s -- "$1" <(jq -cjS -s 'select(length==1) | .[0]' "$1"); }
epoch() {
  local parsed
  parsed=$(date -u -d "$1" +'%s %Y-%m-%dT%H:%M:%SZ') || return
  [[ "${parsed#* }" == "$1" ]] || return 1
  printf '%s\n' "${parsed%% *}"
}

private "$runner" || refuse REFUSED
private "$runner/state" || refuse REFUSED
private "$trust" || refuse REFUSED
case $(stat -f -c '%T' "$runner/state") in tmpfs | ramfs) refuse REFUSED ;; esac
regular "$runner/settings.json" 2048 || refuse REFUSED
canonical "$runner/settings.json" || refuse REFUSED
parent=$(jq -er '.volatile_parent' "$runner/settings.json")
scratch=${RECOVERY_REQUEST_WORK:-$parent}
target=$(jq -er '.target_id' "$runner/settings.json")
[[ "$target" =~ ^dr-[a-z0-9]([a-z0-9-]{0,40}[a-z0-9])?$ ]] || refuse REFUSED
private "$parent" && private "$scratch" && [[ $(stat -f -c '%T' "$parent") == tmpfs &&
$(stat -c '%d' "$scratch") == "$(stat -c '%d' "$parent")" ]] || refuse REFUSED
awk 'NR > 1 {exit 1} END {if (NR == 0) exit 1}' /proc/swaps || refuse REFUSED
IFS= read -r core_pattern </proc/sys/kernel/core_pattern || refuse REFUSED
[[ "$core_pattern" != '|'* ]] || refuse REFUSED
ulimit -c 0 || refuse REFUSED
workspace=$(mktemp -d "$scratch/.bootstrap.XXXXXXXX")
trap 'rm -rf -- "$workspace"' EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

for entry in bootstrap.json:4096 bootstrap.sig:1024 approver.pem:8192; do
  regular "$runner/${entry%:*}" "${entry#*:}" || refuse REFUSED
  cp -- "$runner/${entry%:*}" "$workspace/"
done
plan="$workspace/bootstrap.json"
canonical "$plan" || refuse REFUSED
approver=$(openssl pkey -pubin -in "$workspace/approver.pem" -outform DER | sha256sum)
signer=$(openssl pkey -pubin -in "$trust/signer.pem" -outform DER | sha256sum)
[[ "$approver" != "$signer" ]] || refuse REFUSED
openssl dgst -sha256 -sigopt rsa_padding_mode:pss -sigopt rsa_mgf1_md:sha256 -sigopt rsa_pss_saltlen:32 \
  -verify "$workspace/approver.pem" -signature "$workspace/bootstrap.sig" "$plan" >/dev/null || refuse REFUSED
jq -e --arg gen "$generation" --arg target "$target" '
  def id: type=="number" and . == floor and . > 0 and . < 9007199254740991;
  def link: type=="string" and test("\\A[a-z][a-z0-9-]{0,14}\\z");
  def private_ip: type=="string" and test("\\A10(\\.(0|[1-9][0-9]{0,2})){3}\\z") and
    (split(".")[1:] | map(tonumber) | all(.<256)) and
    (split(".")[-1] | tonumber | .>0 and .<255);
  def base_keys: ["expires_at","gateway","generation_sha256","image_id","max_nodes","network_cidr","network_id","not_before","operation","schema","target_id"];
  def routed_keys: (base_keys+["image_handoff","runner_ip","runner_link","talos_link"]|sort);
  ((.schema==1 and keys==base_keys) or
   (.schema==2 and keys==(base_keys+["image_handoff"]|sort) and .image_handoff==true) or
   (.schema==3 and (keys==routed_keys or
     (keys==((routed_keys+["server_profile"])|sort) and (.server_profile|IN("cpx32-cpx42","cpx42-cpx42")))) and
     .image_handoff==true and (.runner_ip|private_ip) and (.runner_link|link) and (.talos_link|link)))
    and .operation=="bootstrap_isolated" and .generation_sha256==$gen and .target_id==$target
    and (.image_id|id) and (.network_id|id) and (.max_nodes|id and .>=2 and .<=10)
    and (.network_cidr|type=="string") and (.gateway|type=="string")
' "$plan" >/dev/null || refuse REFUSED
start=$(epoch "$(jq -er '.not_before' "$plan")")
end=$(epoch "$(jq -er '.expires_at' "$plan")")
within_permit() {
  local now
  now=$(date -u +%s) && ((start <= now && now < end && end - start <= 14400))
}
within_permit || refuse REFUSED

state_root="$runner/state"
lock="$state_root/target.lock"
[[ ! -L "$lock" && (! -e "$lock" || (-f "$lock" && -O "$lock")) ]] || refuse REFUSED
exec 9>>"$lock"
flock -n 9 || refuse IN_PROGRESS
state="$state_root/bootstrap"
staged="$parent/bootstrap-$target"
plan_sha=$(hash "$plan")
if [[ -e "$state" || -L "$state" ]]; then
  if private "$state" && private "$staged" &&
    regular "$state/generation.sha256" 65 && [[ $(<"$state/generation.sha256") == "$generation" ]] &&
    regular "$state/plan.sha256" 65 && [[ $(<"$state/plan.sha256") == "$plan_sha" ]] &&
    regular "$state/target.sha256" 65 && regular "$staged/target.json" 8192 &&
    [[ $(hash "$staged/target.json") == "$(<"$state/target.sha256")" ]]; then
    report STAGED
    exit 0
  fi
  refuse REVIEW_REQUIRED
fi
[[ ! -e "$staged" && ! -L "$staged" ]] || refuse REVIEW_REQUIRED
bash "$script_dir/recovery-capsule.sh" preflight "$trust" "$candidate" "$cutoff" "$generation" "$media" \
  </dev/null >/dev/null 3>&- 9>&- || refuse REFUSED
inventory="$candidate/platform-artifacts.json"
[[ $(hash "$candidate/generation.json") == "$generation" &&
$(hash "$inventory") == "$(jq -er '.platform.artifact_closure_sha256' "$candidate/generation.json")" &&
$(hash "$media/platform-source.tar") == "$(jq -er '.source_bundle_sha256' "$inventory")" ]] || refuse REFUSED
tool() {
  local binary expected
  binary=$(type -P "$1") || return
  [[ "$binary" == /* && -f "$binary" && ! -L "$binary" && -x "$binary" ]] || return 1
  expected=$(jq -er --arg name "$1" '
    [.artifacts[] | select(.kind=="tool" and .name==$name)] |
    if length==1 then .[0].sha256 else error("missing tool") end
  ' "$inventory") || return
  [[ $(hash "$binary") == "$expected" ]] || return 1
  printf '%s\n' "$binary"
}
ksail=$(tool ksail)
hcloud=$(tool hcloud)
kubectl=$(tool kubectl)
verifier=$(tool verify-recovery-target)
if [[ ${RECOVERY_MANAGED_TOOLS:-no} == yes ]]; then tool yq >/dev/null || refuse REFUSED; fi
bootstrap_schema=$(jq -er '.schema' "$plan")
if [[ "$bootstrap_schema" != 1 ]]; then importer=$(tool recovery-image-import) || refuse REFUSED; fi
cidr=$(jq -er '.network_cidr' "$plan")
gateway=$(jq -er '.gateway' "$plan")
network=$(jq -er '.network_id' "$plan")
image=$(jq -er '.image_id' "$plan")
limit=$(jq -er '.max_nodes' "$plan")
server_profile=$(jq -er '.server_profile // "production"' "$plan")
mkdir -- "$workspace/cluster" "$workspace/home" "$workspace/tmp" "$workspace/staged"
bash "$script_dir/render-recovery-ksail.sh" "$media/platform-source.tar" "$target" "$cidr" "$limit" "$workspace/cluster" \
  "$server_profile" </dev/null >/dev/null 3>&- 9>&- || refuse REFUSED
prefix=${cidr%.0/24}
[[ "$gateway" == "$prefix".* && "${gateway##*.}" =~ ^[1-9][0-9]{0,2}$ ]] || refuse REFUSED
((${gateway##*.} < 255)) || refuse REFUSED
config="$workspace/cluster/ksail.yaml"
version=$(jq -er '.spec.cluster.talos.version' "$config")
schematic=$(jq -er '.spec.cluster.talos.schematicId' "$config")
control_planes=$(jq -er '.spec.cluster.controlPlanes' "$config")
workers=$(jq -er '.spec.cluster.workers' "$config")
control_plane_type=$(jq -er '.spec.provider.hetzner.controlPlaneServerType' "$config")
worker_type=$(jq -er '.spec.provider.hetzner.workerServerType' "$config")
cd -- "$workspace/cluster"
private_env=(env -i "PATH=$PATH" LC_ALL=C "HOME=$workspace/home" "TMPDIR=$workspace/tmp")

bootstrap_args=()
asset_count=$(jq -er '
  [.artifacts[] | select(
    (.kind=="chart" and (.name | IN("ksail-bootstrap-cilium.tgz","ksail-bootstrap-hcloud-ccm.tgz"))) or
    (.kind=="trust" and .name=="ksail-bootstrap-gateway-api.yaml"))] | length
' "$inventory") || refuse REFUSED
if [[ "$asset_count" != 0 ]]; then
  [[ "$asset_count" == 3 ]] || refuse REFUSED
  assets="$workspace/ksail-assets"
  mkdir -- "$assets"
  asset_pins=()
  for entry in chart:cilium.tgz:33554432 chart:hcloud-ccm.tgz:33554432 trust:gateway-api.yaml:10485760; do
    kind=${entry%%:*} suffix=${entry#*:}
    filename=${suffix%:*} limit_bytes=${suffix##*:}
    sha=$(jq -er --arg kind "$kind" --arg name "ksail-bootstrap-$filename" '
      [.artifacts[] | select(.kind==$kind and .name==$name) | .sha256] |
      if length==1 then .[0] | select(test("\\A[a-f0-9]{64}\\z")) else error("missing asset") end
    ' "$inventory") || refuse REFUSED
    blob="$media/blobs/sha256/$sha"
    regular "$blob" "$limit_bytes" || refuse REFUSED
    cp -- "$blob" "$assets/$filename"
    [[ $(hash "$assets/$filename") == "$sha" ]] || refuse REFUSED
    asset_pins+=(--bootstrap-asset-sha256 "$filename=$sha")
  done
  help=$("${private_env[@]}" "$ksail" cluster create --help </dev/null 3>&- 9>&-) || refuse REFUSED
  [[ "$help" == *--bootstrap-assets* && "$help" == *--bootstrap-asset-sha256* ]] || refuse REFUSED
  jq -ncjS --argjson network "$network" --argjson image "$image" --arg gateway "$gateway" '
    {schema:1,network_id:$network,image_id:$image,gateway:$gateway}
  ' >"$assets/hetzner-bootstrap.json" || refuse REFUSED
  binding_sha=$(hash "$assets/hetzner-bootstrap.json") || refuse REFUSED
  bootstrap_args=(--bootstrap-assets "$assets" "${asset_pins[@]}"
    --bootstrap-asset-sha256 "hetzner-bootstrap.json=$binding_sha")
fi
route_uses_runner_link() {
  ip -j -4 route get "$1" from "$runner_ip" |
    jq -e --arg target "$1" --arg source "$runner_ip" --arg link "$runner_link" '
      length==1 and (.[0] | .dst==$target and .from==$source and .dev==$link and (has("gateway")|not))
    ' >/dev/null
}
if [[ "$bootstrap_schema" == 3 ]]; then
  runner_ip=$(jq -er '.runner_ip' "$plan")
  runner_link=$(jq -er '.runner_link' "$plan")
  talos_link=$(jq -er '.talos_link' "$plan")
  [[ "$asset_count" == 3 && "$gateway" != "$prefix.1" && "$runner_ip" != "$prefix".* ]] || refuse REFUSED
  ip -j -details link show dev "$runner_link" |
    jq -e --arg link "$runner_link" '
      length==1 and (.[0] | .ifname==$link and .linkinfo.info_kind=="wireguard" and (.flags | index("UP")!=null))
    ' >/dev/null || refuse LINK_UNAVAILABLE
  ip -j -4 route show table main exact "$cidr" |
    jq -e --arg cidr "$cidr" --arg link "$runner_link" '
      length==1 and (.[0] | .dst==$cidr and .dev==$link and (has("gateway")|not))
    ' >/dev/null || refuse LINK_UNAVAILABLE
  route_uses_runner_link "$gateway" || refuse LINK_UNAVAILABLE
  ping -n -I "$runner_ip" -c 1 -W 2 "$gateway" >/dev/null || refuse LINK_UNAVAILABLE
  # In the guest, Hetzner's router is the first address of the network. The
  # provider route forwards from that router to the approved gateway server.
  # Keep the private DHCP lease when Talos leaves maintenance mode, with the
  # explicit recovery route preferred over any DHCP default route.
  jq -nr --arg cidr "$cidr" --arg router "$prefix.1" --arg name "$talos_link" '
    {machine:{kubelet:{nodeIP:{validSubnets:[$cidr]}}}},
    {apiVersion:"v1alpha1",kind:"LinkConfig",name:$name,routes:[{gateway:$router,metric:1024}]},
    {apiVersion:"v1alpha1",kind:"DHCPv4Config",name:$name,routeMetric:2048} |
    "---\n"+tojson
  ' >talos/cluster/zz-recovery-network.yaml || refuse REFUSED
fi
boot_plan=$(bash "$script_dir/recovery-boot-mirror.sh" "$candidate" "$media" "$generation" </dev/null 3>&- 9>&-) || refuse REFUSED
if [[ "$boot_plan" != null ]]; then
  [[ "$asset_count" == 3 ]] || refuse REFUSED
  talosctl=$(tool talosctl) || refuse REFUSED
  client_version=$("${private_env[@]}" "$talosctl" version --client --short </dev/null 3>&- 9>&-) || refuse REFUSED
  [[ "$client_version" == $'Client:\nTalos '"$version" ]] || refuse REFUSED
  kubernetes=$(jq -er '.spec.cluster.kubernetesVersion' "$config") || refuse REFUSED
  required=$("${private_env[@]}" "$talosctl" image k8s-bundle --k8s-version "$kubernetes" </dev/null 3>&- 9>&- |
    jq -Rsc 'split("\n")|map(select(length>0))|unique') || refuse REFUSED
  jq -e --argjson required "$required" '($required|length)>0 and ($required-.sources)==[]' <<<"$boot_plan" >/dev/null || refuse REFUSED
  # Apply the bounded set of generated Talos documents in the native render.
  jq -er '.patches[] | "---\n"+tojson' <<<"$boot_plan" >talos/cluster/zz-recovery-boot.yaml || refuse REFUSED
  observed=$(bash "$script_dir/recovery-boot-mirror.sh" "$candidate" "$media" "$generation" --probe \
    </dev/null 3>&- 9>&-) || refuse REFUSED
  [[ "$observed" == RECOVERY_BOOT_MIRROR=VERIFIED ]] || refuse REFUSED
fi

token='' read_status=0
IFS= read -r -d '' -n 66 -t 5 token || read_status=$?
pattern=$'^[A-Za-z0-9]{64}\n$'
[[ "$read_status" == 1 && "$token" =~ $pattern ]] || refuse REFUSED
with_token() {
  printf '%s' "$token" | "${private_env[@]}" bash -c '
    IFS= read -r HCLOUD_TOKEN || exit 1
    export HCLOUD_TOKEN
    exec "$@" </dev/null
  ' _ "$@" 3>&- 9>&-
}
provider_read() {
  local seconds
  seconds=$((end - $(date -u +%s)))
  ((seconds > 0)) || return 1
  with_token timeout --kill-after=1s "${seconds}s" "$hcloud" \
    --config "$workspace/home/hcloud.toml" --http-timeout 10s "$@"
}
selector="ksail.owned=true,ksail.cluster.name=$target"
within_permit || refuse REFUSED
provider_read network describe "$network" --output json |
  jq -e --argjson id "$network" --arg name "$target-network" --arg cidr "$cidr" --arg gateway "$gateway" '
    .id==$id and .name==$name and .ip_range==$cidr and .load_balancers==[]
    and .expose_routes_to_vswitch==false
    and (.subnets|length==1) and (.subnets[0]|.ip_range==$cidr and .type=="cloud" and .network_zone=="eu-central")
    and (.routes==[{destination:"0.0.0.0/0",gateway:$gateway}])
  ' >/dev/null || refuse REFUSED
if [[ "$asset_count" == 3 ]]; then
  provider_read image describe "$image" --output json |
    jq -e --argjson id "$image" --arg release "$version" --arg schematic "${schematic:0:63}" --arg target "$target" '
      .id==$id and .type=="snapshot" and .status=="available" and .architecture=="x86" and .protection.delete==true and
      .labels["ksail.io/talos-version"]==$release and .labels["ksail.io/talos-schematic"]==$schematic and
      .labels["ksail.io/cluster"]==$target
    ' >/dev/null || refuse REFUSED
else
  provider_read image list --type snapshot --selector "ksail.io/talos-version=$version,ksail.io/talos-schematic=${schematic:0:63},ksail.io/cluster=$target" --output json |
    jq -e --argjson id "$image" 'type=="array" and length==1 and .[0].id==$id and .[0].status=="available"
      and .[0].architecture=="x86" and .[0].protection.delete==true' >/dev/null || refuse REFUSED
fi
provider_read server list --selector "$selector" --output json | jq -e '.==[]' >/dev/null || refuse REVIEW_REQUIRED

# Reserve the native process's stop grace and time for a provider inventory read.
shutdown_seconds=20
create_deadline=$((end - shutdown_seconds - 15))

# Take the durable one-shot claim immediately before the first provider write.
within_permit || refuse REFUSED
((create_deadline > $(date -u +%s))) || refuse REFUSED
mkdir -- "$state" || refuse REVIEW_REQUIRED
trap 'refuse REVIEW_REQUIRED' ERR
printf '%s\n' "$generation" >"$state/generation.sha256"
printf '%s\n' "$plan_sha" >"$state/plan.sha256"
sync -f -- "$runner/state"
capture="${workspace}/cluster/kubeconfig"
remaining=$((create_deadline - $(date -u +%s)))
((remaining > 0)) || refuse REVIEW_REQUIRED
native_result=finished
if ! with_token timeout --kill-after="${shutdown_seconds}s" "${remaining}s" "$ksail" \
  --config "$config" cluster create --kubeconfig "$capture" "${bootstrap_args[@]}" >/dev/null; then
  native_result=failed
fi

# Keep only verified server identifiers in the private durable journal, even if
# native creation reports an error. This observation does not authorize deletion.
readback=$(provider_read server list --selector "$selector" --output json) || refuse REVIEW_REQUIRED
unset token
observed=$(date -u +'%Y-%m-%dT%H:%M:%SZ')
receipt=$(jq -cejS --arg target "$target" --arg generation "$generation" --arg permit "$plan_sha" \
  --arg result "$native_result" --arg at "$observed" --argjson net "$network" --argjson image "$image" \
  --argjson cp "$control_planes" --argjson worker "$workers" '
    def id: type=="number" and . == floor and . > 0 and . < 9007199254740991;
    select(type=="array" and length<=($cp+$worker)
      and ([.[].id]|length==(unique|length))
      and ([.[] | select(.labels["ksail.node.type"]=="controlplane")]|length<=$cp)
      and ([.[] | select(.labels["ksail.node.type"]=="worker")]|length<=$worker)
      and all(.[];
        (.id|id) and .image.id==$image and .labels["ksail.owned"]=="true"
        and .labels["ksail.cluster.name"]==$target
        and (.labels["ksail.node.type"]|IN("controlplane","worker"))
        and (.private_net|type=="array" and (map(.network)|IN([],[$net])))))
    | {schema:1,target_id:$target,generation_sha256:$generation,bootstrap_permit_sha256:$permit,
       network_id:$net,image_id:$image,native_result:$result,observed_at:$at,
       servers:(map({id,role:.labels["ksail.node.type"]})|sort_by(.id))}
  ' <<<"$readback") || refuse REVIEW_REQUIRED
receipt_tmp=$(mktemp "$state/.provider-servers.XXXXXXXX")
printf '%s\n' "$receipt" >"$receipt_tmp"
mv -T -- "$receipt_tmp" "$state/provider-servers.json"
sync -f -- "$state"
within_permit || refuse REVIEW_REQUIRED
[[ "$native_result" == finished ]] || refuse REVIEW_REQUIRED
jq -e --argjson net "$network" --argjson cp "$control_planes" --argjson worker "$workers" --argjson image "$image" \
  --arg cp_type "$control_plane_type" --arg worker_type "$worker_type" '
    type=="array" and length==($cp+$worker)
    and ([.[] | select(.labels["ksail.node.type"]=="controlplane")]|length==$cp)
    and ([.[] | select(.labels["ksail.node.type"]=="worker")]|length==$worker)
    and all(.[]; .status=="running" and .image.id==$image and ([.private_net[].network]==[$net]) and
      .server_type.name==(if .labels["ksail.node.type"]=="controlplane" then $cp_type else $worker_type end) and
      (.public_net |
        (.ipv4.ip | IN(null,"","0.0.0.0")) and (.ipv6.ip | IN(null,"","::/0","::")) and .floating_ips==[]))
  ' <<<"$readback" >/dev/null || refuse REVIEW_REQUIRED
if [[ "$bootstrap_schema" == 3 ]]; then
  node_ips=$(jq -er --arg prefix "$prefix." --arg gateway "$gateway" '
    [.[].private_net[0].ip] |
    select(length==(unique|length) and all(.[];
      type=="string" and .!=$gateway and startswith($prefix) and
      (ltrimstr($prefix)|test("\\A[1-9][0-9]{0,2}\\z") and (tonumber>1 and tonumber<255)))) | .[]
  ' <<<"$readback") || refuse REVIEW_REQUIRED
  while IFS= read -r node_ip; do
    route_uses_runner_link "$node_ip" || refuse REVIEW_REQUIRED
  done <<<"$node_ips"
fi
for asset in "$capture" "$workspace/cluster/talosconfig"; do
  regular "$asset" 65536 && [[ -O "$asset" && $(stat -c '%a:%h' -- "$asset") == 600:1 ]] || refuse REVIEW_REQUIRED
done

cluster=$("${private_env[@]}" "$kubectl" --kubeconfig "$capture" --context "admin@$target" config view --raw --minify -o json 3>&- 9>&- |
  jq -ce --arg context "admin@$target" --arg prefix "https://$prefix." '
    select(.["current-context"]==$context and (.clusters|length)==1 and (.users|length)==1 and
      (.users[0].user|keys)==["client-certificate-data","client-key-data"])
    | .clusters[0].cluster
    | select(keys==["certificate-authority-data","server"] and (.["certificate-authority-data"]|length>0) and
      (.server|startswith($prefix) and endswith(":6443") and
        (ltrimstr($prefix)|rtrimstr(":6443")|test("\\A([1-9][0-9]{0,2})\\z") and (tonumber < 255))))
  ') || refuse REVIEW_REQUIRED
if [[ "$bootstrap_schema" == 3 ]]; then
  endpoint=$(jq -er '.server' <<<"$cluster")
  jq -e --arg endpoint "$endpoint" '
    any(.[]; .labels["ksail.node.type"]=="controlplane" and ("https://"+.private_net[0].ip+":6443")==$endpoint)
  ' <<<"$readback" >/dev/null || refuse REVIEW_REQUIRED
  # A reachable control plane does not establish that the approved machines
  # joined and initialized. Bind the authenticated Node list to the fresh
  # provider inventory before issuing short-lived restore credentials.
  expected_nodes=$(jq -ce '
    map({provider_id:("hcloud://"+(.id|tostring)),private_ips:[.private_net[0].ip]}) | sort_by(.provider_id)
  ' <<<"$readback") || refuse REVIEW_REQUIRED
  within_permit || refuse REVIEW_REQUIRED
  "${private_env[@]}" "$kubectl" --kubeconfig "$capture" --context "admin@$target" --request-timeout=10s \
    get nodes -o json 3>&- 9>&- |
    jq -e --argjson expected "$expected_nodes" '
      (.kind|IN("List","NodeList")) and (.items|type=="array")
      and all(.items[];
        .metadata.deletionTimestamp==null
        and ([.status.conditions[] | select(.type=="Ready") | .status]==["True"])
        and all(.status.addresses[]; .type!="ExternalIP"))
      and (([.items[] | {
        provider_id:.spec.providerID,
        private_ips:([.status.addresses[] | select(.type=="InternalIP") | .address] | unique)
      }] | sort_by(.provider_id))==$expected)
    ' >/dev/null || refuse REVIEW_REQUIRED
fi
kube_uid=$("${private_env[@]}" "$kubectl" --kubeconfig "$capture" --context "admin@$target" --request-timeout=10s \
  get namespace kube-system -o json 3>&- 9>&- | jq -er '
    select(.kind=="Namespace" and .metadata.name=="kube-system" and .status.phase=="Active") |
    .metadata.uid | select(test("\\A[a-f0-9]{8}(-[a-f0-9]{4}){3}-[a-f0-9]{12}\\z"))
  ') || refuse REVIEW_REQUIRED
jq -cjS --arg target "$target" --arg uid "$kube_uid" '
  {schema:1,target_id:$target,endpoint:.server,kube_system_uid:$uid,ca_pem:.["certificate-authority-data"]}
' <<<"$cluster" >"$workspace/staged/target.json" || refuse REVIEW_REQUIRED
remaining=$((end - $(date -u +%s)))
((remaining > 0)) || refuse REVIEW_REQUIRED
credentials=$("${private_env[@]}" timeout --kill-after=10s "${remaining}s" \
  bash "$script_dir/issue-recovery-target-credentials.sh" "$kubectl" "$verifier" "$capture" "$target" "$workspace/staged" \
  </dev/null 3>&- 9>&-) || refuse REVIEW_REQUIRED
[[ "$credentials" == RECOVERY_CREDENTIALS=VERIFIED ]] || refuse REVIEW_REQUIRED
if [[ "$bootstrap_schema" != 1 ]]; then
  within_permit || refuse REVIEW_REQUIRED
  endpoint=$(jq -er '.server | ltrimstr("https://") | rtrimstr(":6443")' <<<"$cluster")
  image_api="$workspace/staged/image-api"
  mkdir -- "$image_api"
  issued=$("${private_env[@]}" "$importer" lease "$target" "$endpoint" "$workspace/cluster/talosconfig" "$image_api/talosconfig" \
    </dev/null 3>&- 9>&-) || refuse REVIEW_REQUIRED
  within_permit || refuse REVIEW_REQUIRED
  jq -cejS --arg name "$target" --argjson now "$(date -u +%s)" '
    select(keys==["expires_at_epoch","schema","talos_ca_sha256","target_id"] and
      .schema==1 and .target_id==$name and (.talos_ca_sha256|test("\\A[a-f0-9]{64}\\z")) and
      (.expires_at_epoch|type=="number" and floor==. and .>$now and .<=$now+2700))
  ' <<<"$issued" >"$image_api/lease.json" || refuse REVIEW_REQUIRED
  regular "$image_api/talosconfig" 65536 && [[ -O "$image_api/talosconfig" &&
    $(stat -c '%a:%h' "$image_api/talosconfig") == 600:1 ]] || refuse REVIEW_REQUIRED
fi
rm -- "$capture" "$workspace/cluster/talosconfig"
binding=$(hash "$workspace/staged/target.json")
# Persist the binding before publishing the volatile handoff. Replay can use
# the published handoff even if this worker never reports completion.
if [[ "$bootstrap_schema" != 1 ]]; then printf '%s\n' required >"$state/image-handoff"; fi
printf '%s\n' "$binding" >"$state/target.sha256"
sync -f -- "$runner/state"
mv -nT -- "$workspace/staged" "$staged"
[[ ! -d "$workspace/staged" ]] || refuse REVIEW_REQUIRED
report STAGED
