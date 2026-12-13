#!/usr/bin/env bash
# Called inside the approved native bootstrap on its private tmpfs workspace.
set +x
set -euo pipefail
umask 077
exec 3>&1 2>/dev/null
[[ $# == 5 ]] || exit 1
kubectl=$1 verifier=$2 admin_config=$3 target=$4 staged=$5
[[ "$target" =~ ^dr-[a-z0-9]([a-z0-9-]{0,40}[a-z0-9])?$ &&
   "$staged" == /* && -d "$staged" && ! -L "$staged" && -O "$staged" &&
   $(stat -c '%a' "$staged") == 700 && $(stat -f -c '%T' "$staged") == tmpfs ]] || exit 1
parent=${BASH_SOURCE[0]%/*}
admin() { "$kubectl" --kubeconfig "$admin_config" --context "admin@$target" --request-timeout=8s "$@" 3>&-; }
authenticated() {
  "$kubectl" --kubeconfig "$1/kubeconfig" --request-timeout=8s "${@:2}" </dev/null 3>&-
}
reader="$staged/target-api"
worker="$staged/restore-api"
mkdir -- "$reader" "$worker"
# These names identify this target within the fresh cluster. The reader can
# inspect precisely the two namespaces needed to establish cold API identity.
jq -nc --arg name "$target-reader" '
  {apiVersion:"rbac.authorization.k8s.io/v1",kind:"ClusterRole",metadata:{name:$name},
   rules:[{apiGroups:[""],resources:["namespaces"],resourceNames:["flux-system","kube-system"],verbs:["get"]}]}
' | admin create -f - >/dev/null
bind() {
  jq -nc --arg name "$1" --arg role "$2" '
    {apiVersion:"rbac.authorization.k8s.io/v1",kind:"ClusterRoleBinding",metadata:{name:$name},
     subjects:[{apiGroup:"rbac.authorization.k8s.io",kind:"User",name:$name}],
     roleRef:{apiGroup:"rbac.authorization.k8s.io",kind:"ClusterRole",name:$role}}
  ' | admin create -f - >/dev/null
}
bind "$target-reader" "$target-reader"
bind "$target-worker" cluster-admin

issue() {
  local role=$1 directory=$2 name="$target-$1" request approved uid issued
  openssl genpkey -algorithm EC -pkeyopt ec_paramgen_curve:prime256v1 -out "$directory/client.key"
  request=$(openssl req -new -subj "/CN=$name" -key "$directory/client.key" | base64 -w0)
  issued=$(jq -nc --arg name "$name" --arg request "$request" '
    {apiVersion:"certificates.k8s.io/v1",kind:"CertificateSigningRequest",metadata:{name:$name},
     spec:{request:$request,signerName:"kubernetes.io/kube-apiserver-client",expirationSeconds:10800,usages:["client auth"]}}
  ' | admin create -f - -o json)
  # Carry the server-issued UID and resourceVersion into the approval update.
  # A conflicting or recreated request is never approved by name alone.
  approved=$(jq -ce --arg name "$name" --arg request "$request" '
    select(.apiVersion=="certificates.k8s.io/v1" and .kind=="CertificateSigningRequest" and
      .metadata.name==$name and (.metadata.uid|type=="string" and length>0) and
      (.metadata.resourceVersion|type=="string" and length>0) and
      .spec.request==$request and .spec.signerName=="kubernetes.io/kube-apiserver-client" and
      .spec.expirationSeconds==10800 and .spec.usages==["client auth"] and
      ((.status.conditions // [])==[]) and ((.status.certificate // "")==""))
    | .status.conditions=[{type:"Approved",status:"True",reason:"IsolatedRecoveryBootstrap"}]
  ' <<<"$issued")
  uid=$(jq -er '.metadata.uid' <<<"$approved")
  printf '%s\n' "$approved" |
    admin replace --raw "/apis/certificates.k8s.io/v1/certificatesigningrequests/$name/approval" -f - >/dev/null
  admin wait --for='jsonpath={.status.certificate}' "csr/$name" --timeout=45s >/dev/null
  admin get "csr/$name" -o json | jq -er --arg uid "$uid" --arg request "$request" '
    select(.metadata.uid==$uid and .spec.request==$request and
      any(.status.conditions[]; .type=="Approved" and .status=="True") and
      all(.status.conditions[]; .type!="Denied" and .type!="Failed"))
    | .status.certificate | select(type=="string" and length>0 and length<=16384)
  ' | base64 -d >"$directory/client.crt"
  bash "$parent/recovery-kubeconfig.sh" "$staged/target.json" "$role" >"$directory/kubeconfig"
  authenticated "$directory" auth whoami -o json |
    jq -e --arg name "$name" '.status.userInfo.username==$name and .status.userInfo.groups==["system:authenticated"]' >/dev/null
}
issue reader "$reader"
issue worker "$worker"

[[ $(authenticated "$reader" auth can-i get namespace/kube-system) == yes ]]
[[ $(authenticated "$reader" auth can-i get namespace/flux-system) == yes ]]
deny() {
  local result
  if result=$(authenticated "$reader" auth can-i "$@"); then return 1; fi
  [[ "$result" == no ]]
}
deny get secrets --all-namespaces
deny create namespaces
[[ $(authenticated "$worker" auth can-i '*' '*' --all-namespaces) == yes ]]
cold=$("$verifier" "$target" "$staged/target.json" "$reader" "$worker" </dev/null 3>&-)
[[ "$cold" =~ ^RECOVERY_TARGET=VERIFIED_COLD_API\ worker_expires=[1-9][0-9]{0,10}$ ]]
rm -- "$reader/kubeconfig" "$worker/kubeconfig"
printf '%s\n' RECOVERY_CREDENTIALS=VERIFIED >&3
