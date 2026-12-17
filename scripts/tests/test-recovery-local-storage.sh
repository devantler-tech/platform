#!/usr/bin/env bash
# Offline native API fixtures. No client reaches a cluster or a provider.
set -euo pipefail
umask 077
[[ $# == 4 ]] || exit 2
original_trust=$1 original_candidate=$2 signer=$3 volatile=$4
root=$(CDPATH='' cd -- "${BASH_SOURCE[0]%/*}/../.." && pwd -P)
runtime=${RECOVERY_TEST_RUNTIME_ROOT:-$root}
temp=$(mktemp -d)
private=$(mktemp -d "$volatile/storage-test.XXXXXXXX")
trap 'rm -rf -- "$temp" "$private"' EXIT
trap 'printf "Recovery storage fixture failed at line %s\n" "$LINENO" >&2' ERR
mkdir -- "$temp/bin" "$temp/candidate" "$temp/trust" "$temp/native"
tool="$runtime/scripts/recovery-local-storage.sh"
digest() {
  local result
  result=$(sha256sum <"$1")
  printf '%s\n' "${result%% *}"
}
{
  jq -ncjS '
    {schema:1,target_id:"dr-storage",node_name:"dr-storage-worker-1",node_uid:"12345678-4321-4321-4321-1234567890ab",
     node_ip:"10.77.0.10",disk_by_id:"/dev/disk/by-id/fixture-dedicated-disk",
     openbao_gib:4,mail_gib:32,
     openbao_image:("mirror.example.invalid/dr/openbao@sha256:"+("a"*64)),
     mail_image:("mirror.example.invalid/dr/stalwart@sha256:"+("b"*64))}
  '
} >"$temp/plan.json"
plan="$temp/plan.json"
bash "$tool" render "$plan" >"$temp/rendered.json"
bash "$tool" render "$plan" | cmp -s -- "$temp/rendered.json" -
jq -e --arg selector "!system_disk && '/dev/disk/by-id/fixture-dedicated-disk' in disk.symlinks" '
  [.talos[].name]==["openbao-recovery","mail-recovery"] and
  all(.talos[]; .encryption=={provider:"luks2",keys:[{slot:0,nodeID:{},lockToState:true}]} and .filesystem=={type:"xfs"} and
    .provisioning.diskSelector.match==$selector and
    .provisioning.grow==false and .provisioning.minSize==.provisioning.maxSize) and
  ([.kubernetes.items[]|select(.kind=="PersistentVolume")] |
    length==2 and all(.[]; .spec.persistentVolumeReclaimPolicy=="Retain" and
      .spec.local.path==("/var/mnt/"+.spec.claimRef.namespace) and
      .spec.nodeAffinity.required.nodeSelectorTerms[0].matchExpressions[0].values==["dr-storage-worker-1"]))
' "$temp/rendered.json" >/dev/null
jq -cjS '.node_name="production-worker-1"' "$plan" >"$temp/other-plan.json"
if bash "$tool" render "$temp/other-plan.json" >"$temp/refused"; then exit 1; fi
[[ $(<"$temp/refused") == 'RECOVERY_STORAGE=REFUSED stage=inputs' ]]

jq -ncjS '
  {schema:1,target_id:"dr-storage",endpoint:"https://10.77.0.9:6443",kube_system_uid:"a2345678-4321-4321-4321-1234567890ab",ca_pem:"Zml4dHVyZQ=="}
' >"$temp/target.json"
printf 'synthetic read-only credential\n' >"$private/kubeconfig"
printf '%s\n' '{"context":"dr-storage","contexts":{"dr-storage":{"endpoints":["10.77.0.10"],"ca":"Zml4dHVyZQ==","crt":"synthetic","key":"synthetic"}}}' \
  >"$private/talosconfig"
cat >"$temp/bin/kubectl" <<'BASH'
#!/usr/bin/env bash
set -euo pipefail
[[ "$1" == --kubeconfig && $(stat -f -c '%T' "$2") == tmpfs && "$3" == --request-timeout=12s && ! -v KUBECONFIG ]]
fixture="${BASH_SOURCE[0]%/*}/../native"
shift 3
case "$*" in
  'config view --minify --raw -o json'|'config view --minify --raw --flatten -o json') kind=client ;;
  'get namespace kube-system -o json') kind=system-namespace ;;
  'get node dr-storage-worker-1 -o json') kind=node ;;
  'get storageclass platform-recovery-local -o json') kind=storage-class ;;
  'get persistentvolume dr-openbao-recovery -o json') kind=openbao-pv ;;
  'get persistentvolume dr-mail-recovery -o json') kind=mail-pv ;;
  '-n openbao-recovery get persistentvolumeclaim openbao-data -o json') kind=openbao-pvc ;;
  '-n mail-recovery get persistentvolumeclaim mail-data -o json') kind=mail-pvc ;;
  '-n openbao-recovery get pods,services -o json'|'-n mail-recovery get pods,services -o json') kind=empty ;;
  'get '*' --ignore-not-found -o json')
    if [[ -e "$fixture/occupied-claims" ]]; then printf '%s\n' '{"kind":"ExistingObject"}'; fi
    exit ;;
  'create -f '*' -o json')
    [[ -s "$fixture/talos-writes" && ! -e "$fixture/claims-created" ]]
    jq -e --slurpfile expected "$fixture/../rendered.json" '.==$expected[0].kubernetes' "$3" >/dev/null
    printf '%s\n' create >>"$fixture/kube-writes"
    [[ ! -e "$fixture/interrupt-create" ]] || exit 1
    touch "$fixture/claims-created"
    exit ;;
  '-n '*'-recovery wait --for=jsonpath={.status.phase}=Bound --timeout=12s pvc/'*'-data -o json')
    [[ -e "$fixture/claims-created" ]]
    exit ;;
  *) exit 2 ;;
