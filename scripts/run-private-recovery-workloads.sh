#!/usr/bin/env bash
# Start or stop the separately approved workload batch on a recovered target.
set +x
set -Eeuo pipefail
umask 077
export LC_ALL=C
exec 3>&1 2>/dev/null

refuse() {
  printf '{"status":"refused","reason":"%s"}\n' "$1" >&3
  exit 1
}
report() { printf '{"status":"%s","generation_sha256":"%s"}\n' "$1" "$generation" >&3; }
trap 'refuse workload_operation_error' ERR
[[ $# == 7 ]] || refuse runner_configuration
trust=$1 candidate=$2 cutoff=$3 media=$4 runner=$5 generation=$6
case "$7" in
  --activate-private)
    phase=activation
    operation=activate_private
    role=activator
    ;;
  --rollback-private)
    phase=rollback
    operation=rollback_private
    role=rollback
    ;;
  *) refuse runner_configuration ;;
esac
[[ "$generation" =~ ^[a-f0-9]{64}$ ]] || refuse runner_configuration
root=$(CDPATH='' cd -- "${BASH_SOURCE[0]%/*}" && pwd -P)
namespace=platform-recovery-workloads
uid_pattern='^[a-f0-9]{8}(-[a-f0-9]{4}){3}-[a-f0-9]{12}$'
own_dir() { [[ "$1" == /* && -d "$1" && ! -L "$1" && -O "$1" && $(stat -c '%a' "$1") == 700 ]]; }
regular() { [[ -f "$1" && ! -L "$1" && -s "$1" && $(stat -c '%s' "$1") -le "$2" ]]; }
digest() {
  local result
  result=$(sha256sum <"$1") || return
  printf '%s\n' "${result%% *}"
}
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
scratch=${RECOVERY_REQUEST_WORK:-$volatile}
state="$runner/state"
source="$volatile/bootstrap-$target/private-api/$role"
consume_identity() {
  if [[ ! -e "$source" && ! -L "$source" ]]; then return 0; fi
  own_dir "$volatile/bootstrap-$target" && own_dir "${source%/*}" && own_dir "$source" &&
    [[ $(stat -f -c '%T' "$source") == tmpfs ]] || return 1
  rm -f -- "$source/client.crt" "$source/client.key" "$source/handoff.json" && rmdir -- "$source"
}
own_dir "$state" && own_dir "$volatile" && own_dir "$scratch" &&
  [[ ! "$state" -ef "$volatile" && $(stat -f -c '%T' "$volatile") == tmpfs && $(stat -f -c '%T' "$scratch") == tmpfs ]] ||
  refuse runner_configuration
case $(stat -f -c '%T' "$state") in tmpfs | ramfs) refuse runner_state ;; esac
awk 'NR > 1 {exit 1} END {if (NR == 0) exit 1}' /proc/swaps || refuse volatile_storage
IFS= read -r core_pattern </proc/sys/kernel/core_pattern || refuse volatile_storage
[[ "$core_pattern" != '|'* ]] || refuse volatile_storage
ulimit -c 0 || refuse volatile_storage

workspace=$(mktemp -d "$scratch/$phase.XXXXXXXX") || refuse volatile_storage
remove_workspace() { rm -rf -- "$workspace" && [[ ! -e "$workspace" ]]; }
trap 'remove_workspace || :' EXIT
trap 'exit 130' INT
trap 'exit 143' TERM
mkdir "$workspace/home" "$workspace/tmp"
for entry in "$phase.json:2048" "$phase.sig:1024" approver.pem:8192 target.json:8192; do
  regular "$runner/${entry%:*}" "${entry#*:}" || refuse authorization
  cp -- "$runner/${entry%:*}" "$workspace/"
done
regular "$trust/signer.pem" 8192 || refuse authorization
cp -- "$trust/signer.pem" "$workspace/signer.pem"
permit="$workspace/$phase.json"
canonical "$permit" || refuse authorization
keydigest() { openssl pkey -pubin -in "$1" -outform DER | sha256sum; }
approver=$(keydigest "$workspace/approver.pem") || refuse authorization
signer=$(keydigest "$workspace/signer.pem") || refuse authorization
[[ "$approver" != "$signer" ]] || refuse authorization
openssl dgst -sha256 -sigopt rsa_padding_mode:pss -sigopt rsa_mgf1_md:sha256 -sigopt rsa_pss_saltlen:32 \
  -verify "$workspace/approver.pem" -signature "$workspace/$phase.sig" "$permit" >/dev/null || refuse authorization
jq -e --arg generation "$generation" --arg target "$target" --arg operation "$operation" '
  ["expires_at","generation_sha256","namespace_uid","not_before","operation","schema","target_config_sha256","target_id"] as $common |
  (if $operation=="activate_private" then ["boundary_sha256","restored_receipt_sha256","workloads_sha256"]
   else ["activation_receipt_sha256"] end) as $bindings |
  keys==($common+$bindings|sort) and
  .schema==1 and .operation==$operation and .generation_sha256==$generation and .target_id==$target and
  all(.[$bindings[],"target_config_sha256"]; type=="string" and test("\\A[0-9a-f]{64}\\z"))
' "$permit" >/dev/null || refuse authorization
permit_sha=$(digest "$permit")
namespace_uid=$(jq -er '.namespace_uid' "$permit")
[[ "$namespace_uid" =~ $uid_pattern ]] || refuse authorization
before=$(epoch "$(jq -er '.not_before' "$permit")") || refuse authorization
expires=$(epoch "$(jq -er '.expires_at' "$permit")") || refuse authorization
((before < expires && expires - before <= 14400)) || refuse authorization
[[ $(digest "$workspace/target.json") == "$(jq -er '.target_config_sha256' "$permit")" ]] || refuse authorization

# Restore, activation and rollback all take the same target lock.
lock="$state/target.lock"
[[ -f "$lock" && ! -L "$lock" && -O "$lock" ]] || refuse restore_state
exec 9>>"$lock"
flock -n 9 || {
  report in_progress
  exit 1
}
restored="$state/receipt.json"
regular "$restored" 1024 || refuse restore_state
canonical "$restored" || refuse restore_state
jq -e --arg generation "$generation" --arg target "$target" '
  keys==["cutover","generation_sha256","mail","openbao","permit_sha256","platform","schema","sops","status","target_id"] and
  .schema==2 and .status=="restored_held" and .target_id==$target and .generation_sha256==$generation and
  .platform=="workloads_held" and .openbao=="restored" and .mail=="restored" and .sops=="source_verified" and .cutover=="held"
' "$restored" >/dev/null || refuse restore_state
activation_receipt="$state/activation-receipt.json"
rollback_receipt="$state/rollback-receipt.json"
receipt="$state/$phase-receipt.json"
rollback_plan='null'
receipt_json() {
  jq -ncjS --arg generation "$generation" --arg target "$target" --arg permit "$permit_sha" --arg status "$1" \
    --argjson deployments "$rollback_plan" '
    {schema:1,generation_sha256:$generation,target_id:$target,permit_sha256:$permit,status:$status,cutover:"held"}
    + (if $deployments==null then {} else {deployments:$deployments} end)'
}
if [[ "$phase" == activation ]]; then
  [[ $(digest "$restored") == "$(jq -er '.restored_receipt_sha256' "$permit")" ]] || refuse authorization
  if [[ -e "$rollback_receipt" || -L "$rollback_receipt" ]]; then
    report operator_review_required
    exit 1
  fi
  if [[ -e "$receipt" || -L "$receipt" ]]; then
    if regular "$receipt" 1024 && cmp -s "$receipt" <(receipt_json private_workloads_ready); then
      report private_workloads_ready
      exit 0
    fi
    report operator_review_required
    exit 1
  fi
  activation_sha=$permit_sha
else
  if ! regular "$activation_receipt" 1024 || ! canonical "$activation_receipt"; then refuse restore_state; fi
  [[ $(digest "$activation_receipt") == "$(jq -er '.activation_receipt_sha256' "$permit")" ]] || refuse authorization
  activation_sha=$(jq -er --arg gen "$generation" --arg target "$target" '
    select(keys==["cutover","generation_sha256","permit_sha256","schema","status","target_id"] and
      .schema==1 and .cutover=="held" and .generation_sha256==$gen and .target_id==$target and
      (.status | IN("running","private_workloads_ready"))) |
    .permit_sha256 | select(test("\\A[a-f0-9]{64}\\z"))
  ' "$activation_receipt") || refuse restore_state
  if [[ -e "$receipt" || -L "$receipt" ]]; then
    if ! regular "$receipt" 65536 || ! canonical "$receipt"; then refuse restore_state; fi
    rollback_plan=$(jq -ce --arg uid "$uid_pattern" '
      .deployments | select(type=="object" and
        all(to_entries[]; (.key | test("\\A[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?\\z")) and
          (.value | type=="string" and test($uid))))
    ' "$receipt") || refuse restore_state
    if cmp -s "$receipt" <(receipt_json private_workloads_stopped); then
      consume_identity || refuse rollback_identity
      report private_workloads_stopped
      exit 0
    fi
    if ! cmp -s "$receipt" <(receipt_json running); then
      report operator_review_required
      exit 1
    fi
  fi
fi
now=$(date -u +%s)
((before <= now && now < expires)) || refuse authorization

own_dir "$media" && [[ ! "$media" -ef "$trust" && ! -L "$media/blobs" && ! -L "$media/blobs/sha256" ]] ||
  refuse workload_media
if [[ "$phase" == activation ]]; then
  bash "$root/recovery-capsule.sh" preflight "$trust" "$candidate" "$cutoff" "$generation" "$media" \
    </dev/null >/dev/null 3>&- 9>&- || refuse generation_unavailable_or_unverified
else
  bash "$root/recovery-capsule.sh" verify-control "$trust" "$candidate" "$generation" \
    </dev/null >/dev/null 3>&- 9>&- || refuse generation_unavailable_or_unverified
fi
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
regular "$workloads" 2097152 && [[ $(digest "$boundary") == "$boundary_sha" ]] ||
  refuse workload_media
if [[ "$phase" == activation ]]; then
  [[ "$workload_sha" == "$(jq -er '.workloads_sha256' "$permit")" &&
  "$boundary_sha" == "$(jq -er '.boundary_sha256' "$permit")" ]] || refuse workload_media
fi
cp -- "$workloads" "$workspace/workloads.json"
workloads="$workspace/workloads.json"
[[ $(digest "$workloads") == "$workload_sha" ]] || refuse workload_media
jq -es --arg namespace "$namespace" --slurpfile closure "$catalog" -f "$root/validate-private-recovery-workloads.jq" \
  "$workloads" >/dev/null || refuse workload_media
kubectl=$(pinned_tool kubectl) || refuse workload_media
verifier=$(pinned_tool verify-recovery-target) || refuse workload_media

# The restore worker stages a distinct identity after it confirms the Flux hold.
own_dir "$volatile/bootstrap-$target" && own_dir "${source%/*}" && own_dir "$source" &&
  [[ $(stat -f -c '%T' "$source") == tmpfs ]] || refuse "${phase}_identity"
mkdir "$workspace/client"
for name in client.crt client.key handoff.json; do
  asset_path="$source/$name"
  regular "$asset_path" 16384 && [[ -O "$asset_path" && $(stat -c '%a:%h' "$asset_path") == 600:1 ]] ||
    refuse "${phase}_identity"
  cp -- "$asset_path" "$workspace/client/$name"
done
handoff="$workspace/client/handoff.json"
canonical "$handoff" || refuse "${phase}_identity"
staged_expiry=$(jq -er --arg uid "$namespace_uid" '
  select(keys==["expires_at_epoch","namespace_uid","schema"] and .schema==1 and .namespace_uid==$uid) |
  .expires_at_epoch | select(type=="number" and .>0 and .<=9999999999 and floor==.)
' "$handoff") || refuse "${phase}_identity"
(($(date -u +%s) < staged_expiry)) || refuse "${phase}_credential_expired"
isolated_env=(env -i "PATH=$PATH" "HOME=$workspace/home" "TMPDIR=$workspace/tmp" LC_ALL=C)
readback=$("${isolated_env[@]}" "$verifier" "--$role" "$target" "$workspace/target.json" "$workspace/client" "$namespace_uid" \
  </dev/null 3>&- 9>&-) || refuse "${phase}_identity"
[[ "$readback" == "RECOVERY_TARGET=VERIFIED_PRIVATE_API ${role}_expires=$staged_expiry" ]] || refuse "${phase}_identity"
deadline=$expires
if ((staged_expiry < deadline)); then deadline=$staged_expiry; fi
kubeconfig="$workspace/client/kubeconfig"
bash "$root/recovery-kubeconfig.sh" "$workspace/target.json" "$role" >"$kubeconfig" || refuse "${phase}_identity"
api() {
  "${isolated_env[@]}" "$kubectl" --kubeconfig "$kubeconfig" --request-timeout=12s "$@" 3>&- 9>&-
}
deny() {
  local result
  if result=$(api auth can-i "$@"); then return 1; fi
  [[ "$result" == no ]]
}
record() {
  local next
  next=$(mktemp "$state/.$phase.XXXXXXXX") || return
  receipt_json "$1" >"$next" && mv -fT -- "$next" "$receipt" && sync -f -- "$state"
}
flux_held() {
  api -n flux-system get kustomizations.kustomize.toolkit.fluxcd.io/flux-system -o json | jq -e '
    .kind=="Kustomization" and .metadata.name=="flux-system" and .metadata.namespace=="flux-system" and
    .metadata.deletionTimestamp==null and .spec.suspend==true and (.status.lastAppliedRevision // "")==""
  ' >/dev/null
}

# Read only objects bound to the approved activation. Kubernetes supplies
# the current resourceVersion used for each conditional scale operation.
rollback_batch() {
  api get namespace "$namespace" -o json | jq -e --arg uid "$namespace_uid" --arg ns "$namespace" '
    .kind=="Namespace" and .metadata.name==$ns and .metadata.uid==$uid and
    .metadata.deletionTimestamp==null and .status.phase=="Active"
  ' >/dev/null || return 1
  api -n "$namespace" get deployments -o json | jq -ce --arg ns "$namespace" --arg activation "$activation_sha" \
    --arg uid "$uid_pattern" --slurpfile approved "$workloads" '
    ($approved[0].items | INDEX(.metadata.name)) as $batch |
    .items |
    select(type=="array" and (map(.metadata.name)|length==(unique|length)) and all(.[]; .metadata.name as $name |
      .kind=="Deployment" and .metadata.namespace==$ns and $batch[$name]!=null and
      .metadata.deletionTimestamp==null and .metadata.annotations["recovery.devantler.tech/activation-sha256"]==$activation and
      (.metadata.uid|type=="string" and test($uid)) and
      (.metadata.resourceVersion|type=="string" and test("\\A[A-Za-z0-9._:-]{1,128}\\z")) and
      (.spec.replicas|type=="number" and .>=0 and floor==.))) |
    map({name:.metadata.name,uid:.metadata.uid,version:.metadata.resourceVersion,desired:.spec.replicas,
         stopped:(.spec.replicas==0 and (.status.replicas // 0)==0 and .status.observedGeneration==.metadata.generation)}) |
    sort_by(.name)
  '
}

run_rollback() {
  if ! deny create deployments.apps -n "$namespace" || ! deny delete deployments.apps -n "$namespace" ||
    ! deny update deployments.apps -n "$namespace" || ! deny patch deployments.apps -n "$namespace" ||
    ! deny update deployments.apps --subresource=scale -n "$namespace" ||
    ! deny update deployments.apps --subresource=scale -n default ||
    ! deny get secrets -n "$namespace" || ! deny get secrets --all-namespaces; then
    refuse rollback_identity
  fi
  flux_held || refuse private_boundary
  local batch plan latest name version replicas
  batch=$(rollback_batch) || refuse rollback_target
  plan=$(jq -cjS 'map({key:.name,value:.uid})|from_entries' <<<"$batch") || refuse rollback_target
  if [[ "$rollback_plan" == null ]]; then
    rollback_plan=$plan
  elif [[ "$rollback_plan" != "$plan" ]]; then
    refuse rollback_target
  fi
  local -a names
  mapfile -t names < <(jq -r 'keys[]' <<<"$plan")
  for name in "${names[@]}"; do
    [[ $(api auth can-i update "deployments.apps/$name" --subresource=scale -n "$namespace") == yes ]] ||
      refuse rollback_identity
  done
  (($(date -u +%s) < deadline)) || refuse rollback_credential_expired
  record running || refuse runner_state

  # A retry keeps the original live UIDs and monotonically converges to zero.
  # Any replacement under the same name must pass a new operator review.
  while (($(date -u +%s) < deadline)); do
    batch=$(rollback_batch) || return 1
    latest=$(jq -cjS 'map({key:.name,value:.uid})|from_entries' <<<"$batch") || return 1
    [[ "$latest" == "$rollback_plan" ]] || return 1
    if jq -e 'all(.[]; .stopped)' <<<"$batch" >/dev/null &&
      api -n "$namespace" get pods -o json | jq -e '.items==[]' >/dev/null; then
      flux_held && (($(date -u +%s) < deadline)) || return 1
      record private_workloads_stopped && consume_identity && remove_workspace || return 1
      report private_workloads_stopped
      return
    fi
    while IFS=$'\t' read -r name version replicas; do
      (($(date -u +%s) < deadline)) || return 1
      api -n "$namespace" scale "deployment.apps/$name" --resource-version="$version" \
        --current-replicas="$replicas" --replicas=0 >/dev/null || return 1
    done < <(jq -r '.[]|select(.desired>0)|[.name,.version,.desired]|@tsv' <<<"$batch")
    sleep 1
  done
  return 1
}

if [[ "$phase" == rollback ]]; then
  if ! run_rollback; then
    report operator_review_required
    exit 1
  fi
  exit
fi

[[ $(api auth can-i create deployments.apps -n "$namespace") == yes ]] || refuse activation_identity
if ! deny create pods -n "$namespace" || ! deny create pods --subresource=exec -n "$namespace" ||
  ! deny create services -n "$namespace" || ! deny get secrets --all-namespaces ||
  ! deny get secrets -n "$namespace" || ! deny list secrets -n "$namespace" ||
  ! deny delete deployments.apps -n "$namespace" || ! deny update deployments.apps --subresource=scale -n "$namespace" ||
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
        # Kubernetes defaults omitted policy selectors to empty objects.
        def comparable_spec:
          if $kind=="ValidatingAdmissionPolicy" and (.matchConstraints | type=="object") then
            .matchConstraints |= ({namespaceSelector:{},objectSelector:{}} + .)
          else . end;
        ($boundary[0].items[]|select(.kind==$kind)) as $expected |
        .kind==$kind and .metadata.name==$expected.metadata.name and .metadata.deletionTimestamp==null and
        (.spec|comparable_spec)==($expected.spec|comparable_spec)
      ' >/dev/null || return 1
  done
  flux_held || return 1
  api -n "$namespace" get services -o json | jq -e '.items==[]' >/dev/null
}
compiled="$workspace/approved-workloads.json"
jq -c --arg activation "$activation_sha" '
  .items[].metadata.annotations={"recovery.devantler.tech/activation-sha256":$activation}
' "$workloads" >"$compiled" || refuse workload_media
held_boundary || refuse private_boundary
api -n "$namespace" get deployments,pods -o json | jq -e '.items==[]' >/dev/null || refuse activation_target_occupied
api create --dry-run=server -f "$compiled" >/dev/null || refuse workload_admission
held_boundary || refuse private_boundary
(($(date -u +%s) < deadline)) || refuse activation_identity

mutate() {
  consume_identity || return 1
  api create -f "$compiled" >/dev/null || return 1
  local name remaining
  local -a names
  mapfile -t names < <(jq -r '.items[].metadata.name' "$workloads")
  for name in "${names[@]}"; do
    remaining=$((deadline - $(date -u +%s)))
    ((remaining > 0)) || return 1
    "${isolated_env[@]}" timeout --kill-after=5s "$remaining" "$kubectl" --kubeconfig "$kubeconfig" --request-timeout=0 \
      -n "$namespace" rollout status "deployment/$name" --timeout="${remaining}s" </dev/null >/dev/null 3>&- 9>&- ||
      return 1
  done
  api -n "$namespace" get deployments -o json | jq -e --slurpfile workloads "$compiled" '
    .items as $live | ($workloads[0].items | INDEX(.metadata.name)) as $expected |
    ($live | map(.metadata.name) | sort) == ($expected | keys) and
    all($live[]; . as $deployment | $expected[.metadata.name] as $wanted |
      .metadata.deletionTimestamp==null and
      .metadata.annotations["recovery.devantler.tech/activation-sha256"]==
        $wanted.metadata.annotations["recovery.devantler.tech/activation-sha256"] and
      .status.observedGeneration==.metadata.generation and
      .spec.replicas==$wanted.spec.replicas and .status.updatedReplicas==.spec.replicas and
      .status.availableReplicas==.spec.replicas and
      .spec.template.spec.automountServiceAccountToken==false and
      (.spec.template.spec.volumes // [])==[] and
      (.spec.template.spec.containers|map({name,image,imagePullPolicy}))==
        ($wanted.spec.template.spec.containers|map({name,image,imagePullPolicy})))
  ' >/dev/null || return 1
  (($(date -u +%s) < deadline)) && held_boundary
}
record running || refuse runner_state
if ! mutate || ! remove_workspace || ! record private_workloads_ready; then
  report operator_review_required
  exit 1
fi
report private_workloads_ready
