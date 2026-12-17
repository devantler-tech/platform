#!/usr/bin/env bash
# Render, verify, or prepare the encrypted local restore volumes.
set +x
set -Eeuo pipefail
umask 077
export LC_ALL=C
exec 3>&1 2>/dev/null
stage=inputs
refuse() {
  printf 'RECOVERY_STORAGE=REFUSED stage=%s\n' "$stage" >&3
  exit 1
}
trap refuse ERR
[[ ($# == 2 && "$1" == render) || ($# == 8 && "$1" == inspect) ||
  ($# == 10 && "$1" == prepare && ${RECOVERY_IMAGE_IMPORT_APPROVED:-} == yes) ]] || refuse
root=$(CDPATH='' cd -- "${BASH_SOURCE[0]%/*}" && pwd -P)
operation=$1 plan=$2
regular() { [[ -f "$1" && ! -L "$1" && -O "$1" && -s "$1" && $(stat -c '%s' "$1") -le "$2" ]]; }
private() { [[ "$1" == /* && -d "$1" && ! -L "$1" && -O "$1" && $(stat -c '%a' "$1") == 700 ]]; }
canonical() { cmp -s -- "$1" <(jq -cjS -s 'if length==1 then .[0] else error("invalid plan") end' "$1"); }
digest() {
  local result
  result=$(sha256sum <"$1") || return
  printf '%s\n' "${result%% *}"
}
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

if [[ "$operation" == prepare ]]; then
  stage=approval
  authorization=$9 state=${10}
  if ! private "$authorization" || ! private "$state"; then refuse; fi
  case $(stat -f -c '%T' "$state") in tmpfs | ramfs) refuse ;; esac
  for name in images.json:8192 images.sig:1024 approver.pem:8192 lease.json:2048; do
    regular "$authorization/${name%:*}" "${name#*:}" || refuse
    cp -- "$authorization/${name%:*}" "$workspace/"
  done
  permit="$workspace/images.json"
  if ! canonical "$permit" || ! canonical "$workspace/lease.json"; then refuse; fi
  signer=$(openssl pkey -pubin -in "$trust/signer.pem" -outform DER | sha256sum)
  approver=$(openssl pkey -pubin -in "$workspace/approver.pem" -outform DER | sha256sum)
  [[ "$signer" != "$approver" ]] || refuse
  openssl dgst -sha256 -sigopt rsa_padding_mode:pss -sigopt rsa_mgf1_md:sha256 -sigopt rsa_pss_saltlen:32 \
    -verify "$workspace/approver.pem" -signature "$workspace/images.sig" "$permit" >/dev/null || refuse
  jq -e --arg gen "$generation" --arg target "$(digest "$descriptor")" --arg storage "$(digest "$plan")" --slurpfile p "$plan" '
    keys==["architecture","expires_at","generation_sha256","image_refs","node_ip","node_name","node_uid","not_before",
      "operation","schema","storage_plan_sha256","talos_ca_sha256","target_config_sha256","target_id"] and
    .schema==2 and .operation=="import_recovery_images" and .generation_sha256==$gen and .target_config_sha256==$target and
    .storage_plan_sha256==$storage and .target_id==$p[0].target_id and .node_ip==$p[0].node_ip and
    .node_name==$p[0].node_name and .node_uid==$p[0].node_uid and
    (.image_refs==([$p[0].openbao_image,$p[0].mail_image]|unique) and (.image_refs|length)==2) and
    (.talos_ca_sha256|test("\\A[a-f0-9]{64}\\z"))
  ' "$permit" >/dev/null || refuse
  epoch() {
    local stamp result
    stamp=$(jq -er --arg key "$1" '.[$key] | select(test("\\A[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}Z\\z"))' "$permit") || return
    result=$(date -u -d "$stamp" +'%s %Y-%m-%dT%H:%M:%SZ') || return
    [[ "${result#* }" == "$stamp" ]] || return 1
    printf '%s\n' "${result%% *}"
  }
  start=$(epoch not_before)
  expires=$(epoch expires_at)
  lease_expires=$(jq -er --arg target "$target" --slurpfile permit "$permit" '
    select(.schema==1 and .target_id==$target and .talos_ca_sha256==$permit[0].talos_ca_sha256) |
    .expires_at_epoch | select(type=="number" and floor==. and .>0 and .<=9999999999)
  ' "$workspace/lease.json") || refuse
  ((expires - start <= 14400)) || refuse
  if ((lease_expires < expires)); then expires=$lease_expires; fi
  permitted() {
    local now
    now=$(date -u +%s) && ((start <= now && now < expires))
  }
  permitted || refuse
fi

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
if [[ "$operation" == prepare ]]; then
  ca_hash=$("${environment[@]}" "$yq" -o=json '.' "$talosconfig" </dev/null 3>&- |
    jq -er --arg target "$target" '.contexts[$target].ca' | base64 -d | sha256sum) || refuse
  [[ "${ca_hash%% *}" == "$(jq -er '.talos_ca_sha256' "$permit")" ]] || refuse
fi
# Compare the exact CA from the approved descriptor in a private pipe.
kube config view --minify --raw | jq -e --argjson target "$profile" '
  (.clusters|length)==1 and (.users|length)==1 and
  .clusters[0].cluster=={"certificate-authority-data":$target.ca_pem,server:$target.endpoint} and
  (.users[0].user|keys)==["client-certificate-data","client-key-data"]
' >/dev/null || refuse
read_target() {
  kube get namespace kube-system | one >"$workspace/system-namespace.json" || return
  kube get node "$node" | one >"$workspace/node.json" || return
  jq -en -L "$root" --slurpfile ns "$workspace/system-namespace.json" --slurpfile node "$workspace/node.json" \
    --slurpfile plan "$plan" --argjson target "$profile" '
    include "recovery-local-storage"; check_target($ns[0];$node[0];$plan[0];$target)
  ' >/dev/null || return
  if [[ "$operation" == prepare ]]; then
    jq -e --slurpfile permit "$permit" '.status.nodeInfo.architecture==$permit[0].architecture' \
      "$workspace/node.json" >/dev/null || return
  fi
}
read_target || refuse

stage=storage
read_disks() {
  talos get systemdisk system-disk -o json | one >"$workspace/system-disk.json" || return
  talos get disks -o json | jq -ces --arg link "$(jq -er '.disk_by_id' "$plan")" '
    map(select(.spec.symlinks | arrays | index($link))) |
    if length==1 then .[0] else error("ambiguous disk") end
  ' >"$workspace/disk.json"
}
read_mounts() {
  talos get mountstatus -o json | jq -cs '.' >"$workspace/mounts.json" || return
  for app in openbao mail; do
    talos get volumestatus "u-$app-recovery" -o json | one >"$workspace/$app-status.json" || return
  done
  jq -en -L "$root" --slurpfile model "$plan" --slurpfile disk "$workspace/disk.json" \
    --slurpfile mounts "$workspace/mounts.json" --slurpfile openbao "$workspace/openbao-status.json" \
    --slurpfile mail "$workspace/mail-status.json" '
    include "recovery-local-storage";
    check_volume("openbao";$model[0];$openbao[0];$disk[0];$mounts[0]) and
    check_volume("mail";$model[0];$mail[0];$disk[0];$mounts[0]) and
    $openbao[0].spec.partitionUUID!=$mail[0].spec.partitionUUID and
    $openbao[0].spec.mountLocation!=$mail[0].spec.mountLocation
  ' >/dev/null
}
if [[ "$operation" == prepare ]]; then
  journal="$state/storage"
  jq -cjS '{schema:1,target_id,generation_sha256,storage_plan_sha256,target_config_sha256}' "$permit" >"$workspace/claim.json"
  if [[ -e "$journal" || -L "$journal" ]]; then
    stage=review
    if ! private "$journal" || ! regular "$journal/claim.json" 2048 ||
      ! cmp -s -- "$journal/claim.json" "$workspace/claim.json"; then refuse; fi
  else
    stage=claims
    for pair in 'storageclass platform-recovery-local' 'namespace flux-system' 'namespace openbao-recovery' 'namespace mail-recovery' \
      'persistentvolume dr-openbao-recovery' 'persistentvolume dr-mail-recovery'; do
      read -r kind name <<<"$pair"
      absent=$(kube get "$kind" "$name" --ignore-not-found) || refuse
      [[ -z "$absent" ]] || refuse
    done
    jq -c -L "$root" 'include "recovery-local-storage"; render' "$plan" >"$workspace/rendered.json"
    jq -ce '.talos[0]' "$workspace/rendered.json" >"$workspace/openbao-volume.yaml"
    jq -ce '.talos[1]' "$workspace/rendered.json" >"$workspace/mail-volume.yaml"
    jq -ce '.kubernetes' "$workspace/rendered.json" >"$workspace/claims.json"
    stage=node_identity
    # Talos can partition the disk before its nodeID key handler rejects an invalid UUID.
    talos get systeminformation systeminformation -o json | one | jq -e -L "$root" '
      include "recovery-local-storage"; valid_node_identity
    ' >/dev/null || refuse
    stage=empty_disk
    read_disks || refuse
    talos get discoveredvolumes -o json | jq -cs '.' >"$workspace/discovered.json" || refuse
    talos get volumeconfigs -o json | jq -es '
      any(.[]; .metadata.type=="VolumeConfigs.block.talos.dev" and .metadata.id=="EPHEMERAL") and
      all(.[]; .metadata.id!="u-openbao-recovery" and .metadata.id!="u-mail-recovery")
    ' >/dev/null || refuse
    jq -en -L "$root" --slurpfile disk "$workspace/disk.json" --slurpfile system "$workspace/system-disk.json" \
      --slurpfile found "$workspace/discovered.json" --slurpfile model "$plan" '
      include "recovery-local-storage"; empty_disk($model[0];$disk[0];$system[0];$found[0])
    ' >/dev/null || refuse
    read_target || refuse
    permitted || refuse
    stage=review
    mkdir -- "$journal" || refuse
    cp -- "$workspace/claim.json" "$journal/claim.json"
    sync -f -- "$state"
    permitted || refuse
    talos patch mc v1alpha1 --mode=no-reboot --patch "@$workspace/openbao-volume.yaml" --patch "@$workspace/mail-volume.yaml" >/dev/null ||
      refuse
    ready=no
    for _ in {1..15}; do
      permitted || refuse
      if read_mounts; then
        ready=yes
        break
      fi
      sleep 2
    done
    [[ "$ready" == yes ]] || refuse
    read_target || refuse
    permitted || refuse
    kube create -f "$workspace/claims.json" >/dev/null || refuse
    for app in openbao mail; do
      permitted || refuse
      kube -n "$app-recovery" wait --for='jsonpath={.status.phase}=Bound' --timeout=12s "pvc/$app-data" >/dev/null ||
        refuse
    done
  fi
fi
read_disks || refuse
read_mounts || refuse
kube get storageclass platform-recovery-local | one >"$workspace/storage-class.json" || refuse
for name in openbao mail; do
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
if [[ "$operation" == prepare ]]; then read_target || refuse; fi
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
' >"$workspace/bindings.json" || refuse
if [[ "$operation" == prepare ]]; then
  stage=review
  if [[ -e "$journal/bindings.json" || -L "$journal/bindings.json" ]]; then
    if ! regular "$journal/bindings.json" 16384 ||
      ! cmp -s -- "$journal/bindings.json" "$workspace/bindings.json"; then refuse; fi
  else
    written=$(mktemp "$journal/.bindings.XXXXXXXX")
    cp -- "$workspace/bindings.json" "$written"
    mv -nT -- "$written" "$journal/bindings.json"
    [[ ! -e "$written" ]] || refuse
    sync -f -- "$journal"
  fi
fi
cat -- "$workspace/bindings.json" >&3