esac
if [[ -f "$fixture/managed" && ( "$kind" == storage-class || "$kind" == *-pv || "$kind" == *-pvc ) ]]; then
  [[ -e "$fixture/claims-created" ]]
fi
cat "$fixture/$kind.json"
BASH
cat >"$temp/bin/talosctl" <<'BASH'
#!/usr/bin/env bash
set -euo pipefail
[[ "$1" == --talosconfig && $(stat -f -c '%T' "$2") == tmpfs &&
   "${*:3:6}" == '--context dr-storage --endpoints 10.77.0.10 --nodes 10.77.0.10' && ! -v TALOSCONFIG ]]
fixture="${BASH_SOURCE[0]%/*}/../native"
case "${*:9}" in
  'get systeminformation systeminformation -o json') kind=system-information ;;
  'get systemdisk system-disk -o json') kind=system-disk ;;
  'get disks -o json') kind=disk ;;
  'get mountstatus -o json') kind=mounts ;;
  'get volumestatus u-openbao-recovery -o json') kind=openbao-status ;;
  'get volumestatus u-mail-recovery -o json') kind=mail-status ;;
  'get discoveredvolumes -o json')
    cat "$fixture/discovered.json"
    if [[ -e "$fixture/partitioned" ]]; then
      printf '%s\n' '{"metadata":{"id":"vdb1"},"spec":{"type":"partition","dev_path":"/dev/vdb1","parent_dev_path":"/dev/vdb","parent":"vdb"}}'
    fi
    exit ;;
  'get volumeconfigs -o json')
    printf '%s\n' '{"metadata":{"id":"EPHEMERAL","type":"VolumeConfigs.block.talos.dev"}}'
    exit ;;
  'patch mc v1alpha1 --mode=no-reboot --patch @'*'/openbao-volume.yaml --patch @'*'/mail-volume.yaml')
    [[ ! -e "$fixture/talos-writes" ]]
    jq -se --slurpfile expected "$fixture/../rendered.json" '.==$expected[0].talos' \
      "${14#@}" "${16#@}" >/dev/null
    printf '%s\n' patch >>"$fixture/talos-writes"
    exit ;;
  'list /var/mnt/openbao-recovery --depth 1'|'list /var/mnt/mail-recovery --depth 1')
    printf '.\nNODE   NAME\n'
    if [[ -e "$fixture/nonempty" ]]; then printf '%s\n' 'existing-data'; fi
    exit ;;
  *) exit 2 ;;
