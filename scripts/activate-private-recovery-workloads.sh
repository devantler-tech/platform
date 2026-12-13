#!/usr/bin/env bash
# Apply only the separately approved private workload batch on a recovered target.
set +x
set -Eeuo pipefail
umask 077
export LC_ALL=C
exec 3>&1 2>/dev/null

refuse() { printf '{"status":"refused","reason":"%s"}\n' "$1" >&3; exit 1; }
report() { printf '{"status":"%s","generation_sha256":"%s"}\n' "$1" "$generation" >&3; }
trap 'refuse activation_error' ERR
[[ $# == 6 ]] || refuse runner_configuration
trust=$1 candidate=$2 cutoff=$3 media=$4 runner=$5 generation=$6
[[ "$generation" =~ ^[a-f0-9]{64}$ ]] || refuse runner_configuration
root=$(CDPATH='' cd -- "${BASH_SOURCE[0]%/*}" && pwd -P)
namespace=platform-recovery-workloads
uid_pattern='^[a-f0-9]{8}(-[a-f0-9]{4}){3}-[a-f0-9]{12}$'
own_dir() { [[ "$1" == /* && -d "$1" && ! -L "$1" && -O "$1" && $(stat -c '%a' "$1") == 700 ]]; }
regular() { [[ -f "$1" && ! -L "$1" && -s "$1" && $(stat -c '%s' "$1") -le "$2" ]]; }
digest() { local result; result=$(sha256sum <"$1") || return; printf '%s\n' "${result%% *}"; }
canonical() {
  cmp -s -- "$1" <(jq -cjS -s 'if length==1 then .[0] else error("expected one object") end' "$1")
}
epoch() {
  local normalized
  [[ "$1" =~ ^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}Z$ ]] || return 1
  normalized=$(date -u -d "$1" +'%s %Y-%m-%dT%H:%M:%SZ') || return 1
  [[ "${normalized#* }" == "$1" ]] || return 1
  printf '%s\n' "${normalized%% *}"
}

own_dir "$trust" && own_dir "$runner" && [[ ! "$runner" -ef "$trust" ]] || refuse runner_configuration
settings="$runner/settings.json"
regular "$settings" 2048 || refuse runner_configuration
canonical "$settings" || refuse runner_configuration
target=$(jq -er 'select(.schema==1)|.target_id' "$settings") || refuse runner_configuration
[[ "$target" =~ ^dr-[a-z0-9][a-z0-9-]{0,62}$ ]] || refuse runner_configuration
volatile=$(jq -er '.volatile_parent' "$settings")
state="$runner/state"
own_dir "$state" && own_dir "$volatile" && [[ ! "$state" -ef "$volatile" && $(stat -f -c '%T' "$volatile") == tmpfs ]] ||
  refuse runner_configuration
case $(stat -f -c '%T' "$state") in tmpfs | ramfs) refuse runner_state ;; esac
awk 'NR > 1 {exit 1} END {if (NR == 0) exit 1}' /proc/swaps || refuse volatile_storage
IFS= read -r core_pattern </proc/sys/kernel/core_pattern || refuse volatile_storage
[[ "$core_pattern" != '|'* ]] || refuse volatile_storage
ulimit -c 0 || refuse volatile_storage

workspace=$(mktemp -d "$volatile/activate.XXXXXXXX") || refuse volatile_storage
remove_workspace() { rm -rf -- "$workspace" && [[ ! -e "$workspace" ]]; }
trap 'remove_workspace || :' EXIT
trap 'exit 130' INT
trap 'exit 143' TERM
mkdir "$workspace/home" "$workspace/tmp"
for entry in activation.json:2048 activation.sig:1024 approver.pem:8192 target.json:8192; do
  regular "$runner/${entry%:*}" "${entry#*:}" || refuse authorization
  cp -- "$runner/${entry%:*}" "$workspace/"
done
regular "$trust/signer.pem" 8192 || refuse authorization
cp -- "$trust/signer.pem" "$workspace/signer.pem"
permit="$workspace/activation.json"
canonical "$permit" || refuse authorization
keydigest() { openssl pkey -pubin -in "$1" -outform DER | sha256sum; }
approver=$(keydigest "$workspace/approver.pem") || refuse authorization
signer=$(keydigest "$workspace/signer.pem") || refuse authorization
[[ "$approver" != "$signer" ]] || refuse authorization
openssl dgst -sha256 -sigopt rsa_padding_mode:pss -sigopt rsa_mgf1_md:sha256 -sigopt rsa_pss_saltlen:32 \
  -verify "$workspace/approver.pem" -signature "$workspace/activation.sig" "$permit" >/dev/null || refuse authorization
jq -e --arg generation "$generation" --arg target "$target" '
  keys==["boundary_sha256","expires_at","generation_sha256","namespace_uid","not_before","operation",
         "restored_receipt_sha256","schema","target_config_sha256","target_id","workloads_sha256"] and
  .schema==1 and .operation=="activate_private" and .generation_sha256==$generation and .target_id==$target and
  ([.boundary_sha256,.restored_receipt_sha256,.target_config_sha256,.workloads_sha256] |
    all(.[]; type=="string" and test("\\A[0-9a-f]{64}\\z")))
' "$permit" >/dev/null || refuse authorization
permit_sha=$(digest "$permit")
namespace_uid=$(jq -er '.namespace_uid' "$permit")
[[ "$namespace_uid" =~ $uid_pattern ]] || refuse authorization
before=$(epoch "$(jq -er '.not_before' "$permit")") || refuse authorization
expires=$(epoch "$(jq -er '.expires_at' "$permit")") || refuse authorization
((before < expires && expires - before <= 14400)) || refuse authorization
[[ $(digest "$workspace/target.json") == "$(jq -er '.target_config_sha256' "$permit")" ]] || refuse authorization

# Both recovery phases take the same target lock.
lock="$state/target.lock"
[[ -f "$lock" && ! -L "$lock" && -O "$lock" ]] || refuse restore_state
exec 9>>"$lock"
flock -n 9 || { report in_progress; exit 1; }
restored="$state/receipt.json"
regular "$restored" 1024 || refuse restore_state
canonical "$restored" || refuse restore_state
[[ $(digest "$restored") == "$(jq -er '.restored_receipt_sha256' "$permit")" ]] || refuse authorization
jq -e --arg generation "$generation" --arg target "$target" '
  keys==["cutover","generation_sha256","mail","openbao","permit_sha256","platform","schema","sops","status","target_id"] and
  .schema==2 and .status=="restored_held" and .target_id==$target and .generation_sha256==$generation and
  .platform=="workloads_held" and .openbao=="restored" and .mail=="restored" and .sops=="source_verified" and .cutover=="held"
' "$restored" >/dev/null || refuse restore_state
receipt="$state/activation-receipt.json"
receipt_json() {
  jq -ncjS --arg generation "$generation" --arg target "$target" --arg permit "$permit_sha" --arg status "$1" '
    {schema:1,generation_sha256:$generation,target_id:$target,permit_sha256:$permit,status:$status,cutover:"held"}'
}
if [[ -e "$receipt" || -L "$receipt" ]]; then
  if regular "$receipt" 1024 && cmp -s "$receipt" <(receipt_json private_workloads_ready); then
    report private_workloads_ready
    exit 0
  fi
  report operator_review_required
  exit 1
fi
now=$(date -u +%s)
((before <= now && now < expires)) || refuse authorization

bash "$root/recovery-capsule.sh" preflight "$trust" "$candidate" "$cutoff" "$generation" "$media" \
  </dev/null >/dev/null 3>&- 9>&- || refuse generation_unavailable_or_unverified
manifest="$candidate/generation.json"
catalog="$candidate/platform-artifacts.json"
regular "$manifest" 16384 && regular "$catalog" 2097152 &&
  [[ $(digest "$manifest") == "$generation" &&
     $(digest "$catalog") == "$(jq -er '.platform.artifact_closure_sha256' "$manifest")" ]] ||
  refuse generation_unavailable_or_unverified
asset() {
  jq -er --arg kind "$1" --arg name "$2" '
    [.artifacts[] | select(.kind==$kind and .name==$name)|.sha256] |
    if length==1 then .[0] | select(test("\\A[a-f0-9]{64}\\z")) else error("missing exact artifact") end
  ' "$catalog"
}
pinned_tool() {
  local binary expected
  expected=$(asset tool "$1") || return
  binary=$(type -P "$1") || return
  [[ "$binary" == /* && -x "$binary" ]] && regular "$binary" 134217728 &&
    [[ $(digest "$binary") == "$expected" ]] || return 1
  printf '%s\n' "$binary"
}
workload_sha=$(asset trust private-workloads.json) || refuse workload_media
boundary_sha=$(asset trust private-recovery-boundary.json) || refuse workload_media
workloads="$media/blobs/sha256/$workload_sha"
boundary="$root/private-recovery-boundary.json"
regular "$workloads" 2097152 && [[ "$workload_sha" == "$(jq -er '.workloads_sha256' "$permit")" &&
  $(digest "$workloads") == "$workload_sha" && "$boundary_sha" == "$(jq -er '.boundary_sha256' "$permit")" &&
  $(digest "$boundary") == "$boundary_sha" ]] ||
  refuse workload_media
cp -- "$workloads" "$workspace/workloads.json"
workloads="$workspace/workloads.json"
[[ $(digest "$workloads") == "$workload_sha" ]] || refuse workload_media
jq -es --arg namespace "$namespace" --slurpfile closure "$catalog" -f "$root/validate-private-recovery-workloads.jq" \
  "$workloads" >/dev/null || refuse workload_media
kubectl=$(pinned_tool kubectl) || refuse workload_media
verifier=$(pinned_tool verify-recovery-target) || refuse workload_media

# The restore worker stages a distinct identity after it confirms the Flux hold.
source="$volatile/bootstrap-$target/activate-api"
own_dir "${source%/*}" && own_dir "$source" && [[ $(stat -f -c '%T' "$source") == tmpfs ]] || refuse activation_identity
mkdir "$workspace/client"
for name in client.crt client.key handoff.json; do
  asset_path="$source/$name"
  regular "$asset_path" 16384 && [[ -O "$asset_path" && $(stat -c '%a:%h' "$asset_path") == 600:1 ]] ||
    refuse activation_identity
  cp -- "$asset_path" "$workspace/client/$name"
done
handoff="$workspace/client/handoff.json"
canonical "$handoff" || refuse activation_identity
staged_expiry=$(jq -er --arg uid "$namespace_uid" '
  select(keys==["expires_at_epoch","namespace_uid","schema"] and .schema==1 and .namespace_uid==$uid) |
  .expires_at_epoch | select(type=="number" and .>0 and .<=9999999999 and floor==.)
' "$handoff") || refuse activation_identity
(( $(date -u +%s) < staged_expiry )) || refuse activation_credential_expired
isolated_env=(env -i "PATH=$PATH" "HOME=$workspace/home" "TMPDIR=$workspace/tmp" LC_ALL=C)
readback=$("${isolated_env[@]}" "$verifier" --activator "$target" "$workspace/target.json" "$workspace/client" "$namespace_uid" \
  </dev/null 3>&- 9>&-) || refuse activation_identity
[[ "$readback" =~ ^RECOVERY_TARGET=VERIFIED_PRIVATE_API\ activator_expires=([1-9][0-9]{0,10})$ ]] || refuse activation_identity
[[ "${BASH_REMATCH[1]}" == "$staged_expiry" ]] || refuse activation_identity
deadline=$expires
if ((staged_expiry < deadline)); then deadline=$staged_expiry; fi
kubeconfig="$workspace/client/kubeconfig"
bash "$root/recovery-kubeconfig.sh" "$workspace/target.json" activator >"$kubeconfig" || refuse activation_identity
api() {
  "${isolated_env[@]}" "$kubectl" --kubeconfig "$kubeconfig" --request-timeout=12s "$@" 3>&- 9>&-
}
deny() {
  local result
  if result=$(api auth can-i "$@"); then return 1; fi
  [[ "$result" == no ]]
}
[[ $(api auth can-i create deployments.apps -n "$namespace") == yes ]] || refuse activation_identity
if ! deny create pods -n "$namespace" || ! deny create pods --subresource=exec -n "$namespace" ||
  ! deny create services -n "$namespace" || ! deny get secrets --all-namespaces ||
  ! deny get secrets -n "$namespace" || ! deny list secrets -n "$namespace" ||
  ! deny delete deployments.apps -n "$namespace" ||
  ! deny patch networkpolicies -n "$namespace" || ! deny patch namespaces ||
  ! deny patch validatingadmissionpolicies || ! deny patch kustomizations.kustomize.toolkit.fluxcd.io -n flux-system ||
  ! deny create deployments.apps -n default; then
  refuse activation_identity
fi
held_boundary() {
  api get namespace "$namespace" -o json | jq -e --arg namespace "$namespace" --arg uid "$namespace_uid" '
    .kind=="Namespace" and .metadata.name==$namespace and .metadata.uid==$uid and
    .metadata.deletionTimestamp==null and .status.phase=="Active" and
    .metadata.labels["pod-security.kubernetes.io/enforce"]=="restricted" and
    .metadata.labels["pod-security.kubernetes.io/enforce-version"]=="latest"
  ' >/dev/null || return 1
  api -n "$namespace" get networkpolicies -o json | jq -e '
    (.items|length)==1 and (.items[0] |
      .metadata.name=="deny-all" and .metadata.deletionTimestamp==null and
      .spec.podSelector=={} and (.spec.policyTypes|sort)==["Egress","Ingress"] and
      (.spec.egress // [])==[] and (.spec.ingress // [])==[])
  ' >/dev/null || return 1
  local kind
  for kind in ValidatingAdmissionPolicy ValidatingAdmissionPolicyBinding; do
    api get "${kind,,}" platform-recovery-private-pod -o json |
      jq -e --arg kind "$kind" --slurpfile boundary "$boundary" '
        ($boundary[0].items[]|select(.kind==$kind)) as $expected |
        .kind==$kind and .metadata.name==$expected.metadata.name and .metadata.deletionTimestamp==null and .spec==$expected.spec
      ' >/dev/null || return 1
  done
  api -n flux-system get kustomizations.kustomize.toolkit.fluxcd.io/flux-system -o json | jq -e '
    .kind=="Kustomization" and .metadata.name=="flux-system" and .metadata.namespace=="flux-system" and
    .metadata.deletionTimestamp==null and .spec.suspend==true and (.status.lastAppliedRevision // "")==""
  ' >/dev/null || return 1
  api -n "$namespace" get services -o json | jq -e '.items==[]' >/dev/null
}
held_boundary || refuse private_boundary
api -n "$namespace" get deployments,pods -o json | jq -e '.items==[]' >/dev/null || refuse activation_target_occupied
api create --dry-run=server -f "$workloads" >/dev/null || refuse workload_admission
held_boundary || refuse private_boundary
(( $(date -u +%s) < deadline )) || refuse activation_identity

record() {
  local next
  next=$(mktemp "$state/.activation.XXXXXXXX") || return
  receipt_json "$1" >"$next" && mv -fT -- "$next" "$receipt" && sync -f -- "$state"
}
mutate() {
  rm -- "$source/client.crt" "$source/client.key" "$source/handoff.json" && rmdir -- "$source" || return 1
  api create -f "$workloads" >/dev/null || return 1
  local name remaining
  local -a names
  mapfile -t names < <(jq -r '.items[].metadata.name' "$workloads")
  for name in "${names[@]}"; do
    remaining=$((deadline - $(date -u +%s)))
    (( remaining > 0 )) || return 1
    "${isolated_env[@]}" timeout --kill-after=5s "$remaining" "$kubectl" --kubeconfig "$kubeconfig" --request-timeout=0 \
      -n "$namespace" rollout status "deployment/$name" --timeout="${remaining}s" </dev/null >/dev/null 3>&- 9>&- ||
      return 1
  done
  api -n "$namespace" get deployments -o json | jq -e --slurpfile workloads "$workloads" '
    .items as $live | ($workloads[0].items | INDEX(.metadata.name)) as $expected |
    ($live | map(.metadata.name) | sort) == ($expected | keys) and
    all($live[]; . as $deployment | $expected[.metadata.name] as $wanted |
      .metadata.deletionTimestamp==null and .status.observedGeneration==.metadata.generation and
      .spec.replicas==$wanted.spec.replicas and .status.updatedReplicas==.spec.replicas and
      .status.availableReplicas==.spec.replicas and
      .spec.template.spec.automountServiceAccountToken==false and
      (.spec.template.spec.volumes // [])==[] and
      (.spec.template.spec.containers|map({name,image,imagePullPolicy}))==
        ($wanted.spec.template.spec.containers|map({name,image,imagePullPolicy})))
  ' >/dev/null || return 1
  (( $(date -u +%s) < deadline )) && held_boundary
}
record running || refuse runner_state
if ! mutate || ! remove_workspace || ! record private_workloads_ready; then
  report operator_review_required
  exit 1
fi
report private_workloads_ready
