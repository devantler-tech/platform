#!/usr/bin/env bash
# Install only the reviewed Flux bootstrap and hold workload reconciliation.
set +x
set -Eeuo pipefail
umask 077
export LC_ALL=C
exec 3>&1 2>/dev/null
stage=target
refuse() {
  printf 'RECOVERY_FLUX=REFUSED stage=%s\n' "$stage" >&3
  exit 1
}
trap refuse ERR
[[ $# == 6 || ($# == 7 && ("$7" == --check || "$7" == --verify-held)) ]] || refuse
operation=${7:-}
target=$1 generation=$2 candidate=$3 media=$4 target_config=$5 kubeconfig=$6
[[ "$target" =~ ^dr-[a-z0-9][a-z0-9-]{0,62}$ && "$generation" =~ ^[a-f0-9]{64}$ &&
  "$kubeconfig" == /* && -f "$kubeconfig" && ! -L "$kubeconfig" && -O "$kubeconfig" &&
  $(stat -c '%a:%h' "$kubeconfig") == 600:1 && $(stat -f -c '%T' "$kubeconfig") == tmpfs ]] || refuse
root=$(CDPATH='' cd -- "${BASH_SOURCE[0]%/*}" && pwd -P)
expected_config=$(bash "$root/recovery-kubeconfig.sh" "$target_config" worker)
[[ "$expected_config" == "$(<"$kubeconfig")" && $(jq -er '.target_id' "$target_config") == "$target" ]] || refuse
digest() {
  local result
  result=$(sha256sum <"$1") || return
  printf '%s\n' "${result%% *}"
}
regular() { [[ -f "$1" && ! -L "$1" && -s "$1" && $(stat -c '%s' "$1") -le "$2" ]]; }
manifest="$candidate/generation.json"
catalog="$candidate/platform-artifacts.json"
stage=media
regular "$manifest" 16384 && [[ $(digest "$manifest") == "$generation" ]] || refuse
regular "$catalog" 2097152 && [[ $(digest "$catalog") == "$(jq -er '.platform.artifact_closure_sha256' "$manifest")" ]] || refuse
artifact() {
  jq -er --arg kind "$1" --arg name "$2" '
    [.artifacts[] | select(.kind==$kind and .name==$name)] |
    if length==1 then .[0].sha256 | select(test("\\A[a-f0-9]{64}\\z")) else error("missing artifact") end
  ' "$catalog"
}
asset_sha=$(artifact trust flux-bootstrap.json)
asset="$media/blobs/sha256/$asset_sha"
regular "$asset" 8388608 && [[ $(digest "$asset") == "$asset_sha" ]] || refuse
kubectl=$(type -P kubectl)
expected_kubectl=$(artifact tool kubectl)
[[ "$kubectl" == /* && -x "$kubectl" ]] && regular "$kubectl" 134217728 &&
  [[ $(digest "$kubectl") == "$expected_kubectl" ]] || refuse
api() { "$kubectl" --kubeconfig "$kubeconfig" --request-timeout=12s "$@" 3>&-; }
wait_api() { "$kubectl" --kubeconfig "$kubeconfig" --request-timeout=300s "$@" 3>&-; }

wait_created() {
  local namespace=$1 deadline=$((SECONDS + $2)) resource remaining
  local -a scope=()
  shift 2
  [[ -z "$namespace" ]] || scope=(-n "$namespace")
  # kubectl can return a combined NotFound error for multiple absent names.
  for resource; do
    remaining=$((deadline - SECONDS))
    ((remaining > 0)) || return 1
    wait_api "${scope[@]}" wait --for=create --timeout="${remaining}s" "$resource" || return 1
  done
}

ref=$(jq -er '.platform.manifest_digest | select(test("\\Asha256:[a-f0-9]{64}\\z"))' "$manifest")
mirror=$(jq -er '.mirror' "$asset")
[[ "$mirror" =~ ^oci://[a-z0-9]+([.-][a-z0-9]+)*(:[0-9]{1,5})?(/[a-z0-9]+([._-][a-z0-9]+)*)+$ ]] || refuse
registry=${mirror#oci://}
registry=${registry%%/*}
uid=$(jq -er '.kube_system_uid' "$target_config")
work=$(mktemp -d "${TMPDIR:?}/flux-stage.XXXXXXXX")
trap 'rm -rf -- "$work"' EXIT
stage=payload

# These are the only objects eligible for the initial native operator install.
# The signed package fixes the production profile and each executable image.
jq -ecS -s --arg registry "$registry" --slurpfile inventory "$catalog" '
  def pinned:
    type=="string" and startswith($registry+"/") and test("@sha256:[a-f0-9]{64}\\z") and
    (. as $image | any($inventory[0].artifacts[]; .kind=="image" and .name==($image|split("@sha256:")[0]) and
      ("sha256:"+.sha256)==($image|split("@")[1])));
  def resource:
    if .kind=="CustomResourceDefinition" then
      .apiVersion=="apiextensions.k8s.io/v1" and .spec.group=="fluxcd.controlplane.io"
    elif (.kind|IN("ClusterRole","ClusterRoleBinding")) then
      .apiVersion=="rbac.authorization.k8s.io/v1" and (.metadata.name|startswith("flux-operator"))
    else
      .metadata.namespace=="flux-system" and
      (if .kind=="Deployment" then
        .apiVersion=="apps/v1" and .metadata.name=="flux-operator" and
        (.spec.template.spec as $pod |
          ($pod.containers|length)==1 and ($pod.containers[0].image|pinned) and
          ($pod.initContainers // [])==[] and ($pod.hostNetwork // false)==false)
       elif .kind=="Service" then
        .apiVersion=="v1" and (.spec.type // "ClusterIP")=="ClusterIP" and
        (.spec.externalIPs // [])==[] and all(.spec.ports[]; has("nodePort")|not)
       else .kind|IN("Role","RoleBinding","ServiceAccount","NetworkPolicy","ConfigMap") end)
    end;
  select(length==1) | .[0]
  | select((.schema|IN(1,2)) and keys==["controller_images","instance","mirror","operator","schema","verify"])
  | select(.operator.apiVersion=="v1" and .operator.kind=="List" and
      ([.operator.items[] | select(.kind=="Deployment")]|length)==1 and all(.operator.items[]; resource))
  | select((.controller_images|keys)==["helm-controller","kustomize-controller","notification-controller","source-controller"] and
      all(.controller_images[]; pinned))
  | select(.verify.provider=="cosign" and
      (if .schema==2 then
         (.verify|keys)==["provider","publicKeyPem"] and (.verify.publicKeyPem|type=="string" and length>0 and length<=8192)
       else
         (.verify|keys)==["matchOIDCIdentity","provider"] and (.verify.matchOIDCIdentity|type=="array" and length==1) and
         all(.verify.matchOIDCIdentity[]; keys==["issuer","subject"] and
           (.issuer|type=="string" and length>0) and (.subject|type=="string" and length>0))
       end))
  | select(.instance.apiVersion=="fluxcd.controlplane.io/v1" and .instance.kind=="FluxInstance" and
      .instance.metadata.name=="flux" and .instance.metadata.namespace=="flux-system" and .instance.spec.sync==null and
      (.instance.spec.cluster.networkPolicy==true) and
      (.instance.spec.kustomize.patches|type=="array") and
      (.instance.spec.components|sort)==(.controller_images|keys) and
      (.instance.spec.distribution.version|test("\\A[0-9]+\\.[0-9]+\\.[0-9]+\\z")))
  | .instance.spec.distribution |= (del(.artifact,.artifactPullSecret) | .registry=$registry)
  | . as $plan
  # The operator keeps only one patch per target. Merge the recovery edits
  # into the existing named patches before applying the production profile.
  | reduce ($plan.controller_images|to_entries[]) as $image (.;
      def named: .target.kind=="Deployment" and .target.name==$image.key;
      (.instance.spec.kustomize.patches | map(select(named))) as $existing
      | if ($existing|length)>1 then error("duplicate controller patch") else . end
      | ($existing[0].patch // "[]" | fromjson |
          if $image.key=="kustomize-controller" then
            map(if .path=="/spec/template/spec/affinity" and (.value|type)=="object"
                then .value |= del(.nodeAffinity) else . end)
          else . end) as $ops
      | ($ops + [{op:"test",path:"/spec/template/spec/containers/0/name",value:"manager"},
                 {op:"replace",path:"/spec/template/spec/containers/0/image",value:$image.value}] +
          (if $image.key=="source-controller" then [] else [{op:"add",path:"/spec/replicas",value:0}] end)) as $merged
      | .instance.spec.kustomize.patches |=
        (if ($existing|length)==1 then map(if named then .patch=($merged|tojson) else . end)
         else . + [{target:{kind:"Deployment",name:$image.key},patch:($merged|tojson)}] end))
  | .instance.spec.kustomize.patches |= map(select(
      (.target.name=="flux-system" and (.target.kind|IN("OCIRepository","Kustomization")))|not))
' "$asset" >"$work/plan.json" || refuse
plan="$work/plan.json"
stage=render
key_secret=
ca_secret=
cert_ref=null
boot_plan=$(bash "$root/recovery-boot-mirror.sh" "$candidate" "$media" "$generation" </dev/null 3>&-) || refuse
if [[ "$boot_plan" != null ]]; then
  [[ $(jq -er '.registry' <<<"$boot_plan") == "$registry" ]] || refuse
  ca_secret=platform-recovery-registry-ca
  jq -c --arg name "$ca_secret" '
    {apiVersion:"v1",kind:"Secret",metadata:{name:$name,namespace:"flux-system"},type:"Opaque",
     immutable:true,data:{"ca.crt":(.ca_pem|@base64)}}
  ' <<<"$boot_plan" >"$work/registry-ca.json" || refuse
  cert_ref=$(jq -nc --arg name "$ca_secret" '{name:$name}')
fi
if [[ $(jq -er '.schema' "$plan") == 2 ]]; then
  jq -erj '.verify.publicKeyPem' "$plan" >"$work/source.pub"
  openssl pkey -pubin -in "$work/source.pub" -outform PEM -out "$work/canonical.pub" || refuse
  cmp -s -- "$work/source.pub" "$work/canonical.pub" || refuse
  key_secret=platform-recovery-source-keys
  jq -nc --arg name "$key_secret" --rawfile pem "$work/source.pub" '
    {apiVersion:"v1",kind:"Secret",metadata:{name:$name,namespace:"flux-system"},type:"Opaque",
     immutable:true,data:{"recovery.pub":($pem|@base64)}}
  ' >"$work/source-key.json"
  verify=$(jq -nc --arg name "$key_secret" '{provider:"cosign",secretRef:{name:$name}}')
else
  verify=$(jq -ce '.verify' "$plan")
fi
jq -c '.operator' "$plan" >"$work/operator.json"
jq -c --arg mirror "$mirror" --arg ref "$ref" --argjson verify "$verify" --argjson cert "$cert_ref" '
  .instance
  | .spec.sync={kind:"OCIRepository",url:$mirror,ref:"recovery",path:"./clusters/prod"}
  | .spec.kustomize.patches += [
    {target:{kind:"OCIRepository",name:"flux-system"},
     patch:([{op:"replace",path:"/spec/ref",value:{digest:$ref}},
             {op:"add",path:"/spec/verify",value:$verify}] +
             (if $cert==null then [] else [{op:"add",path:"/spec/certSecretRef",value:$cert}] end) | tojson)},
    {target:{kind:"Kustomization",name:"flux-system"},
     patch:([{op:"add",path:"/spec/suspend",value:true}] | tojson)}
  ]
' "$plan" >"$work/sync.json"
jq -c 'del(.spec.sync)' "$work/sync.json" >"$work/controllers.json"
if [[ "$operation" == --check ]]; then
  printf '%s\n' RECOVERY_FLUX=MEDIA_VERIFIED >&3
  exit
fi

source_resource=ocirepositories.source.toolkit.fluxcd.io/flux-system
root_resource=kustomizations.kustomize.toolkit.fluxcd.io/flux-system
instance_resource=fluxinstances.fluxcd.controlplane.io/flux
verify_deployments() {
  api -n flux-system get deployments -o json | jq -e --slurpfile plan "$plan" '
  .items | (map(.metadata.name)|sort)==["flux-operator","helm-controller","kustomize-controller","notification-controller","source-controller"] and
    all(.[]; . as $deployment |
      .spec.template.spec.containers[0].image==
        (if .metadata.name=="flux-operator" then
          ($plan[0].operator.items[]|select(.kind=="Deployment")|.spec.template.spec.containers[0].image)
         else $plan[0].controller_images[$deployment.metadata.name] end) and
      (.spec.template.spec.containers|length)==1 and (.spec.template.spec.initContainers // [])==[] and
      (if (.metadata.name|IN("flux-operator","source-controller")) then true
       else .spec.replicas==0 and (.status.replicas // 0)==0 end))
  ' >/dev/null
}
expect_denial() {
  local result
  if result=$("$@" 2>&1); then return 1; fi
  [[ "$result" == *'platform-recovery-flux-hold'* &&
    "$result" == *'Platform recovery permits only the suspended root Kustomization'* ]]
}
verify_held() {
  api get --raw=/readyz >/dev/null || return 1
  api get namespace kube-system -o json |
    jq -e --arg uid "$uid" '.metadata.uid==$uid and .metadata.name=="kube-system" and .status.phase=="Active"' >/dev/null ||
    return 1
  if [[ -n "$key_secret" ]]; then
    api -n flux-system get secret "$key_secret" -o json | jq -e --slurpfile expected "$work/source-key.json" '
      .kind=="Secret" and .apiVersion=="v1" and .metadata.name==$expected[0].metadata.name and
      .metadata.namespace==$expected[0].metadata.namespace and .metadata.deletionTimestamp==null and
      .immutable==true and .type=="Opaque" and .data==$expected[0].data
    ' >/dev/null || return 1
  fi
  if [[ -n "$ca_secret" ]]; then
    api -n flux-system get secret "$ca_secret" -o json | jq -e --slurpfile expected "$work/registry-ca.json" '
      .kind=="Secret" and .apiVersion=="v1" and .metadata.name==$expected[0].metadata.name and
      .metadata.namespace=="flux-system" and .metadata.deletionTimestamp==null and
      .immutable==true and .type=="Opaque" and .data==$expected[0].data
    ' >/dev/null || return 1
  fi
  api -n flux-system get "$source_resource" -o json | jq -e --arg mirror "$mirror" --arg ref "$ref" --argjson verify "$verify" --argjson cert "$cert_ref" '
    .metadata.generation as $gen | .status.conditions as $conditions |
    .kind=="OCIRepository" and .metadata.name=="flux-system" and .metadata.namespace=="flux-system" and
    .metadata.deletionTimestamp==null and ($gen|type=="number" and .>0) and
    .spec.url==$mirror and .spec.ref=={digest:$ref} and .spec.verify==$verify and .spec.certSecretRef==$cert and
    .status.observedGeneration==$gen and
    (.status.artifact.revision | type=="string" and (split("@")|last)==$ref) and
    all(["Ready","SourceVerified"][]; . as $condition |
        any($conditions[]; .type==$condition and .status=="True" and .observedGeneration==$gen))
  ' >/dev/null || return 1
  api get kustomizations.kustomize.toolkit.fluxcd.io -A -o json | jq -e '
    (.items|length)==1 and (.items[0] |
      .kind=="Kustomization" and .metadata.name=="flux-system" and .metadata.namespace=="flux-system" and
      .metadata.deletionTimestamp==null and .spec.suspend==true and
      .spec.path=="./clusters/prod" and .spec.sourceRef.kind=="OCIRepository" and
      .spec.sourceRef.name=="flux-system" and (.status.lastAppliedRevision // "")=="")
  ' >/dev/null || return 1
  verify_deployments || return 1
  expect_denial api -n flux-system patch "$root_resource" --dry-run=server --type=merge -p '{"spec":{"suspend":false}}'
}
if [[ "$operation" == --verify-held ]]; then
  stage=held
  verify_held || refuse
  printf '%s\n' RECOVERY_FLUX=HELD_VERIFIED >&3
  exit
fi

# Rebind the target just before the first Kubernetes write. Existence of
# flux-system means this is no longer a cold stage; the executor holds retries.
stage=namespace
api get namespace kube-system -o json |
  jq -e --arg uid "$uid" '.metadata.uid==$uid and .metadata.name=="kube-system" and .status.phase=="Active"' >/dev/null || refuse
existing_namespace=$(api get namespace flux-system --ignore-not-found -o name) || refuse
[[ -z "$existing_namespace" ]] || refuse
api create namespace flux-system >/dev/null || refuse
stage=hold
cat <<'JSON' | api create -f - >/dev/null || refuse
{"apiVersion":"admissionregistration.k8s.io/v1","kind":"ValidatingAdmissionPolicy",
 "metadata":{"name":"platform-recovery-flux-hold"},
 "spec":{"failurePolicy":"Fail","matchConstraints":{"resourceRules":[{"apiGroups":["kustomize.toolkit.fluxcd.io"],"apiVersions":["*"],"operations":["CREATE","UPDATE"],"resources":["kustomizations"],"scope":"Namespaced"}]},
 "validations":[{"expression":"object.metadata.namespace == 'flux-system' && object.metadata.name == 'flux-system' && has(object.spec.suspend) && object.spec.suspend",
 "message":"Platform recovery permits only the suspended root Kustomization"}]}}
JSON
cat <<'JSON' | api create -f - >/dev/null || refuse
{"apiVersion":"admissionregistration.k8s.io/v1","kind":"ValidatingAdmissionPolicyBinding",
 "metadata":{"name":"platform-recovery-flux-hold"},
 "spec":{"policyName":"platform-recovery-flux-hold","validationActions":["Deny"]}}
JSON
if [[ -n "$key_secret" ]]; then
  stage=source_key
  api create -f "$work/source-key.json" >/dev/null || refuse
fi
if [[ -n "$ca_secret" ]]; then
  stage=registry_ca
  api create -f "$work/registry-ca.json" >/dev/null || refuse
fi
stage=controllers
api create -f "$work/operator.json" >/dev/null || refuse
wait_api wait --for=create --timeout=90s crd/fluxinstances.fluxcd.controlplane.io >/dev/null || refuse
wait_api wait --for=condition=Established --timeout=90s crd/fluxinstances.fluxcd.controlplane.io >/dev/null || refuse
stage=operator_rollout
wait_api -n flux-system rollout status deployment/flux-operator --timeout=180s >/dev/null || refuse
stage=controller_readiness
api create --field-manager=platform-recovery -f "$work/controllers.json" -o json >"$work/created-instance.json" || refuse
wait_created "" 180 \
  crd/kustomizations.kustomize.toolkit.fluxcd.io crd/ocirepositories.source.toolkit.fluxcd.io >/dev/null || refuse
wait_api wait --for=condition=Established --timeout=180s \
  crd/kustomizations.kustomize.toolkit.fluxcd.io crd/ocirepositories.source.toolkit.fluxcd.io >/dev/null || refuse
wait_created flux-system 180 \
  deployment/source-controller deployment/kustomize-controller deployment/helm-controller deployment/notification-controller >/dev/null || refuse

verify_deployments || refuse
stage=probe
probe() {
  jq -nc --arg name "$1" --argjson suspended "$2" '
    {apiVersion:"kustomize.toolkit.fluxcd.io/v1",kind:"Kustomization",
     metadata:{name:$name,namespace:"flux-system"},
     spec:{interval:"5m",path:"./clusters/prod",prune:false,suspend:$suspended,
           sourceRef:{kind:"OCIRepository",name:"flux-system"}}}
  ' | api create --dry-run=server -f -
}
active=false
for _ in {1..10}; do
  if probe flux-system true >/dev/null && expect_denial probe flux-system false && expect_denial probe another-root true; then
    active=true
    break
  fi
  sleep 1
done
[[ "$active" == true ]] || refuse

stage=sync
# Install the hold patches at creation and add only sync once the API proves
# the policy is active. The operator owns the live patch list after reconciliation.
api -n flux-system get "$instance_resource" -o json | jq -ce --slurpfile created "$work/created-instance.json" \
  --slurpfile desired "$work/sync.json" '
  $desired[0].spec as $plan |
  select(.kind=="FluxInstance" and .metadata.name=="flux" and .metadata.namespace=="flux-system" and
    .metadata.deletionTimestamp==null and (.metadata.uid|type=="string" and length>0) and
    .metadata.uid==$created[0].metadata.uid and .spec.sync==null and
    .spec.kustomize.patches==$plan.kustomize.patches and .spec.distribution.registry==$plan.distribution.registry and
    .spec.distribution.version==$plan.distribution.version and (.spec.distribution.artifact // "")=="") |
  [{op:"test",path:"/metadata/uid",value:.metadata.uid},
   {op:"test",path:"/spec",value:.spec},
   {op:"add",path:"/spec/sync",value:$plan.sync}]
' >"$work/enable-sync.json" || refuse
api -n flux-system patch "$instance_resource" --type=json --patch-file "$work/enable-sync.json" >/dev/null || refuse

stage=source
wait_created flux-system 180 "$source_resource" "$root_resource" >/dev/null || refuse
wait_api -n flux-system wait --for=condition=Ready --timeout=240s "$source_resource" >/dev/null || refuse
stage=held
# Source readiness and the complete hold are read from different API objects.
# Give those readbacks time to converge after the initial readiness watch.
held_deadline=$((SECONDS + 30))
until verify_held; do
  ((SECONDS < held_deadline)) || refuse
  sleep 1
done
((SECONDS <= held_deadline)) || refuse
printf '%s\n' RECOVERY_FLUX=STAGED_SUSPENDED >&3