esac
if [[ -f "$fixture/managed" && ( "$kind" == mounts || "$kind" == *-status ) ]]; then
  [[ -s "$fixture/talos-writes" ]]
fi
cat "$fixture/$kind.json"
BASH
cat >"$temp/bin/recovery-image-import" <<'BASH'
#!/usr/bin/env bash
set -euo pipefail
[[ $# == 9 && "$1" == import && "$RECOVERY_IMAGE_IMPORT_APPROVED" == yes &&
   $(stat -f -c '%T' "$HOME") == tmpfs && $(stat -f -c '%T' "$9") == tmpfs &&
   ! -v KUBECONFIG && ! -v TALOSCONFIG ]]
printf '%s\n' imported >>"$4/imports"
jq -nc --arg gen "$3" --slurpfile permit "$5" \
  '{generation_sha256:$gen,image_count:($permit[0].image_refs|length),status:"target_images_cached"}'
BASH
cp -L -- "$(type -P yq)" "$temp/bin/yq"
chmod 700 "$temp/bin/"*
cp -- "$original_trust/"{settings.json,signer.pem} "$temp/trust/"
jq -cjS --arg kubectl "$(digest "$temp/bin/kubectl")" --arg talosctl "$(digest "$temp/bin/talosctl")" \
  --arg importer "$(digest "$temp/bin/recovery-image-import")" --arg yq "$(digest "$temp/bin/yq")" '
  .artifacts |= (map(select((.name | IN("kubectl","talosctl","yq","mirror.example.invalid/dr/openbao","mirror.example.invalid/dr/stalwart"))|not)) +
    [{kind:"tool",name:"kubectl",sha256:$kubectl},{kind:"tool",name:"talosctl",sha256:$talosctl},{kind:"tool",name:"yq",sha256:$yq},
     {kind:"tool",name:"recovery-image-import",sha256:$importer},
     {kind:"image",name:"mirror.example.invalid/dr/openbao",sha256:("a"*64)},
     {kind:"image",name:"mirror.example.invalid/dr/stalwart",sha256:("b"*64)}])
' "$original_candidate/platform-artifacts.json" >"$temp/candidate/platform-artifacts.json"
jq -cjS --arg closure "$(digest "$temp/candidate/platform-artifacts.json")" '
  .platform.artifact_closure_sha256=$closure
' "$original_candidate/generation.json" >"$temp/candidate/generation.json"
generation=$(digest "$temp/candidate/generation.json")
openssl dgst -sha256 -sigopt rsa_padding_mode:pss -sigopt rsa_mgf1_md:sha256 -sigopt rsa_pss_saltlen:32 \
  -sign "$signer" -out "$temp/candidate/generation.sig" "$temp/candidate/generation.json"
jq -ncjS --arg manifest "$generation" --arg signer "$(digest "$temp/trust/signer.pem")" '
  {manifest_sha256:$manifest,signer_sha256:$signer}
' >"$temp/trust/checkpoint.json"

native="$temp/native"
jq -c '{clusters:[{cluster:{"certificate-authority-data":.ca_pem,server:.endpoint}}],
  users:[{user:{"client-certificate-data":"synthetic","client-key-data":"synthetic"}}]}' "$temp/target.json" >"$native/client.json"
jq -c '{kind:"Namespace",metadata:{uid:.kube_system_uid,name:"kube-system"},status:{phase:"Active"}}' \
  "$temp/target.json" >"$native/system-namespace.json"
jq -c '{kind:"Node",metadata:{name:.node_name,uid:.node_uid,labels:{"kubernetes.io/hostname":.node_name}},
  status:{addresses:[{type:"InternalIP",address:.node_ip}],conditions:[{type:"Ready",status:"True"}],
          nodeInfo:{operatingSystem:"linux",architecture:"amd64"}}}' "$plan" >"$native/node.json"
