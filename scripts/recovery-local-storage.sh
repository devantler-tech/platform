#!/usr/bin/env bash
# Render a reviewable recovery storage plan or verify existing bindings using read-only APIs.
set +x
set -Eeuo pipefail
umask 077
export LC_ALL=C
exec 3>&1 2>/dev/null
stage=inputs
refuse() { printf 'RECOVERY_STORAGE=REFUSED stage=%s\n' "$stage" >&3; exit 1; }
trap refuse ERR
[[ ( $# == 2 && "$1" == render ) || ( $# == 8 && "$1" == inspect ) ]] || refuse
root=$(CDPATH='' cd -- "${BASH_SOURCE[0]%/*}" && pwd -P)
operation=$1 plan=$2
regular() { [[ -f "$1" && ! -L "$1" && -O "$1" && -s "$1" && $(stat -c '%s' "$1") -le "$2" ]]; }
private() { [[ "$1" == /* && -d "$1" && ! -L "$1" && -O "$1" && $(stat -c '%a' "$1") == 700 ]]; }
canonical() { cmp -s -- "$1" <(jq -cjS -s 'if length==1 then .[0] else error("invalid plan") end' "$1"); }
digest() { local result; result=$(sha256sum <"$1") || return; printf '%s\n' "${result%% *}"; }
regular "$plan" 4096 || refuse
canonical "$plan" || refuse
validated_plan=$(jq -cjeS -L "$root" 'include "recovery-local-storage"; select(valid_plan)' "$plan") ||
  refuse
if [[ "$operation" == render ]]; then
  jq -cS -L "$root" 'include "recovery-local-storage"; render' <<<"$validated_plan" >&3
  exit
fi

descriptor=$3 trust=$4 candidate=$5 generation=$6 kubeconfig=$7 talosconfig=$8
[[ "$generation" =~ ^[a-f0-9]{64}$ ]] || refuse
if ! regular "$descriptor" 8192 || ! canonical "$descriptor"; then refuse; fi
target=$(jq -er '.target_id' <<<"$validated_plan")
node=$(jq -er '.node_name' <<<"$validated_plan")
address=$(jq -er '.node_ip' <<<"$validated_plan")
profile=$(jq -ce --arg target "$target" --arg address "$address" -L "$root" '
  include "recovery-local-storage";
  select(keys==["ca_pem","endpoint","kube_system_uid","schema","target_id"] and
    .schema==1 and .target_id==$target and (.kube_system_uid|uid) and
    (.ca_pem|type=="string" and length>0) and
    (.endpoint|type=="string" and startswith("https://") and endswith(":6443"))) |
  (.endpoint | ltrimstr("https://") | rtrimstr(":6443")) as $endpoint |
  select(($endpoint | recovery_ip) and (($endpoint|split(".")[0:3])==($address|split(".")[0:3])) and
    $endpoint!=$address)
' "$descriptor") || refuse
for config in "$kubeconfig" "$talosconfig"; do
  regular "$config" 65536 && private "${config%/*}" &&
    [[ $(stat -c '%a:%h' "$config") == 600:1 && $(stat -f -c '%T' "$config") == tmpfs ]] || refuse
done
awk 'NR > 1 {exit 1} END {if (NR == 0) exit 1}' /proc/swaps || refuse
IFS= read -r core_pattern </proc/sys/kernel/core_pattern || refuse
[[ "$core_pattern" != '|'* ]] || refuse
ulimit -c 0 || refuse
workspace=$(mktemp -d "${kubeconfig%/*}/storage-check.XXXXXXXX")
trap 'rm -rf -- "$workspace"' EXIT
trap 'exit 130' INT
trap 'exit 143' TERM
mkdir -- "$workspace/home" "$workspace/tmp"
cp -- "$kubeconfig" "$workspace/kubeconfig"
cp -- "$talosconfig" "$workspace/talosconfig"
kubeconfig="$workspace/kubeconfig"
talosconfig="$workspace/talosconfig"
plan="$workspace/plan.json"
printf '%s' "$validated_plan" >"$plan"

stage=generation
bash "$root/recovery-capsule.sh" verify-control "$trust" "$candidate" "$generation" </dev/null >/dev/null 3>&- || refuse
if ! regular "$candidate/generation.json" 16384 || ! regular "$candidate/platform-artifacts.json" 2097152; then refuse; fi
cp -- "$candidate/generation.json" "$candidate/platform-artifacts.json" "$workspace/"
catalog="$workspace/platform-artifacts.json"
[[ $(digest "$workspace/generation.json") == "$generation" &&
   $(digest "$catalog") == "$(jq -er '.platform.artifact_closure_sha256' "$workspace/generation.json")" ]] || refuse
tool() {
  local binary pin
  binary=$(type -P "$1") || return
  pin=$(jq -er --arg name "$1" '
    [.artifacts[] | select(.kind=="tool" and .name==$name) | .sha256] |
    if length==1 then .[0] else error("required tool") end
  ' "$catalog") || return
  [[ "$binary" == /* && -f "$binary" && ! -L "$binary" && -x "$binary" &&
     $(stat -c '%s' "$binary") -le 134217728 && $(digest "$binary") == "$pin" ]] || return 1
  printf '%s\n' "$binary"
}
kubectl=$(tool kubectl) || refuse
talosctl=$(tool talosctl) || refuse
yq=$(tool yq) || refuse
jq -e --slurpfile closure "$catalog" '
  all([.openbao_image,.mail_image][]; split("@sha256:") as $image |
    any($closure[0].artifacts[]; .kind=="image" and .name==$image[0] and .sha256==$image[1]))
' "$plan" >/dev/null || refuse

environment=(env -i "PATH=$PATH" "HOME=$workspace/home" "TMPDIR=$workspace/tmp" LC_ALL=C)
kube() {
  "${environment[@]}" "$kubectl" --kubeconfig "$kubeconfig" --request-timeout=12s "$@" -o json </dev/null 3>&-
}
talos() {
  "${environment[@]}" timeout --kill-after=3s 12s "$talosctl" --talosconfig "$talosconfig" --context "$target" \
    --endpoints "$address" --nodes "$address" "$@" </dev/null 3>&-
}
one() { jq -ce -s 'if length==1 and (.[0]|type=="object") then .[0] else error("expected one resource") end'; }
stage=identity
# Require direct Talos certificate authentication, with no federation or proxy.
"${environment[@]}" "$yq" -o=json '.' "$talosconfig" </dev/null 3>&- |
  jq -es --arg target "$target" '
    length==1 and (.[0].contexts[$target] |
      type=="object" and (keys - ["ca","crt","endpoints","key","nodes"]|length==0) and
      all([.ca,.crt,.key][];type=="string" and length>0))
  ' >/dev/null || refuse
# Compare the exact CA from the approved descriptor in a private pipe.
kube config view --minify --raw | jq -e --argjson target "$profile" '
  (.clusters|length)==1 and (.users|length)==1 and
  .clusters[0].cluster=={"certificate-authority-data":$target.ca_pem,server:$target.endpoint} and
  (.users[0].user|keys)==["client-certificate-data","client-key-data"]
' >/dev/null || refuse
kube get namespace kube-system | one >"$workspace/system-namespace.json" || refuse
kube get node "$node" | one >"$workspace/node.json" || refuse
jq -en -L "$root" --slurpfile ns "$workspace/system-namespace.json" --slurpfile node "$workspace/node.json" \
  --slurpfile plan "$plan" --argjson target "$profile" '
  include "recovery-local-storage"; check_target($ns[0];$node[0];$plan[0];$target)
' >/dev/null || refuse

stage=storage
talos get systemdisk system-disk -o json | one >"$workspace/system-disk.json" || refuse
talos get disks -o json | jq -ces --arg link "$(jq -er '.disk_by_id' "$plan")" '
  map(select(.spec.symlinks | arrays | index($link))) |
  if length==1 then .[0] else error("ambiguous disk") end
' >"$workspace/disk.json" || refuse
talos get mountstatus -o json | jq -cs '.' >"$workspace/mounts.json" || refuse
kube get storageclass platform-recovery-local | one >"$workspace/storage-class.json" || refuse
for name in openbao mail; do
  talos get volumestatus "u-$name-recovery" -o json | one >"$workspace/$name-status.json" || refuse
  kube get persistentvolume "dr-$name-recovery" | one >"$workspace/$name-pv.json" || refuse
  kube -n "$name-recovery" get persistentvolumeclaim "$name-data" | one >"$workspace/$name-pvc.json" || refuse
  kube -n "$name-recovery" get pods,services | jq -e '.items==[]' >/dev/null || refuse
  talos list "/var/mnt/$name-recovery" --depth 1 | awk '
    NF==1 && $1=="." { roots++; next }
    NF==2 && $1=="NODE" && $2=="NAME" { headers++; next }
    { exit 1 }
    END { if (roots!=1 || headers!=1) exit 1 }
  ' || refuse
done
jq -ncjS -L "$root" --slurpfile plan "$plan" --slurpfile disk "$workspace/disk.json" \
  --slurpfile system "$workspace/system-disk.json" --slurpfile mounts "$workspace/mounts.json" \
  --slurpfile openbao "$workspace/openbao-status.json" --slurpfile mail "$workspace/mail-status.json" \
  --slurpfile openbao_pv "$workspace/openbao-pv.json" --slurpfile mail_pv "$workspace/mail-pv.json" \
  --slurpfile openbao_pvc "$workspace/openbao-pvc.json" --slurpfile mail_pvc "$workspace/mail-pvc.json" \
  --slurpfile class "$workspace/storage-class.json" --slurpfile node "$workspace/node.json" '
    include "recovery-local-storage";
    bindings($plan[0];$disk[0];$system[0];$mounts[0];$class[0];$node[0];
      {openbao:{status:$openbao[0],pv:$openbao_pv[0],pvc:$openbao_pvc[0]},
       mail:{status:$mail[0],pv:$mail_pv[0],pvc:$mail_pvc[0]}})
' >&3 || refuse
