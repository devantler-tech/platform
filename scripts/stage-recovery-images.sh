#!/usr/bin/env bash
# Authorized operator staging. The isolated Talos node receives a digest-verified OCI stream.
set +x
set -Eeuo pipefail
umask 077
export LC_ALL=C
exec 3>&1 2>/dev/null
stage=inputs
refuse() { printf 'RECOVERY_IMAGES=REFUSED stage=%s\n' "$stage" >&3; exit 1; }
trap refuse ERR
[[ $# == 7 && ${RECOVERY_IMAGE_IMPORT_APPROVED:-} == yes ]] || refuse
trust=$1 candidate=$2 generation=$3 media=$4 runner=$5 kubeconfig=$6 talosconfig=$7
[[ "$generation" =~ ^[a-f0-9]{64}$ ]] || refuse
root=$(CDPATH='' cd -- "${BASH_SOURCE[0]%/*}" && pwd -P)
state="$runner/state"
private() { [[ "$1" == /* && -d "$1" && ! -L "$1" && -O "$1" && $(stat -c '%a' "$1") == 700 ]]; }
regular() { [[ -f "$1" && ! -L "$1" && -O "$1" && -s "$1" && $(stat -c '%s' "$1") -le "$2" ]]; }
canonical() { cmp -s -- "$1" <(jq -cjS -s 'if length==1 then .[0] else error("invalid plan") end' "$1"); }
digest() { local result; result=$(sha256sum <"$1") || return; printf '%s\n' "${result%% *}"; }
if ! private "$runner" || ! private "$state" || ! private "$trust"; then refuse; fi
case $(stat -f -c '%T' "$state") in tmpfs | ramfs) refuse ;; esac
for config in "$kubeconfig" "$talosconfig"; do
  regular "$config" 65536 && private "${config%/*}" &&
    [[ $(stat -c '%a:%h' "$config") == 600:1 && $(stat -f -c '%T' "$config") == tmpfs ]] || refuse
done
awk 'NR > 1 {exit 1} END {if (NR == 0) exit 1}' /proc/swaps || refuse
IFS= read -r core_pattern </proc/sys/kernel/core_pattern || refuse
[[ "$core_pattern" != '|'* ]] || refuse
ulimit -c 0 || refuse

stage=lock
lock="$state/target.lock"
[[ ! -L "$lock" && ( ! -e "$lock" || ( -f "$lock" && -O "$lock" ) ) ]] || refuse
exec 9>>"$lock"
flock -n 9 || refuse

stage=media
result_dir="$state/image-cache"
if [[ ! -e "$result_dir" && ! -L "$result_dir" ]]; then mkdir -- "$result_dir"; fi
private "$result_dir" || refuse
workspace=$(mktemp -d "${kubeconfig%/*}/image-stage.XXXXXXXX")
trap 'rm -rf -- "$workspace"' EXIT
trap 'exit 130' INT
trap 'exit 143' TERM
mkdir -- "$workspace/home" "$workspace/tmp"
bash "$root/recovery-capsule.sh" verify-control "$trust" "$candidate" "$generation" </dev/null >/dev/null 3>&- 9>&- ||
  refuse
for name in generation.json:16384 platform-artifacts.json:2097152; do
  regular "$candidate/${name%:*}" "${name#*:}" || refuse
  cp -- "$candidate/${name%:*}" "$workspace/"
done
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
  [[ "$binary" == /* && -x "$binary" ]] && regular "$binary" 134217728 &&
    [[ $(digest "$binary") == "$pin" ]] || return 1
  printf '%s\n' "$binary"
}
kubectl=$(tool kubectl) || refuse
importer=$(tool recovery-image-import) || refuse

stage=approval
for entry in target.json:8192 images.json:8192 images.sig:1024 approver.pem:8192; do
  regular "$runner/${entry%:*}" "${entry#*:}" || refuse
  cp -- "$runner/${entry%:*}" "$workspace/"
done
regular "$trust/signer.pem" 8192 || refuse
cp -- "$trust/signer.pem" "$workspace/signer.pem"
cp -- "$kubeconfig" "$workspace/kubeconfig"
cp -- "$talosconfig" "$workspace/talosconfig"
plan="$workspace/images.json"
descriptor="$workspace/target.json"
if ! canonical "$plan" || ! canonical "$descriptor"; then refuse; fi
approver=$(openssl pkey -pubin -in "$workspace/approver.pem" -outform DER | sha256sum)
signer=$(openssl pkey -pubin -in "$workspace/signer.pem" -outform DER | sha256sum)
[[ "$approver" != "$signer" ]] || refuse
openssl dgst -sha256 -sigopt rsa_padding_mode:pss -sigopt rsa_mgf1_md:sha256 -sigopt rsa_pss_saltlen:32 \
  -verify "$workspace/approver.pem" -signature "$workspace/images.sig" "$plan" >/dev/null || refuse
descriptor_sha=$(digest "$descriptor")
jq -e -L "$root" --arg digest "$generation" --arg sha "$descriptor_sha" --slurpfile target "$descriptor" '
  include "recovery-local-storage";
  .node_ip as $address |
  ($target[0].endpoint | ltrimstr("https://") | rtrimstr(":6443")) as $control |
  .schema==1 and .operation=="import_recovery_images" and .generation_sha256==$digest and
  .target_config_sha256==$sha and .target_id==$target[0].target_id and $target[0].schema==1 and
  ($target[0].kube_system_uid|uid) and $target[0].endpoint==("https://"+$control+":6443") and
  ($control|recovery_ip) and ($address|recovery_ip) and
  (($control|split(".")[0:3])==($address|split(".")[0:3])) and
  (.node_uid|uid) and (.node_name|dns_label) and (.architecture|IN("amd64","arm64"))
' "$plan" >/dev/null || refuse
node=$(jq -er '.node_name' "$plan")
node_uid=$(jq -er '.node_uid' "$plan")
permit_sha=$(digest "$plan")

stage=target
environment=(env -i "PATH=$PATH" "HOME=$workspace/home" "TMPDIR=$workspace/tmp" LC_ALL=C)
kube() {
  "${environment[@]}" "$kubectl" --kubeconfig "$workspace/kubeconfig" --request-timeout=12s "$@" -o json \
    </dev/null 3>&- 9>&-
}
kube config view --minify --raw | jq -e --slurpfile target "$descriptor" '
  (.clusters|length)==1 and (.users|length)==1 and
  .clusters[0].cluster=={"certificate-authority-data":$target[0].ca_pem,server:$target[0].endpoint} and
  (.users[0].user|keys)==["client-certificate-data","client-key-data"]
' >/dev/null || refuse
kube get namespace kube-system >"$workspace/system.json"
kube get node "$node" >"$workspace/node.json"
jq -en -L "$root" --slurpfile ns "$workspace/system.json" --slurpfile node "$workspace/node.json" \
  --slurpfile permit "$plan" --slurpfile target "$descriptor" '
  include "recovery-local-storage";
  check_target($ns[0];$node[0];$permit[0];$target[0]) and
  $node[0].status.nodeInfo.architecture==$permit[0].architecture
' >/dev/null || refuse

stage=import
response=$("${environment[@]}" RECOVERY_IMAGE_IMPORT_APPROVED=yes "$importer" import "$workspace" "$generation" \
  "$media" "$plan" "$workspace/images.sig" "$workspace/approver.pem" "$workspace/signer.pem" "$workspace/talosconfig" \
  </dev/null 3>&- 9>&-) || refuse
jq -e --arg digest "$generation" --slurpfile plan "$plan" '
  .=={generation_sha256:$digest,image_count:($plan[0].image_refs|length),status:"target_images_cached"}
' <<<"$response" >/dev/null || refuse
stage=receipt
receipt=$(mktemp "$result_dir/.image-cache.XXXXXXXX")
jq -cjS --arg permit "$permit_sha" '
  {schema:1,status:"target_images_cached",permit_sha256:$permit,generation_sha256,target_config_sha256,
   target_id,node_uid,node_name,architecture,image_refs}
' "$plan" >"$receipt"
mv -fT -- "$receipt" "$result_dir/$node_uid-$permit_sha.json"
sync -f -- "$result_dir"
printf '%s\n' "$response" >&3