jq -c '.kubernetes.items[] | select(.kind=="StorageClass")' "$temp/rendered.json" >"$native/storage-class.json"
printf '%s\n' '{"items":[]}' >"$native/empty.json"
printf '%s\n' '{"metadata":{"id":"systeminformation","namespace":"hardware","phase":"running","type":"SystemInformations.hardware.talos.dev"},"spec":{"uuid":"818d0d80-f6b2-4893-9a65-3ceb11abb8d8"}}' >"$native/system-information.json"
printf '%s\n' '{"metadata":{"id":"system-disk","namespace":"runtime","phase":"running","type":"SystemDisks.block.talos.dev"},"spec":{"diskID":"vda","devPath":"/dev/vda"}}' >"$native/system-disk.json"
jq -c '{
  metadata:{id:"vdb",namespace:"runtime",phase:"running",type:"Disks.block.talos.dev"},
  spec:{dev_path:"/dev/vdb",readonly:false,cdrom:false,size:73014444032,symlinks:[.disk_by_id]}
}' "$plan" >"$native/disk.json"
printf '%s\n' '{"metadata":{"id":"vdb","namespace":"runtime","phase":"running","type":"DiscoveredVolumes.block.talos.dev"},"spec":{"type":"disk","dev_path":"/dev/vdb","name":""}}' \
  >"$native/discovered.json"
for app in openbao mail; do
  if [[ "$app" == openbao ]]; then id=1; else id=2; fi
  jq -c --arg app "$app" --arg id "$id" '
    .kubernetes.items[] | select(.kind=="PersistentVolumeClaim" and .metadata.name==($app+"-data")) |
    .metadata.uid=("b234567"+$id+"-4321-4321-4321-1234567890ab") | .status.phase="Bound"
  ' "$temp/rendered.json" >"$native/$app-pvc.json"
  jq -c --arg app "$app" --arg id "$id" --slurpfile c "$native/$app-pvc.json" '
    .kubernetes.items[] | select(.kind=="PersistentVolume" and .metadata.name==("dr-"+$app+"-recovery")) |
    .metadata.uid=("c234567"+$id+"-4321-4321-4321-1234567890ab") |
    .spec.claimRef.uid=$c[0].metadata.uid | .status.phase="Bound"
  ' "$temp/rendered.json" >"$native/$app-pv.json"
  jq -c --arg app "$app" --arg id "$id" '
    {metadata:{id:("u-"+$app+"-recovery"),namespace:"runtime",phase:"running",type:"VolumeStatuses.block.talos.dev"},
     spec:{phase:"ready",type:"partition",filesystem:"xfs",encryptionProvider:"luks2",
       encryptionLockedToState:true,configuredEncryptionKeys:["nodeID"],mountLocation:("/dev/dm-"+$id),
       location:("/dev/vdb"+$id),parentLocation:"/dev/vdb",partitionUUID:("d234567"+$id+"-4321-4321-4321-1234567890ab"),
       size:(.[$app+"_gib"]*1073741824)}}
  ' "$plan" >"$native/$app-status.json"
done
jq -cs '.[] | {
  metadata:{id:.metadata.id,namespace:"runtime",phase:"running",type:"MountStatuses.block.talos.dev"},
  spec:{spec:{volumeID:.metadata.id},target:("/var/mnt/"+(.metadata.id|ltrimstr("u-"))),
    source:.spec.mountLocation,filesystem:"xfs",encryptionProvider:"luks2",readOnly:false,detached:false}
}' "$native/openbao-status.json" "$native/mail-status.json" >"$native/mounts.json"

inspect() {
  PATH="$temp/bin:$PATH" env KUBECONFIG=synthetic-untrusted TALOSCONFIG=synthetic-untrusted bash "$tool" inspect "$plan" "$temp/target.json" \
    "$temp/trust" "$temp/candidate" "$generation" "$private/kubeconfig" "$private/talosconfig"
}
if ! awk 'NR > 1 {exit 1} END {if (NR == 0) exit 1}' /proc/swaps ||
  ! IFS= read -r core_pattern </proc/sys/kernel/core_pattern || [[ "$core_pattern" == '|'* ]]; then
  if inspect >"$temp/refused"; then exit 1; fi
  [[ $(<"$temp/refused") == 'RECOVERY_STORAGE=REFUSED stage=inputs' ]]
  printf '%s\n' 'Recovery storage refused credential handling with swap or a piped core collector.'
  exit
