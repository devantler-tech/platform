#!/usr/bin/env bash
# Restore the admitted Raft snapshot on an approved private volume.
set +x
set -Eeuo pipefail
umask 077
export LC_ALL=C
exec 3>&1 2>/dev/null
stage=target
refuse() {
  printf 'RECOVERY_OPENBAO=REFUSED stage=%s\n' "$stage" >&3
  exit 1
}
trap refuse ERR
[[ $# == 8 || ($# == 9 && "$9" == --check) ]] || refuse
target=$1 generation=$2 candidate=$3 descriptor=$4 kubeconfig=$5 storage=$6 handoff=$7 output=$8
check_only=${9:-}
root=$(CDPATH='' cd -- "${BASH_SOURCE[0]%/*}" && pwd -P)
ns=openbao-recovery
[[ "$target" =~ ^dr-[a-z0-9][a-z0-9-]{0,62}$ && "$generation" =~ ^[a-f0-9]{64}$ &&
  "$kubeconfig" == /* && -f "$kubeconfig" && ! -L "$kubeconfig" && -O "$kubeconfig" &&
  $(stat -c '%a:%h' "$kubeconfig") == 600:1 && $(stat -f -c '%T' "$kubeconfig") == tmpfs ]] || refuse
expected_config=$(bash "$root/recovery-kubeconfig.sh" "$descriptor" worker)
[[ "$expected_config" == "$(<"$kubeconfig")" && $(jq -er '.target_id' "$descriptor") == "$target" ]] || refuse
digest() {
  local result
  result=$(sha256sum <"$1") || return
  printf '%s\n' "${result%% *}"
}
regular() { [[ -f "$1" && ! -L "$1" && -s "$1" && $(stat -c '%s' "$1") -le "$2" ]]; }
private() {
  [[ "$1" == /* && -d "$1" && ! -L "$1" && -O "$1" && $(stat -c '%a' "$1") == 700 &&
  $(stat -f -c '%T' "$1") == tmpfs ]]
}

stage=media
manifest="$candidate/generation.json"
catalog="$candidate/platform-artifacts.json"
archive="$candidate/openbao.snap"
regular "$manifest" 16384 && [[ $(digest "$manifest") == "$generation" ]] || refuse
regular "$catalog" 2097152 && [[ $(digest "$catalog") == "$(jq -er '.platform.artifact_closure_sha256' "$manifest")" ]] || refuse
snapshot_sha=$(jq -er '.snapshot.sha256 | select(test("\\A[a-f0-9]{64}\\z"))' "$manifest")
regular "$archive" 268435456 && [[ $(digest "$archive") == "$snapshot_sha" ]] || refuse
artifact() {
  jq -er --arg kind "$1" --arg name "$2" '
    [.artifacts[] | select(.kind==$kind and .name==$name)] |
    if length==1 then .[0].sha256 | select(test("\\A[a-f0-9]{64}\\z")) else error("missing artifact") end
  ' "$catalog"
}
tool() {
  local binary expected
  expected=$(artifact tool "$1") || return
  binary=$(type -P "$1") || return
  [[ "$binary" == /* && -x "$binary" ]] && regular "$binary" 134217728 &&
    [[ $(digest "$binary") == "$expected" ]] || return 1
  printf '%s\n' "$binary"
}
kubectl=$(tool kubectl)
bao=$(tool openbao-backup-recovery)
pinned=$("$bao" image </dev/null 3>&-)
[[ "$pinned" =~ ^quay\.io/openbao/openbao:v?([0-9]+\.[0-9]+\.[0-9]+)@(sha256:[a-f0-9]{64})$ ]] || refuse
version=${BASH_REMATCH[1]} image_digest=${BASH_REMATCH[2]}
[[ "$version" == "$(jq -er '.platform.openbao_version' "$manifest")" ]] || refuse

stage=storage
regular "$storage" 4096 || refuse
cmp -s "$storage" <(jq -cjS -s 'select(length==1)|.[0]' "$storage") || refuse
jq -e -L "$root" --arg target "$target" '
  include "recovery-local-storage";
  def uid: type=="string" and test("\\A[a-f0-9]{8}(-[a-f0-9]{4}){3}-[a-f0-9]{12}\\z");
  def name: type=="string" and test("\\A[a-z0-9]([a-z0-9.-]{0,251}[a-z0-9])?\\z");
  binding_keys(["claim_uid","image","schema","storage_class","target_id","volume","volume_uid"])
  and .schema==1 and .target_id==$target and (.claim_uid|uid) and (.volume_uid|uid) and
    (.volume|name) and (.storage_class|name) and (.image|type=="string")
' "$storage" >/dev/null || refuse
image=$(jq -er '.image' "$storage")
[[ "$image" =~ ^[a-z0-9]+([.-][a-z0-9]+)*(:[0-9]{1,5})?(/[a-z0-9]+([._-][a-z0-9]+)*)+@sha256:[a-f0-9]{64}$ &&
  "${image#*@}" == "$image_digest" ]] || refuse
[[ "sha256:$(artifact image "${image%@*}")" == "$image_digest" ]] || refuse
pull_policy=IfNotPresent
if [[ $(jq -er '.storage_class' "$storage") == platform-recovery-local ]] &&
  jq -e 'any(.artifacts[]; .kind=="tool" and .name=="recovery-image-import")' "$catalog" >/dev/null; then
  pull_policy=Never
fi
volume=$(jq -er '.volume' "$storage")
uid=$(jq -er '.kube_system_uid' "$descriptor")
api() { "$kubectl" --kubeconfig "$kubeconfig" --request-timeout=12s "$@" 3>&-; }
api get namespace kube-system -o json | jq -e --arg uid "$uid" '
  .kind=="Namespace" and .metadata.uid==$uid and .metadata.name=="kube-system" and .status.phase=="Active"
' >/dev/null || refuse
api -n "$ns" get persistentvolumeclaim openbao-data -o json | jq -e --slurpfile approved "$storage" '
  $approved[0] as $a |
  .kind=="PersistentVolumeClaim" and .metadata.name=="openbao-data" and .metadata.namespace=="openbao-recovery" and
  .metadata.uid==$a.claim_uid and .metadata.deletionTimestamp==null and .status.phase=="Bound" and
  .spec.volumeName==$a.volume and .spec.storageClassName==$a.storage_class and .spec.volumeMode=="Filesystem" and
  (.spec.accessModes==["ReadWriteOnce"] or .spec.accessModes==["ReadWriteOncePod"])
' >/dev/null || refuse
api get persistentvolume "$volume" -o json | jq -e -L "$root" --slurpfile approved "$storage" '
  include "recovery-local-storage";
  $approved[0] as $a |
  .kind=="PersistentVolume" and .metadata.name==$a.volume and .metadata.uid==$a.volume_uid and
  .metadata.deletionTimestamp==null and .status.phase=="Bound" and .spec.storageClassName==$a.storage_class and
  .spec.persistentVolumeReclaimPolicy=="Retain" and .spec.volumeMode=="Filesystem" and
  live_source($a;"openbao") and
  .spec.claimRef.name=="openbao-data" and .spec.claimRef.namespace=="openbao-recovery" and .spec.claimRef.uid==$a.claim_uid
' >/dev/null || refuse
api -n "$ns" get pods,services -o json | jq -e '.items==[]' >/dev/null || refuse
if [[ "$check_only" == --check ]]; then
  printf '%s\n' RECOVERY_OPENBAO=MEDIA_VERIFIED >&3
  exit
fi

stage=handoff
private "$handoff" || refuse
private "$output" || refuse
private "${TMPDIR:?}" || refuse
[[ ! -e "$output/kopia-password" && ! -L "$output/kopia-password" ]] || refuse
work=$(mktemp -d "$TMPDIR/openbao-stage.XXXXXXXX")
trap 'rm -rf -- "$work"' EXIT
trap 'exit 130' INT
trap 'exit 143' TERM
for file in root-token unseal-key; do
  input="$handoff/$file"
  regular "$input" 512 && [[ -O "$input" && $(stat -c '%a:%h' "$input") == 600:1 ]] || refuse
  install -m 600 -- "$input" "$work/$file" || refuse
done
printf '%s' "$snapshot_sha" >"$work/snapshot.sha256"

stage=pod
cat >"$work/network-policy.json" <<'JSON'
{"apiVersion":"networking.k8s.io/v1","kind":"NetworkPolicy",
 "metadata":{"name":"openbao-recovery-deny-all","namespace":"openbao-recovery"},
 "spec":{"podSelector":{},"policyTypes":["Ingress","Egress"],"ingress":[],"egress":[]}}
JSON
api create -f "$work/network-policy.json" >/dev/null || refuse
cat >"$work/server.hcl" <<'HCL'
disable_mlock = true
api_addr = "http://127.0.0.1:8200"
cluster_addr = "http://127.0.0.1:8201"
listener "tcp" {
  address = "127.0.0.1:8200"
  tls_disable = true
  max_request_size = 300000000
}
storage "raft" {
  path = "/openbao/data/raft"
  node_id = "isolated-restore-proof"
  performance_multiplier = 1
}
audit "file" {
  type = "file"
  path = "file/"
  options = {
    file_path = "/openbao/audit/audit.log"
  }
}
HCL
jq -nc --rawfile config "$work/server.hcl" '
  {apiVersion:"v1",kind:"ConfigMap",immutable:true,metadata:{name:"openbao-raft",namespace:"openbao-recovery"},
   data:{"server.hcl":$config}}
' | api create -f - >/dev/null || refuse
jq -nc --arg image "$image" --arg gen "$generation" --arg pull_policy "$pull_policy" '
  {apiVersion:"v1",kind:"Pod",metadata:{name:"openbao",namespace:"openbao-recovery",
    annotations:{"recovery.platform.devantler.tech/generation":$gen}},spec:{
    restartPolicy:"Never",enableServiceLinks:false,automountServiceAccountToken:false,
    securityContext:{runAsNonRoot:true,runAsUser:100,runAsGroup:1000,fsGroup:1000,seccompProfile:{type:"RuntimeDefault"}},
    containers:[{name:"openbao",image:$image,imagePullPolicy:$pull_policy,command:["/usr/bin/bao"],
      args:["server","-config=/recovery/server.hcl","-log-level=error"],
      env:[{name:"TMPDIR",value:"/openbao/data"}],
      securityContext:{allowPrivilegeEscalation:false,readOnlyRootFilesystem:true,capabilities:{drop:["ALL"]}},
      resources:{requests:{cpu:"100m",memory:"384Mi"},limits:{memory:"1Gi"}},
      volumeMounts:[{name:"config",mountPath:"/recovery",readOnly:true},{name:"data",mountPath:"/openbao/data"},
        {name:"data",mountPath:"/openbao/audit",subPath:"audit"}]}],
    volumes:[{name:"config",configMap:{name:"openbao-raft"}},
             {name:"data",persistentVolumeClaim:{claimName:"openbao-data"}}]}}
' >"$work/pod.json"
created=$(api create -f "$work/pod.json" -o json) || refuse
pod_uid=$(jq -er '.metadata.uid | select(test("\\A[a-f0-9]{8}(-[a-f0-9]{4}){3}-[a-f0-9]{12}\\z"))' <<<"$created")
"$kubectl" --kubeconfig "$kubeconfig" --request-timeout=150s -n "$ns" wait \
  --for=condition=Ready pod/openbao --timeout=120s >/dev/null 3>&- || refuse
api -n "$ns" get pod openbao -o json | jq -e --arg uid "$pod_uid" --slurpfile wanted "$work/pod.json" '
  $wanted[0] as $p |
  .metadata.uid==$uid and .metadata.name==$p.metadata.name and .metadata.namespace==$p.metadata.namespace and
  .metadata.annotations["recovery.platform.devantler.tech/generation"]==$p.metadata.annotations["recovery.platform.devantler.tech/generation"] and
  .metadata.deletionTimestamp==null and .status.phase=="Running" and
  .spec.enableServiceLinks==false and .spec.automountServiceAccountToken==false and (.spec.hostNetwork // false)==false and
  (.spec.initContainers // [])==[] and (.spec.ephemeralContainers // [])==[] and (.spec.containers|length)==1 and
  (.spec.containers[0] | .image==$p.spec.containers[0].image and .imagePullPolicy==$p.spec.containers[0].imagePullPolicy and
    .command==$p.spec.containers[0].command and .args==$p.spec.containers[0].args and .env==$p.spec.containers[0].env and
    (.envFrom // [])==[] and .volumeMounts==$p.spec.containers[0].volumeMounts) and
  ([.spec.volumes[]|select(.name=="data")|.persistentVolumeClaim.claimName]==["openbao-data"]) and
  ([.spec.volumes[]|select(.name=="config")|.configMap.name]==["openbao-raft"])
' >/dev/null || refuse
api -n "$ns" get networkpolicy openbao-recovery-deny-all -o json | jq -e --slurpfile expected "$work/network-policy.json" '
  .kind=="NetworkPolicy" and .metadata.name==$expected[0].metadata.name and
  .metadata.namespace==$expected[0].metadata.namespace and .metadata.deletionTimestamp==null and
  .spec.podSelector=={} and (.spec.policyTypes|sort)==["Egress","Ingress"] and
  (.spec.ingress // [])==[] and (.spec.egress // [])==[]
' >/dev/null || refuse
api -n "$ns" get configmap openbao-raft -o json | jq -e --rawfile config "$work/server.hcl" '
  .kind=="ConfigMap" and .metadata.name=="openbao-raft" and .metadata.namespace=="openbao-recovery" and
  .metadata.deletionTimestamp==null and .immutable==true and .data=={"server.hcl":$config}
' >/dev/null || refuse
stage=raft
result=$("$bao" recover-target-kopia-password "$descriptor" "$kubeconfig" "$pod_uid" "$work" "$archive" \
  "$output/kopia-password" </dev/null 3>&-) || refuse
[[ "$result" == OPENBAO_TARGET=RESTORED_KOPIA_CREDENTIAL && -s "$output/kopia-password" ]] || refuse
printf '%s\n' RECOVERY_OPENBAO=RESTORED >&3
