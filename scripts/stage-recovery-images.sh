#!/usr/bin/env bash
# Authorized operator staging. The isolated Talos node receives a digest-verified OCI stream.
set +x
set -Eeuo pipefail
umask 077
export LC_ALL=C
exec 3>&1 2>/dev/null
stage=inputs
refuse() {
  printf 'RECOVERY_IMAGES=REFUSED stage=%s\n' "$stage" >&3
  exit 1
}
trap refuse ERR
[[ ($# == 6 || $# == 7) && ${RECOVERY_IMAGE_IMPORT_APPROVED:-} == yes ]] || refuse
trust=$1 candidate=$2 generation=$3 media=$4 runner=$5
[[ "$generation" =~ ^[a-f0-9]{64}$ ]] || refuse
root=$(CDPATH='' cd -- "${BASH_SOURCE[0]%/*}" && pwd -P)
state="$runner/state"
private() { [[ "$1" == /* && -d "$1" && ! -L "$1" && -O "$1" && $(stat -c '%a' "$1") == 700 ]]; }
regular() { [[ -f "$1" && ! -L "$1" && -O "$1" && -s "$1" && $(stat -c '%s' "$1") -le "$2" ]]; }
canonical() { cmp -s -- "$1" <(jq -cjS -s 'if length==1 then .[0] else error("invalid plan") end' "$1"); }
digest() {
  local result
  result=$(sha256sum <"$1") || return
  printf '%s\n' "${result%% *}"
}
if ! private "$runner" || ! private "$state" || ! private "$trust"; then refuse; fi
case $(stat -f -c '%T' "$state") in tmpfs | ramfs) refuse ;; esac
credential_file() {
  local config=$1
  regular "$config" 65536 && private "${config%/*}" &&
    [[ $(stat -c '%a:%h' "$config") == 600:1 && $(stat -f -c '%T' "$config") == tmpfs ]]
}
managed=no
if [[ $# == 6 && "$6" == --from-bootstrap ]]; then
  managed=yes
  if ! regular "$runner/settings.json" 2048 || ! canonical "$runner/settings.json"; then refuse; fi
  target=$(jq -er '.target_id | select(test("\\Adr-[a-z0-9]([a-z0-9-]{0,40}[a-z0-9])?\\z"))' "$runner/settings.json")
  parent=$(jq -er '.volatile_parent' "$runner/settings.json")
  staged="$parent/bootstrap-$target"
  image_api="$staged/image-api"
  for directory in "$parent" "$staged" "$image_api"; do
    private "$directory" && [[ $(stat -f -c '%T' "$directory") == tmpfs ]] || refuse
  done
  talosconfig="$image_api/talosconfig"
  descriptor_source="$staged/target.json"
  scratch="$image_api"
elif [[ $# == 7 ]]; then
  kubeconfig=$6 talosconfig=$7
  if ! credential_file "$kubeconfig" || ! credential_file "$talosconfig"; then refuse; fi
  descriptor_source="$runner/target.json"
  scratch="${kubeconfig%/*}"
else
  refuse
fi
scratch=${RECOVERY_REQUEST_WORK:-$scratch}
private "$scratch" && [[ $(stat -f -c '%T' "$scratch") == tmpfs ]] || refuse
awk 'NR > 1 {exit 1} END {if (NR == 0) exit 1}' /proc/swaps || refuse
IFS= read -r core_pattern </proc/sys/kernel/core_pattern || refuse
[[ "$core_pattern" != '|'* ]] || refuse
ulimit -c 0 || refuse

stage=lock
lock="$state/target.lock"
[[ ! -L "$lock" && (! -e "$lock" || (-f "$lock" && -O "$lock")) ]] || refuse
exec 9>>"$lock"
flock -n 9 || refuse

stage=media
result_dir="$state/image-cache"
if [[ ! -e "$result_dir" && ! -L "$result_dir" ]]; then mkdir -- "$result_dir"; fi
private "$result_dir" || refuse
workspace=$(mktemp -d "$scratch/image-stage.XXXXXXXX")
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
for entry in images.json:8192 images.sig:1024 approver.pem:8192; do
  regular "$runner/${entry%:*}" "${entry#*:}" || refuse
  cp -- "$runner/${entry%:*}" "$workspace/"
done
regular "$trust/signer.pem" 8192 || refuse
regular "$descriptor_source" 8192 || refuse
cp -- "$trust/signer.pem" "$workspace/signer.pem"
cp -- "$descriptor_source" "$workspace/target.json"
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
  ((.schema==1 and (has("storage_plan_sha256")|not)) or
   (.schema==2 and (.storage_plan_sha256|test("\\A[a-f0-9]{64}\\z")))) and
  .operation=="import_recovery_images" and .generation_sha256==$digest and
  .target_config_sha256==$sha and .target_id==$target[0].target_id and $target[0].schema==1 and
  ($target[0].kube_system_uid|uid) and $target[0].endpoint==("https://"+$control+":6443") and
  ($control|recovery_ip) and ($address|recovery_ip) and
  (($control|split(".")[0:3])==($address|split(".")[0:3])) and
  (.node_uid|uid) and (.node_name|dns_label) and (.architecture|IN("amd64","arm64"))
' "$plan" >/dev/null || refuse
node=$(jq -er '.node_name' "$plan")
node_uid=$(jq -er '.node_uid' "$plan")
permit_sha=$(digest "$plan")
receipt="$result_dir/$node_uid-$permit_sha.json"
schema=$(jq -er '.schema' "$plan")
storage_pin=
if [[ "$schema" == 2 ]]; then
  [[ "$managed" == yes ]] || refuse
  regular "$runner/storage-plan.json" 4096 || refuse
  cp -- "$runner/storage-plan.json" "$workspace/storage-plan.json"
  [[ $(digest "$workspace/storage-plan.json") == "$(jq -er '.storage_plan_sha256' "$plan")" ]] || refuse
  if private "$state/storage" && regular "$state/storage/bindings.json" 16384; then
    storage_pin=$(digest "$state/storage/bindings.json")
  fi
fi
render_receipt() {
  jq -cjS --arg permit "$permit_sha" --arg bindings "$storage_pin" '
    {schema:1,status:"target_images_cached",permit_sha256:$permit,generation_sha256,target_config_sha256,
     target_id,node_uid,node_name,architecture,image_refs} +
     (if .schema==2 then {storage_plan_sha256,storage_bindings_sha256:$bindings} else {} end)
  ' "$plan" >"$workspace/expected-receipt.json"
}
render_receipt

stage=target
environment=(env -i "PATH=$PATH" "HOME=$workspace/home" "TMPDIR=$workspace/tmp" LC_ALL=C)
flatten=()
if [[ "$managed" == yes ]]; then
  for name in client.crt client.key; do
    credential_file "$staged/restore-api/$name" || refuse
    cp -- "$staged/restore-api/$name" "$workspace/$name"
  done
  bash "$root/recovery-kubeconfig.sh" "$descriptor" worker >"$workspace/kubeconfig" </dev/null 3>&- 9>&-
  flatten=(--flatten)
else
  cp -- "$kubeconfig" "$workspace/kubeconfig"
fi
kube() {
  "${environment[@]}" "$kubectl" --kubeconfig "$workspace/kubeconfig" --request-timeout=12s "$@" -o json \
    </dev/null 3>&- 9>&-
}
kube config view --minify --raw "${flatten[@]}" | jq -e --slurpfile target "$descriptor" '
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

if [[ "$managed" == yes ]]; then
  stage=lease
  if [[ "$schema" != 2 || -n "$storage_pin" ]] &&
    regular "$receipt" 65536 && cmp -s -- "$receipt" "$workspace/expected-receipt.json"; then
    rm -f -- "$talosconfig"
    jq -nc --arg gen "$generation" --slurpfile plan "$plan" '
      {generation_sha256:$gen,image_count:($plan[0].image_refs|length),status:"target_images_cached"}' >&3
    exit 0
  fi
  lease_info="$image_api/lease.json"
  if ! regular "$lease_info" 2048 || ! canonical "$lease_info"; then refuse; fi
  expires=$(jq -er --arg name "$target" --slurpfile permit "$plan" '
    select(.schema==1 and .target_id==$name and .talos_ca_sha256==$permit[0].talos_ca_sha256) |
    .expires_at_epoch | select(type=="number" and floor==. and .>0 and .<=9999999999)
  ' "$lease_info") || refuse
  if ((expires <= $(date -u +%s))); then
    rm -f -- "$talosconfig"
    refuse
  fi
  credential_file "$talosconfig" || refuse
fi
cp -- "$talosconfig" "$workspace/talosconfig"
if [[ "$schema" == 2 ]]; then
  stage=storage
  cp -- "$lease_info" "$workspace/lease.json"
  kube config view --minify --raw --flatten >"$workspace/storage-kubeconfig" || refuse
  result=$(RECOVERY_IMAGE_IMPORT_APPROVED=yes bash "$root/recovery-local-storage.sh" prepare "$workspace/storage-plan.json" \
    "$descriptor" "$trust" "$candidate" "$generation" "$workspace/storage-kubeconfig" "$workspace/talosconfig" "$workspace" "$state" \
    </dev/null 3>&- 9>&-) || {
    if [[ "$result" == 'RECOVERY_STORAGE=REFUSED stage=review' ]]; then stage=storage_review; fi
    refuse
  }
  regular "$state/storage/bindings.json" 16384 && [[ "$result" == "$(<"$state/storage/bindings.json")" ]] || refuse
  storage_pin=$(digest "$state/storage/bindings.json")
  render_receipt
fi
stage=import
response=$("${environment[@]}" RECOVERY_IMAGE_IMPORT_APPROVED=yes "$importer" import "$workspace" "$generation" \
  "$media" "$plan" "$workspace/images.sig" "$workspace/approver.pem" "$workspace/signer.pem" "$workspace/talosconfig" \
  </dev/null 3>&- 9>&-) || refuse
jq -e --arg digest "$generation" --slurpfile plan "$plan" '
  .=={generation_sha256:$digest,image_count:($plan[0].image_refs|length),status:"target_images_cached"}
' <<<"$response" >/dev/null || refuse
stage=receipt
pending_receipt=$(mktemp "$result_dir/.image-cache.XXXXXXXX")
cp -- "$workspace/expected-receipt.json" "$pending_receipt"
mv -fT -- "$pending_receipt" "$receipt"
sync -f -- "$result_dir"
if [[ "$managed" == yes ]]; then rm -- "$talosconfig"; fi
printf '%s\n' "$response" >&3