fi
response=$(inspect) || {
  printf '%s\n' "$response" >&2
  exit 1
}
jq -e --slurpfile plan "$plan" '
  keys==["mail","openbao"] and
  .openbao=={schema:1,target_id:"dr-storage",storage_class:"platform-recovery-local",volume:"dr-openbao-recovery",
    node:"dr-storage-worker-1",
    claim_uid:"b2345671-4321-4321-4321-1234567890ab",volume_uid:"c2345671-4321-4321-4321-1234567890ab",image:$plan[0].openbao_image} and
  .mail=={schema:2,target_id:"dr-storage",storage_class:"platform-recovery-local",volume:"dr-mail-recovery",
    node:"dr-storage-worker-1",
    claim_uid:"b2345672-4321-4321-4321-1234567890ab",volume_uid:"c2345672-4321-4321-4321-1234567890ab",image:$plan[0].mail_image,
    architecture:"amd64"}
' <<<"$response" >/dev/null
[[ $(inspect) == "$response" ]]
jq -c . <<<"$response" >"$temp/bindings.json"
jq -ne -L "$root/scripts" --slurpfile bindings "$temp/bindings.json" --slurpfile volume "$native/mail-pv.json" '
  include "recovery-local-storage";
  ($volume[0]|live_source($bindings[0].mail;"mail")) and
  ($volume[0]|.spec.nodeAffinity.required.nodeSelectorTerms[0].matchExpressions[0].values=["dr-storage-worker-2"]|
    live_source($bindings[0].mail;"mail")|not)
' >/dev/null
reject_change() {
  local file=$1 change=$2 stage=$3
  cp -- "$file" "$temp/retained.json"
  jq -c "$change" "$temp/retained.json" >"$file"
  if inspect >"$temp/refused"; then exit 1; fi
  [[ $(<"$temp/refused") == "RECOVERY_STORAGE=REFUSED stage=$stage" ]]
  mv -- "$temp/retained.json" "$file"
}
reject_change "$native/client.json" '.clusters[0].cluster.server="https://10.77.0.8:6443"' identity
reject_change "$private/talosconfig" '.contexts["dr-storage"]["proxy-url"]="https://example.invalid"' identity
reject_change "$native/node.json" '.metadata.uid="e2345671-4321-4321-4321-1234567890ab"' identity
reject_change "$native/system-disk.json" '.spec.devPath="/dev/vdb"' storage
reject_change "$native/openbao-status.json" '.spec.encryptionLockedToState=false' storage
reject_change "$native/mail-status.json" '.spec.mountLocation="/dev/dm-1"' storage
reject_change "$native/mounts.json" 'if .spec.target=="/var/mnt/mail-recovery" then .spec.source="/dev/vdb2" else . end' storage
reject_change "$native/mail-pv.json" '.spec.local.path="/var/mnt/unrelated"' storage
reject_change "$native/openbao-pvc.json" '.status.phase="Pending"' storage
touch "$native/nonempty"
if inspect >"$temp/refused"; then exit 1; fi
[[ $(<"$temp/refused") == 'RECOVERY_STORAGE=REFUSED stage=storage' ]]
printf '%s\n' 'Scoped recovery storage render, native encrypted mount proof and exact binding checks passed.'

runner="$temp/runner"
mkdir -p "$runner/state"
cp -- "$temp/target.json" "$runner/target.json"
openssl genpkey -algorithm RSA -pkeyopt rsa_keygen_bits:2048 -out "$temp/approver" 2>/dev/null
openssl pkey -in "$temp/approver" -pubout >"$runner/approver.pem"
jq -cjS --arg gen "$generation" --arg config "$(digest "$runner/target.json")" \
  --arg ca "$(digest "$temp/target.json")" --arg start "$(date -u -d '1 minute ago' +'%Y-%m-%dT%H:%M:%SZ')" \
  --arg end "$(date -u -d '10 minutes' +'%Y-%m-%dT%H:%M:%SZ')" '
  {schema:1,operation:"import_recovery_images",target_id,node_name,node_uid,node_ip,architecture:"amd64",
   generation_sha256:$gen,target_config_sha256:$config,talos_ca_sha256:$ca,not_before:$start,expires_at:$end,
   image_refs:([.openbao_image,.mail_image]|sort)}
