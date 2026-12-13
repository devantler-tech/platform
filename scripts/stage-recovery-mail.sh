#!/usr/bin/env bash
# Stage the admitted Kopia backup on the isolated target. Only stdin carries the password.
set +x
set -Eeuo pipefail
umask 077
export LC_ALL=C
exec 3>&1 2>/dev/null
stage=inputs
refuse() {
  printf 'RECOVERY_MAIL=REFUSED stage=%s\n' "$stage" >&3
  exit 1
}
trap refuse ERR
[[ $# == 9 ]] || refuse
target=$1 generation=$2 candidate=$3 media=$4 descriptor=$5 kubeconfig=$6 storage=$7 authorization=$8 expiry=$9
root=$(CDPATH='' cd -- "${BASH_SOURCE[0]%/*}" && pwd -P)
namespace=mail-recovery
pod=recovery-mail
uid_pattern='^[a-f0-9]{8}(-[a-f0-9]{4}){3}-[a-f0-9]{12}$'
[[ "$target" =~ ^dr-[a-z0-9][a-z0-9-]{0,62}$ && "$generation" =~ ^[a-f0-9]{64}$ &&
  "$expiry" =~ ^[1-9][0-9]{0,10}$ &&
  "$kubeconfig" == /* && -f "$kubeconfig" && ! -L "$kubeconfig" && -O "$kubeconfig" &&
  $(stat -c '%a:%h' "$kubeconfig") == 600:1 && $(stat -f -c '%T' "$kubeconfig") == tmpfs ]] || refuse
[[ $(bash "$root/recovery-kubeconfig.sh" "$descriptor" worker) == "$(<"$kubeconfig")" &&
$(jq -er '.target_id' "$descriptor") == "$target" ]] || refuse
digest() {
  local result
  result=$(sha256sum <"$1") || return
  printf '%s\n' "${result%% *}"
}
regular() { [[ -f "$1" && ! -L "$1" && -s "$1" && $(stat -c '%s' "$1") -le "$2" ]]; }

stage=media
manifest="$candidate/generation.json"
catalog="$candidate/platform-artifacts.json"
archive="$candidate/kopia-repository.tar"
regular "$manifest" 16384 && [[ $(digest "$manifest") == "$generation" ]] || refuse
catalog_sha=$(jq -er '.platform.artifact_closure_sha256 | select(test("\\A[a-f0-9]{64}\\z"))' "$manifest")
regular "$catalog" 2097152 && [[ $(digest "$catalog") == "$catalog_sha" ]] || refuse
[[ -f "$archive" && ! -L "$archive" && -s "$archive" ]] || refuse
archive_sha=$(jq -er '.mail.archive_sha256 | select(test("\\A[a-f0-9]{64}\\z"))' "$manifest")
snapshot=$(jq -er '.mail.snapshot_id | select(test("\\A[a-f0-9]{32}\\z"))' "$manifest")
version=$(jq -er '.platform.stalwart_version | select(.=="1.2.1")' "$manifest")
artifact() {
  jq -er --arg kind "$1" --arg name "$2" '
    [.artifacts[]|select(.kind==$kind and .name==$name)|.sha256] |
    if length==1 then .[0] | select(test("\\A[a-f0-9]{64}\\z")) else error("missing artifact") end
  ' "$catalog"
}
declare -A binaries hashes
for name in kubectl kopia restore-recovery-kopia verify-email-data-recovery; do
  hashes[$name]=$(artifact tool "$name")
  binaries[$name]=$(type -P "$name")
  binary=${binaries[$name]}
  [[ "$binary" == /* && -x "$binary" ]] && regular "$binary" 134217728 &&
    [[ $(digest "$binary") == "${hashes[$name]}" ]] || refuse
done
kubectl=${binaries[kubectl]}

stage=storage
regular "$storage" 4096 || refuse
cmp -s "$storage" <(jq -cjS -s 'select(length==1)|.[0]' "$storage") || refuse
jq -e -L "$root" --arg target "$target" '
  include "recovery-local-storage";
  def uid: type=="string" and test("\\A[a-f0-9]{8}(-[a-f0-9]{4}){3}-[a-f0-9]{12}\\z");
  def name: type=="string" and test("\\A[a-z0-9]([a-z0-9.-]{0,251}[a-z0-9])?\\z");
  binding_keys(["architecture","claim_uid","image","schema","storage_class","target_id","volume","volume_uid"]) and .schema==2 and
  .target_id==$target and (.claim_uid|uid) and (.volume_uid|uid) and (.volume|name) and (.storage_class|name) and
  (.image|type=="string") and (.architecture|IN("amd64","arm64"))
' "$storage" >/dev/null || refuse
image=$(jq -er '.image' "$storage")
[[ "$image" =~ ^[a-z0-9]+([.-][a-z0-9]+)*(:[0-9]{1,5})?(/[a-z0-9]+([._-][a-z0-9]+)*)+@sha256:[a-f0-9]{64}$ &&
  "${image#*@}" == "sha256:$(artifact image "${image%@*}")" ]] || refuse
architecture=$(jq -er '.architecture' "$storage")
image_root=${image##*:}
image_blob() {
  local sha=$1 blob
  [[ "$sha" =~ ^[a-f0-9]{64}$ ]] || return 1
  jq -e --arg sha "$sha" 'any(.artifacts[]; .sha256==$sha)' "$catalog" >/dev/null || return 1
  blob="$media/blobs/sha256/$sha"
  regular "$blob" 2097152 && [[ $(digest "$blob") == "$sha" ]] || return 1
  printf '%s\n' "$blob"
}
stage=image
[[ "$media" == /* && -d "$media" && ! -L "$media" && ! -L "$media/blobs" && ! -L "$media/blobs/sha256" ]] || refuse
image_index_blob=$(image_blob "$image_root") || refuse
image_manifest=$(jq -ers --arg architecture "$architecture" --arg root "$image_root" '
  def manifest: IN("application/vnd.oci.image.manifest.v1+json",
                   "application/vnd.docker.distribution.manifest.v2+json");
  if length==1 and .[0].schemaVersion==2 then .[0] else error("invalid image") end |
  if (.mediaType|manifest) then $root
  elif (.mediaType|IN("application/vnd.oci.image.index.v1+json","application/vnd.docker.distribution.manifest.list.v2+json")) then
    [.manifests[] | select(.platform.os=="linux" and .platform.architecture==$architecture)] |
    if length==1 and (.[0].mediaType|manifest) and
      ((.[0].platform.variant // "") as $variant |
        $variant=="" or ($architecture=="amd64" and $variant=="v1") or ($architecture=="arm64" and $variant=="v8")) then
        .[0].digest | select(test("\\Asha256:[a-f0-9]{64}\\z")) | sub("^sha256:";"")
    else error("ambiguous platform") end
  else error("invalid media type") end
' "$image_index_blob") || refuse
image_manifest_blob=$(image_blob "$image_manifest") || refuse
image_config=$(jq -ers '
  select(length==1 and .[0].schemaVersion==2) | .[0] |
  select(.mediaType|IN("application/vnd.oci.image.manifest.v1+json","application/vnd.docker.distribution.manifest.v2+json")) |
  select(.config.mediaType|IN("application/vnd.oci.image.config.v1+json","application/vnd.docker.container.image.v1+json")) |
  .config.digest | select(test("\\Asha256:[a-f0-9]{64}\\z")) | sub("^sha256:";"")
' "$image_manifest_blob") || refuse
[[ "$image_config" == "$(artifact trust stalwart-recovery-image-config)" ]] || refuse
image_config_blob=$(image_blob "$image_config") || refuse
jq -es --arg architecture "$architecture" '
  length==1 and .[0].os=="linux" and .[0].architecture==$architecture
' "$image_config_blob" >/dev/null || refuse

stage=storage
volume=$(jq -er '.volume' "$storage")
uid=$(jq -er '.kube_system_uid' "$descriptor")
api() { "$kubectl" --kubeconfig "$kubeconfig" --request-timeout=12s "$@" 3>&-; }
bind_volume() {
  api get namespace kube-system -o json | jq -e --arg uid "$uid" '
    .kind=="Namespace" and .metadata.uid==$uid and .metadata.name=="kube-system" and .status.phase=="Active"
  ' >/dev/null && api -n "$namespace" get persistentvolumeclaim mail-data -o json | jq -e --arg ns "$namespace" --slurpfile approved "$storage" '
    $approved[0] as $a |
    .kind=="PersistentVolumeClaim" and .metadata.name=="mail-data" and .metadata.namespace==$ns and
    .metadata.uid==$a.claim_uid and .metadata.deletionTimestamp==null and .status.phase=="Bound" and
    .spec.volumeName==$a.volume and .spec.storageClassName==$a.storage_class and .spec.volumeMode=="Filesystem" and
    (.spec.accessModes==["ReadWriteOnce"] or .spec.accessModes==["ReadWriteOncePod"])
  ' >/dev/null && api get persistentvolume "$volume" -o json | jq -e -L "$root" --arg ns "$namespace" --slurpfile approved "$storage" '
    include "recovery-local-storage";
    $approved[0] as $a |
    .kind=="PersistentVolume" and .metadata.name==$a.volume and .metadata.uid==$a.volume_uid and
    .metadata.deletionTimestamp==null and .status.phase=="Bound" and .spec.storageClassName==$a.storage_class and
    .spec.persistentVolumeReclaimPolicy=="Retain" and .spec.volumeMode=="Filesystem" and
    live_source($a;"mail") and
    .spec.claimRef.name=="mail-data" and .spec.claimRef.namespace==$ns and .spec.claimRef.uid==$a.claim_uid
  ' >/dev/null
}
bind_volume || refuse
api -n "$namespace" get pods,services,networkpolicies -o json | jq -e '.items==[]' >/dev/null || refuse
if [[ "$authorization" == --check ]]; then
  printf '%s\n' RECOVERY_MAIL=MEDIA_VERIFIED >&3
  exit
fi

stage=credential
regular "$authorization" 4096 && [[ -O "$authorization" && $(stat -c '%a:%h' "$authorization") == 600:1 &&
$(stat -f -c '%T' "$authorization") == tmpfs && $(stat -f -c '%T' "${TMPDIR:?}") == tmpfs ]] || refuse
remaining=$((expiry - $(date -u +%s)))
((remaining > 0 && remaining <= 14400)) || refuse
work=$(mktemp -d "$TMPDIR/mail-stage.XXXXXXXX")
trap 'rm -rf -- "$work"' EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

stage=workload
cat >"$work/mail-network.json" <<'JSON'
{"apiVersion":"networking.k8s.io/v1","kind":"NetworkPolicy",
 "metadata":{"name":"mail-deny-all","namespace":"mail-recovery"},
 "spec":{"podSelector":{},"policyTypes":["Ingress","Egress"],"ingress":[],"egress":[]}}
JSON
api create -f "$work/mail-network.json" >/dev/null || refuse
jq -nc --arg ns "$namespace" --arg pod "$pod" --arg image "$image" --arg architecture "$architecture" \
  --arg generation "$generation" --argjson deadline "$remaining" '
  {apiVersion:"v1",kind:"Pod",metadata:{name:$pod,namespace:$ns,
    annotations:{"recovery.platform.devantler.tech/generation":$generation}},spec:{
    activeDeadlineSeconds:$deadline,restartPolicy:"Never",enableServiceLinks:false,automountServiceAccountToken:false,
    nodeSelector:{"kubernetes.io/os":"linux","kubernetes.io/arch":$architecture},
    securityContext:{runAsNonRoot:true,runAsUser:2000,runAsGroup:2000,fsGroup:2000,seccompProfile:{type:"RuntimeDefault"}},
    containers:[{name:"restore",image:$image,imagePullPolicy:"Never",command:["/usr/bin/sleep","infinity"],
      env:[{name:"RECOVERY_POD_UID",valueFrom:{fieldRef:{apiVersion:"v1",fieldPath:"metadata.uid"}}}],
      securityContext:{allowPrivilegeEscalation:false,readOnlyRootFilesystem:true,
                       capabilities:{drop:["ALL"],add:["NET_BIND_SERVICE"]}},
      resources:{requests:{cpu:"100m",memory:"384Mi"},limits:{memory:"4Gi"}},
      volumeMounts:[{name:"data",mountPath:"/volume"},{name:"tools",mountPath:"/tools"},
                    {name:"ram",mountPath:"/tmp"}]}],
    volumes:[{name:"data",persistentVolumeClaim:{claimName:"mail-data"}},
             {name:"tools",emptyDir:{medium:"Memory",sizeLimit:"256Mi"}},
             {name:"ram",emptyDir:{medium:"Memory",sizeLimit:"1Gi"}}]}}
' >"$work/mail-pod.json"
created=$(api create -f "$work/mail-pod.json" -o json) || refuse
pod_uid=$(jq -er '.metadata.uid' <<<"$created")
[[ "$pod_uid" =~ $uid_pattern ]] || refuse
"$kubectl" --kubeconfig "$kubeconfig" --request-timeout=150s -n "$namespace" wait \
  --for=condition=Ready "pod/$pod" --timeout=120s >/dev/null 3>&- || refuse
bind_workload() {
  local node
  node=$(api -n "$namespace" get pod "$pod" -o json | jq -er --arg uid "$pod_uid" --arg config "$image_config" \
    --arg index "$image_root" --arg manifest "$image_manifest" --slurpfile wanted "$work/mail-pod.json" '
    $wanted[0] as $p |
    select(
    .metadata.uid==$uid and .metadata.name==$p.metadata.name and .metadata.namespace==$p.metadata.namespace and
    .metadata.annotations["recovery.platform.devantler.tech/generation"]==$p.metadata.annotations["recovery.platform.devantler.tech/generation"] and
    .metadata.deletionTimestamp==null and .status.phase=="Running" and
    ((.status.containerStatuses // []) |
      length==1 and .[0].name=="restore" and .[0].ready==true and
      (.[0].imageID | endswith("sha256:"+$config) or endswith("sha256:"+$manifest) or endswith("sha256:"+$index))) and
    .spec.activeDeadlineSeconds==$p.spec.activeDeadlineSeconds and .spec.restartPolicy=="Never" and
    .spec.enableServiceLinks==false and .spec.automountServiceAccountToken==false and .spec.securityContext==$p.spec.securityContext and
    .spec.nodeSelector==$p.spec.nodeSelector and
    (.spec.hostNetwork // false)==false and (.spec.hostPID // false)==false and (.spec.hostIPC // false)==false and
    (.spec.initContainers // [])==[] and (.spec.ephemeralContainers // [])==[] and (.spec.containers|length)==1 and
    (.spec.containers[0] | .image==$p.spec.containers[0].image and .imagePullPolicy=="Never" and
      .command==$p.spec.containers[0].command and (.args // [])==[] and
      .env==$p.spec.containers[0].env and (.envFrom // [])==[] and (.ports // [])==[] and
      .securityContext==$p.spec.containers[0].securityContext and .volumeMounts==$p.spec.containers[0].volumeMounts) and
    .spec.volumes==$p.spec.volumes) |
    .spec.nodeName | select(type=="string" and test("\\A[a-z0-9]([a-z0-9.-]{0,251}[a-z0-9])?\\z"))
  ') || return 1
  api get node "$node" -o json | jq -e --arg node "$node" --arg arch "$architecture" '
    .kind=="Node" and .metadata.name==$node and .metadata.deletionTimestamp==null and
    .metadata.labels["kubernetes.io/arch"]==$arch and .metadata.labels["kubernetes.io/os"]=="linux" and
    .status.nodeInfo.architecture==$arch and .status.nodeInfo.operatingSystem=="linux"
  ' >/dev/null && api -n "$namespace" get pods,services,networkpolicies -o json | jq -e \
    --arg uid "$pod_uid" --slurpfile policy "$work/mail-network.json" '
    (.items|length)==2 and any(.items[]; .kind=="Pod" and .metadata.uid==$uid) and any(.items[];
      .kind=="NetworkPolicy" and .metadata.name==$policy[0].metadata.name and
      .metadata.namespace==$policy[0].metadata.namespace and .metadata.deletionTimestamp==null and
      .spec.podSelector=={} and (.spec.policyTypes|sort)==["Egress","Ingress"] and
      (.spec.egress // [])==[] and (.spec.ingress // [])==[])
  ' >/dev/null
}
bind_workload || refuse

# Use the approved TLS client and exact Pod UID. A replaced Pod cannot run the
# supplied copy or restore command. Run without a TTY so stdin is byte-for-byte.
remote() {
  "$kubectl" --kubeconfig "$kubeconfig" --request-timeout=0 -n "$namespace" exec -i "$pod" -c restore -- \
    /bin/sh -euc "$(
      cat <<'VERIFY_POD'
test "$RECOVERY_POD_UID" = "$1"; shift; exec "$@"
VERIFY_POD
    )" recovery "$pod_uid" "$@" 3>&-
}
copy_file() {
  remote /bin/sh -euc "$(
    cat <<'COPY_FILE'
    umask 077
    set -C
    cat >"$1"
    if [ "$2" = executable ]; then chmod 500 "$1"; fi
COPY_FILE
  )" recovery-copy "$2" "$3" <"$1" >/dev/null
}
stage=transfer
remote /bin/sh -euc "$(
  cat <<'PREPARE_VOLUME'
  umask 077
  mountpoint -q /volume
  [ "$(stat -f -c "%T" /tools)" = tmpfs ] && [ "$(stat -f -c "%T" /tmp)" = tmpfs ]
  [ ! -e /volume/recovered-mail ] && [ ! -e /volume/.mail-incoming ]
  mkdir /volume/.mail-candidate
PREPARE_VOLUME
)" </dev/null >/dev/null || refuse
for name in kopia restore-recovery-kopia verify-email-data-recovery; do
  copy_file "${binaries[$name]}" "/tools/$name" executable || refuse
done
copy_file "$manifest" /volume/.mail-candidate/generation.json readonly || refuse
copy_file "$catalog" /volume/.mail-candidate/platform-artifacts.json readonly || refuse
copy_file "$archive" /volume/.mail-candidate/kopia-repository.tar readonly || refuse

stage=restore
# Verify the staged bytes at their destination before streaming the credential.
remote /bin/sh -euc "$(
  cat <<'VERIFY_STAGED_FILES'
  printf "%s  %s\n" "$1" /volume/.mail-candidate/generation.json "$2" /volume/.mail-candidate/platform-artifacts.json \
    "$3" /volume/.mail-candidate/kopia-repository.tar "$4" /tools/verify-email-data-recovery \
    "$5" /tools/restore-recovery-kopia "$6" /tools/kopia | sha256sum --status -c
VERIFY_STAGED_FILES
)" recovery-hash "$generation" "$catalog_sha" "$archive_sha" "${hashes[verify - email - data - recovery]}" \
  "${hashes[restore - recovery - kopia]}" "${hashes[kopia]}" </dev/null >/dev/null || refuse
bind_volume || refuse
bind_workload || refuse
(($(date -u +%s) < expiry)) || refuse

# Hold credentials until the same exec stream has acknowledged readiness
# and the API still reports the admitted Pod. This closes the gap between a
# name-based exec connection and its first write to stdin.
coproc MAIL_STREAM {
  trap - ERR
  remote /tools/verify-email-data-recovery restore-mailbox-volume /volume /volume/.mail-candidate \
    "$generation" /tools/kopia /tools/restore-recovery-kopia --handshake
}
stream_pid=$MAIL_STREAM_PID
original_read=${MAIL_STREAM[0]} original_write=${MAIL_STREAM[1]}
exec {stream_read}<&"$original_read" {stream_write}>&"$original_write"
exec {original_read}<&- {original_write}>&-
if ! IFS= read -r -t 30 -u "$stream_read" ready || [[ "$ready" != RECOVERY_MAIL=READY_FOR_STDIN ]] ||
  ! bind_volume || ! bind_workload || (($(date -u +%s) >= expiry)); then
  exec {stream_write}>&- {stream_read}<&-
  refuse
fi
cat -- "$authorization" >&"$stream_write" || refuse
exec {stream_write}>&-
IFS= read -r -u "$stream_read" verdict && [[ "$verdict" == RECOVERY_MAIL=TARGET_MAILBOX_READ ]] || refuse
exec {stream_read}<&-
wait "$stream_pid" || refuse
bind_volume || refuse
bind_workload || refuse
remote /usr/bin/cat /volume/recovered-mail/receipt.json </dev/null | jq -e --arg gen "$generation" --arg snapshot "$snapshot" \
  --arg version "$version" '.=={schema:1,generation_sha256:$gen,kopia_snapshot_id:$snapshot,stalwart_version:$version}' >/dev/null || refuse

stage=finish
remote /bin/sh -euc '
  rm -- /volume/.mail-candidate/generation.json /volume/.mail-candidate/platform-artifacts.json /volume/.mail-candidate/kopia-repository.tar
  rmdir /volume/.mail-candidate
  sync -f -- /volume
' </dev/null >/dev/null || refuse
jq -nc --arg uid "$pod_uid" '{apiVersion:"v1",kind:"DeleteOptions",preconditions:{uid:$uid}}' >"$work/mail-delete.json"
api delete --raw "/api/v1/namespaces/$namespace/pods/$pod" -f "$work/mail-delete.json" >/dev/null || refuse
"$kubectl" --kubeconfig "$kubeconfig" --request-timeout=75s -n "$namespace" wait \
  --for=delete "pod/$pod" --timeout=60s >/dev/null 3>&- || refuse
bind_volume || refuse
printf '%s\n' RECOVERY_MAIL=TARGET_MAILBOX_READ >&3