' "$plan" >"$runner/images.json"
openssl dgst -sha256 -sigopt rsa_padding_mode:pss -sigopt rsa_mgf1_md:sha256 -sigopt rsa_pss_saltlen:32 \
  -sign "$temp/approver" -out "$runner/images.sig" "$runner/images.json"

stage_images() {
  PATH="$temp/bin:$PATH" env "RECOVERY_IMAGE_IMPORT_APPROVED=$1" KUBECONFIG=synthetic-untrusted TALOSCONFIG=synthetic-untrusted \
    bash "$runtime/scripts/stage-recovery-images.sh" "$temp/trust" "$temp/candidate" "$generation" \
    "$native" "$runner" "$private/kubeconfig" "$private/talosconfig"
}
if stage_images no >"$temp/refused"; then exit 1; fi
[[ $(<"$temp/refused") == 'RECOVERY_IMAGES=REFUSED stage=inputs' && ! -e "$native/imports" ]]
cp -- "$runner/images.sig" "$temp/images.sig"
printf 'invalid signature' >"$runner/images.sig"
if stage_images yes >"$temp/refused"; then exit 1; fi
[[ $(<"$temp/refused") == 'RECOVERY_IMAGES=REFUSED stage=approval' && ! -e "$native/imports" ]]
mv -- "$temp/images.sig" "$runner/images.sig"
permit_digest=$(digest "$runner/images.json")
node_uid=$(jq -er '.node_uid' "$runner/images.json")
receipt="$runner/state/image-cache/$node_uid-$permit_digest.json"
expected="{\"generation_sha256\":\"$generation\",\"image_count\":2,\"status\":\"target_images_cached\"}"
response=$(stage_images yes) || {
  printf '%s\n' "$response" >&2
  exit 1
}
[[ "$response" == "$expected" && $(wc -l <"$native/imports") -eq 1 ]]
[[ $(stat -c '%a' "$receipt") == 600 ]]
jq -e --arg pin "$permit_digest" --slurpfile permit "$runner/images.json" '
  .==($permit[0] | del(.operation,.node_ip,.talos_ca_sha256,.expires_at,.not_before) |
    .+{status:"target_images_cached",permit_sha256:$pin})
' "$receipt" >/dev/null
receipt_sha=$(digest "$receipt")
[[ $(stage_images yes) == "$expected" && $(digest "$receipt") == "$receipt_sha" && $(wc -l <"$native/imports") -eq 2 ]]
printf '%s\n' 'Authorized image staging, approval refusal and repeatable cache receipt checks passed.'

rm -- "$native/nonempty"
touch "$native/managed"
mkdir -- "$private/bootstrap-dr-storage" "$private/bootstrap-dr-storage/"{image-api,restore-api}
managed="$private/bootstrap-dr-storage"
cp -- "$temp/target.json" "$managed/target.json"
cp -- "$private/talosconfig" "$managed/image-api/talosconfig"
printf '%s\n' fixture >"$managed/restore-api/client.crt"
printf '%s\n' fixture >"$managed/restore-api/client.key"
jq -ncjS --arg parent "$private" '{schema:1,target_id:"dr-storage",volatile_parent:$parent}' >"$runner/settings.json"
cp -- "$plan" "$runner/storage-plan.json"
ca_pin=$(printf 'fixture' | sha256sum)
ca_pin=${ca_pin%% *}
jq -ncjS --arg ca "$ca_pin" --argjson deadline "$(date -u -d '45 minutes' +%s)" '
  {schema:1,target_id:"dr-storage",talos_ca_sha256:$ca,expires_at_epoch:$deadline}
' >"$managed/image-api/lease.json"
jq -cjS --arg ca "$ca_pin" --arg pin "$(digest "$plan")" '
  .schema=2 | .talos_ca_sha256=$ca | .storage_plan_sha256=$pin
' "$runner/images.json" >"$temp/managed-approval.json"
mv -- "$temp/managed-approval.json" "$runner/images.json"
openssl dgst -sha256 -sigopt rsa_padding_mode:pss -sigopt rsa_mgf1_md:sha256 -sigopt rsa_pss_saltlen:32 \
  -sign "$temp/approver" -out "$runner/images.sig" "$runner/images.json"
managed_stage() {
  PATH="$temp/bin:$PATH" env RECOVERY_IMAGE_IMPORT_APPROVED=yes KUBECONFIG=synthetic-untrusted TALOSCONFIG=synthetic-untrusted \
    bash "$runtime/scripts/stage-recovery-images.sh" "$temp/trust" "$temp/candidate" "$generation" \
    "$native" "$runner" --from-bootstrap
}
printf '\n' >>"$runner/storage-plan.json"
if managed_stage >"$temp/refused"; then exit 1; fi
[[ $(<"$temp/refused") == 'RECOVERY_IMAGES=REFUSED stage=approval' && ! -e "$native/talos-writes" &&
! -e "$native/kube-writes" && ! -e "$runner/state/storage" ]]
cp -- "$plan" "$runner/storage-plan.json"
cp -- "$native/system-information.json" "$temp/system-information.json"
jq -c '.spec.uuid="00000000-0000-0000-0000-000000000000"' "$temp/system-information.json" >"$native/system-information.json"
if managed_stage >"$temp/refused"; then exit 1; fi
[[ $(<"$temp/refused") == 'RECOVERY_IMAGES=REFUSED stage=storage' && ! -e "$native/talos-writes" &&
! -e "$native/kube-writes" && ! -e "$runner/state/storage" ]]
cp -- "$temp/system-information.json" "$native/system-information.json"
touch "$native/partitioned"
if managed_stage >"$temp/refused"; then exit 1; fi
[[ $(<"$temp/refused") == 'RECOVERY_IMAGES=REFUSED stage=storage' && ! -e "$native/talos-writes" &&
! -e "$native/kube-writes" && ! -e "$runner/state/storage" ]]
rm -- "$native/partitioned"
touch "$native/occupied-claims"
if managed_stage >"$temp/refused"; then exit 1; fi
[[ $(<"$temp/refused") == 'RECOVERY_IMAGES=REFUSED stage=storage' && ! -e "$native/talos-writes" &&
! -e "$native/kube-writes" && ! -e "$runner/state/storage" ]]
rm -- "$native/occupied-claims"
touch "$native/interrupt-create"
if managed_stage >"$temp/refused"; then exit 1; fi
[[ $(<"$temp/refused") == 'RECOVERY_IMAGES=REFUSED stage=storage_review' && -s "$runner/state/storage/claim.json" &&
! -e "$runner/state/storage/bindings.json" && -e "$managed/image-api/talosconfig" ]]
if managed_stage >"$temp/refused"; then exit 1; fi
[[ $(<"$temp/refused") == 'RECOVERY_IMAGES=REFUSED stage=storage_review' &&
$(wc -l <"$native/talos-writes") -eq 1 && $(wc -l <"$native/kube-writes") -eq 1 && $(wc -l <"$native/imports") -eq 2 ]]
touch "$native/claims-created"
[[ $(managed_stage) == "$expected" && ! -e "$managed/image-api/talosconfig" ]]
storage="$runner/state/storage/bindings.json"
jq -cjS . "$temp/bindings.json" | cmp -s -- "$storage" -
managed_receipt="$runner/state/image-cache/$node_uid-$(digest "$runner/images.json").json"
jq -e --arg storage "$(digest "$storage")" --arg plan "$(digest "$plan")" '
  .storage_bindings_sha256==$storage and .storage_plan_sha256==$plan
' "$managed_receipt" >/dev/null
[[ $(managed_stage) == "$expected" && $(wc -l <"$native/talos-writes") -eq 1 &&
$(wc -l <"$native/kube-writes") -eq 1 && $(wc -l <"$native/imports") -eq 3 ]]
printf '%s\n' 'Managed preparation refused occupied targets and read back completed bindings without repeating interrupted writes.'
