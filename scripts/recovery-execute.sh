#!/usr/bin/env bash
# Only recovery-request supplies the generation. The dedicated service owns all other inputs.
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
report_review_reason() {
  printf '{"status":"operator_review_required","generation_sha256":"%s","reason":"%s"}\n' "$generation" "$1" >&3
}
trap 'refuse executor_error' ERR
[[ $# == 6 ]] || refuse runner_configuration
trust=$1 candidate=$2 cutoff=$3 media=$4 runner=$5 generation=$6
[[ "$generation" =~ ^[0-9a-f]{64}$ ]] || refuse runner_configuration
script_dir=$(CDPATH='' cd -- "${BASH_SOURCE[0]%/*}" && pwd -P)
for tool in jq openssl sha256sum stat date cmp flock sync timeout awk; do
  command -v "$tool" >/dev/null || refuse runner_configuration
done

private_dir() {
  [[ "$1" == /* && -d "$1" && ! -L "$1" && -O "$1" && $(stat -c '%a' -- "$1") == 700 ]]
}
regular() { [[ -f "$1" && ! -L "$1" && -s "$1" && $(stat -c '%s' -- "$1") -le "$2" ]]; }
digest() {
  local result
  result=$(sha256sum <"$1") || return
  printf '%s\n' "${result%% *}"
}
canonical_json() {
  regular "$1" "$2" &&
    cmp -s -- "$1" <(jq -cjS -s 'if length == 1 then .[0] else error("expected one object") end' "$1" 2>/dev/null)
}
public_key_digest() {
  openssl pkey -pubin -in "$1" -outform DER | sha256sum
}
epoch() {
  local parsed
  [[ "$1" =~ ^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}Z$ ]] || return 1
  parsed=$(date -u -d "$1" +'%s %Y-%m-%dT%H:%M:%SZ') || return
  [[ "${parsed#* }" == "$1" ]] || return 1
  printf '%s\n' "${parsed%% *}"
}

private_dir "$trust" && private_dir "$runner" && [[ ! "$runner" -ef "$trust" ]] || refuse runner_configuration
settings="$runner/settings.json"
canonical_json "$settings" 2048 || refuse runner_configuration
jq -e 'keys == ["aws_profile","schema","target_id","volatile_parent"] and .schema == 1 and
    (.aws_profile | type == "string" and test("\\A[A-Za-z0-9][A-Za-z0-9_.-]*\\z")) and
    (.target_id | type == "string" and test("\\Adr-[a-z0-9][a-z0-9-]{0,62}\\z")) and
    (.volatile_parent | type == "string" and startswith("/"))' "$settings" >/dev/null || refuse runner_configuration
target=$(jq -er '.target_id' "$settings")
volatile_parent=$(jq -er '.volatile_parent' "$settings")
scratch=${RECOVERY_REQUEST_WORK:-$volatile_parent}
profile=$(jq -er '.aws_profile' "$settings")
state="$runner/state"
private_dir "$state" || refuse runner_configuration
private_dir "$volatile_parent" || refuse runner_configuration
private_dir "$scratch" || refuse runner_configuration
[[ ! "$state" -ef "$volatile_parent" && $(stat -f -c '%T' -- "$volatile_parent") == tmpfs &&
$(stat -c '%d' -- "$scratch") == "$(stat -c '%d' -- "$volatile_parent")" ]] || refuse runner_configuration
case $(stat -f -c '%T' -- "$state") in tmpfs | ramfs) refuse runner_state ;; esac
# Anonymous process memory and tmpfs can both reach disk through swap.
awk 'NR > 1 {exit 1} END {if (NR == 0) exit 1}' /proc/swaps || refuse volatile_storage
IFS= read -r core_pattern </proc/sys/kernel/core_pattern || refuse volatile_storage
[[ "$core_pattern" != '|'* ]] || refuse volatile_storage
ulimit -c 0 || refuse volatile_storage

workspace=
staged_private_api=
remove_workspace() {
  if [[ -n "$workspace" ]]; then
    rm -rf -- "$workspace" && [[ ! -e "$workspace" ]] || return 1
    workspace=
  fi
}
cleanup() {
  if [[ -n "$staged_private_api" ]]; then rm -rf -- "$staged_private_api" || :; fi
  remove_workspace || :
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM
workspace=$(mktemp -d "$scratch/recovery-run.XXXXXXXX") || refuse volatile_storage

for entry in permit.json:2048 permit.sig:1024 approver.pem:8192; do
  regular "$runner/${entry%:*}" "${entry#*:}" || refuse authorization
done
regular "$trust/signer.pem" 8192 || refuse authorization
cp -- "$runner/permit.json" "$runner/permit.sig" "$runner/approver.pem" "$trust/signer.pem" "$workspace/"
permit="$workspace/permit.json"
signature="$workspace/permit.sig"
approver="$workspace/approver.pem"
canonical_json "$permit" 2048 || refuse authorization
approver_key=$(public_key_digest "$approver") || refuse authorization
generation_key=$(public_key_digest "$workspace/signer.pem") || refuse authorization
[[ "$approver_key" != "$generation_key" ]] || refuse authorization
openssl dgst -sha256 -sigopt rsa_padding_mode:pss -sigopt rsa_mgf1_md:sha256 -sigopt rsa_pss_saltlen:32 \
  -verify "$approver" -signature "$signature" "$permit" >/dev/null || refuse authorization
jq -e --arg generation "$generation" --arg target "$target" '
  keys == ["aws_config_sha256","expires_at","generation_sha256","mail_storage_sha256","not_before","openbao_storage_sha256",
    "operation","schema","target_config_sha256","target_id"] and
  .schema == 3 and .operation == "restore_isolated" and .generation_sha256 == $generation and .target_id == $target and
  ([.aws_config_sha256,.mail_storage_sha256,.openbao_storage_sha256,.target_config_sha256] |
    all(.[]; type == "string" and test("\\A[0-9a-f]{64}\\z")))
' "$permit" >/dev/null || refuse authorization
not_before=$(epoch "$(jq -er '.not_before' "$permit")") || refuse authorization
expires=$(epoch "$(jq -er '.expires_at' "$permit")") || refuse authorization
now=$(date -u +%s)
((not_before <= now && now < expires && expires - not_before <= 14400)) || refuse authorization
permit_digest=$(digest "$permit")
expected_config=$(jq -er '.aws_config_sha256' "$permit")
expected_target=$(jq -er '.target_config_sha256' "$permit")
expected_storage=$(jq -er '.openbao_storage_sha256' "$permit")
expected_mail=$(jq -er '.mail_storage_sha256' "$permit")

lock="$state/target.lock"
[[ ! -L "$lock" && (! -e "$lock" || (-f "$lock" && -O "$lock")) ]] || refuse runner_configuration
exec 9>>"$lock"
flock -n 9 || {
  report in_progress
  exit 1
}
receipt="$state/receipt.json"
progress="$state/restore-progress.json"
if [[ -e "$receipt" || -L "$receipt" ]]; then
  if canonical_json "$receipt" 1024 &&
    outcome=$(jq -er --arg generation "$generation" --arg target "$target" --arg permit "$permit_digest" '
      {schema:2,generation_sha256:$generation,permit_sha256:$permit,target_id:$target} as $base |
      if .==($base+{status:"restored_held",platform:"workloads_held",sops:"source_verified",
          openbao:"restored",mail:"restored",cutover:"held"}) then "restored_held"
      elif (.reason | IN("flux_operator_rollout","flux_controller_readiness")) and
        .==($base+{status:"running",reason:.reason}) then .reason
      else empty end
    ' "$receipt"); then
    if [[ "$outcome" == restored_held ]]; then
      report restored_held
      exit 0
    fi
    report_review_reason "$outcome"
    exit 1
  fi
  report operator_review_required
  exit 1
fi
if [[ -e "$progress" || -L "$progress" ]]; then
  report operator_review_required
  exit 1
fi

record() {
  local next
  next=$(mktemp "$state/.receipt.XXXXXXXX") || return
  if ! jq -ncjS --arg generation "$generation" --arg permit "$permit_digest" --arg target "$target" \
    --arg status "$1" --arg reason "${2:-}" '
    {schema:2,generation_sha256:$generation,permit_sha256:$permit,target_id:$target,status:$status} +
    (if $status=="restored_held" then
      {platform:"workloads_held",sops:"source_verified",openbao:"restored",mail:"restored",cutover:"held"}
     elif $status=="running" and ($reason | IN("flux_operator_rollout","flux_controller_readiness")) then
      {reason:$reason}
     else {} end)
  ' >"$next" || ! mv -fT -- "$next" "$receipt"; then
    rm -f -- "$next"
    return 1
  fi
  sync -f -- "$state"
}

# The target lock stays with the parent while the timed worker records native
# readbacks. Keep this evidence separate from the receipt that admits activation.
restore_checkpoint() {
  local stage=$1 previous=null at next
  if [[ -e "$progress" || -L "$progress" ]]; then
    [[ -f "$progress" && ! -L "$progress" && -O "$progress" && -s "$progress" &&
      $(stat -c '%a:%h' "$progress") == 600:1 && $(stat -c '%s' "$progress") -le 4096 ]] || return 1
    previous=$(<"$progress")
  fi
  at=$(date -u +'%Y-%m-%dT%H:%M:%SZ') || return 1
  next=$(mktemp "$state/.restore-progress.XXXXXXXX") || return 1
  if ! jq -ncejS --arg generation "$generation" --arg target "$target" --arg permit "$permit_digest" \
    --arg stage "$stage" --arg at "$at" --argjson previous "$previous" '
      ["sops_source_verified","flux_staged_held","openbao_restored","mail_verified",
       "flux_hold_verified","volatile_cleanup_complete"] as $stages |
      {schema:1,generation_sha256:$generation,permit_sha256:$permit,target_id:$target,events:[]} as $base |
      ($previous // $base) |
      select(.events|type=="array" and all(.[];
        keys==["observed_at","stage"] and (.observed_at|type=="string"))) |
      select(.==($base + {events:.events})) |
      select((.events|map(.stage))==$stages[0:(.events|length)] and $stages[.events|length]==$stage) |
      .events += [{stage:$stage,observed_at:$at}]
    ' >"$next" || ! mv -fT -- "$next" "$progress"; then
    rm -f -- "$next"
    return 1
  fi
  sync -f -- "$state"
}

regular "$runner/aws.config" 16384 && [[ ${RECOVERY_AWS_CALLS_APPROVED:-} == yes ]] || refuse runner_configuration
mkdir -- "$workspace/home" "$workspace/tmp"
cp -- "$runner/aws.config" "$workspace/"
staged="$volatile_parent/bootstrap-$target"
storage_bindings_pin=
if [[ -e "$state/storage" || -L "$state/storage" ]]; then
  private_dir "$state/storage" || refuse runner_configuration
  if ! regular "$state/storage/claim.json" 2048 || ! regular "$state/storage/bindings.json" 16384 ||
    ! regular "$staged/target.json" 8192; then refuse runner_configuration; fi
  jq -e --arg gen "$generation" --arg target "$target" --arg config "$expected_target" '
    .schema==1 and .target_id==$target and .generation_sha256==$gen and .target_config_sha256==$config
  ' "$state/storage/claim.json" >/dev/null || refuse authorization
  cp -- "$staged/target.json" "$workspace/"
  cp -- "$state/storage/bindings.json" "$workspace/bindings.json"
  storage_bindings_pin=$(digest "$workspace/bindings.json")
  for app in openbao mail; do
    jq -cejS --arg app "$app" 'select(keys==["mail","openbao"]) | .[$app]' \
      "$workspace/bindings.json" >"$workspace/$app-storage.json" || refuse authorization
  done
else
  if ! regular "$runner/target.json" 8192 || ! regular "$runner/openbao-storage.json" 4096 ||
    ! regular "$runner/mail-storage.json" 4096; then refuse runner_configuration; fi
  cp -- "$runner/target.json" "$runner/openbao-storage.json" "$runner/mail-storage.json" "$workspace/"
fi
[[ $(digest "$workspace/aws.config") == "$expected_config" &&
$(digest "$workspace/openbao-storage.json") == "$expected_storage" &&
$(digest "$workspace/mail-storage.json") == "$expected_mail" &&
$(digest "$workspace/target.json") == "$expected_target" ]] || refuse authorization
bash "$script_dir/recovery-capsule.sh" preflight "$trust" "$candidate" "$cutoff" "$generation" "$media" \
  </dev/null >/dev/null 3>&- 9>&- || refuse generation_unavailable_or_unverified

private_environment=(env -i "PATH=$PATH" LC_ALL=C "HOME=$workspace/home" "TMPDIR=$workspace/tmp")
private_dir "$staged" && [[ $(stat -f -c '%T' -- "$staged") == tmpfs ]] || refuse target_unverified
regular "$staged/target.json" 8192 || refuse target_unverified
[[ $(digest "$staged/target.json") == "$expected_target" ]] || refuse target_unverified
for role in target-api restore-api; do
  private_dir "$staged/$role" && [[ $(stat -f -c '%T' -- "$staged/$role") == tmpfs ]] || refuse target_unverified
  mkdir -- "$workspace/$role"
  for asset in client.crt client.key; do
    input="$staged/$role/$asset"
    regular "$input" 16384 && [[ -O "$input" && $(stat -c '%a:%h' -- "$input") == 600:1 ]] || refuse target_unverified
    cp -- "$input" "$workspace/$role/$asset"
  done
done

# Copy and rebind the signed catalog before selecting the executable verifier.
regular "$candidate/generation.json" 16384 || refuse generation_unavailable_or_unverified
regular "$candidate/platform-artifacts.json" 2097152 || refuse generation_unavailable_or_unverified
cp -- "$candidate/generation.json" "$candidate/platform-artifacts.json" "$workspace/"
[[ $(digest "$workspace/generation.json") == "$generation" &&
$(digest "$workspace/platform-artifacts.json") == "$(jq -er '.platform.artifact_closure_sha256' "$workspace/generation.json")" ]] ||
  refuse generation_unavailable_or_unverified
pinned_tool() {
  local binary expected
  expected=$(jq -er --arg name "$1" '
    [.artifacts[] | select(.kind=="tool" and .name==$name)] |
    if length==1 then .[0].sha256 else error("missing exact tool") end
  ' "$workspace/platform-artifacts.json") || return
  binary=$(type -P "$1") || return
  [[ "$binary" == /* && -x "$binary" ]] && regular "$binary" 134217728 &&
    [[ $(digest "$binary") == "$expected" ]] || return 1
  printf '%s\n' "$binary"
}
verifier=$(pinned_tool verify-recovery-target) || refuse target_unverified
sops=$(pinned_tool sops) || refuse sops_media_unverified
sops_verifier=$(pinned_tool verify-recovery-sops) || refuse sops_media_unverified
source_sha=$(jq -er '.source_bundle_sha256' "$workspace/platform-artifacts.json") || refuse sops_media_unverified
now=$(date -u +%s)
((now < expires)) || refuse authorization
sops_media=$("${private_environment[@]}" timeout --kill-after=15s "$((expires - now))s" \
  "$sops_verifier" --check "$media/platform-source.tar" "$source_sha" </dev/null 3>&- 9>&-) ||
  refuse sops_media_unverified
[[ "$sops_media" == RECOVERY_SOPS=MEDIA_VERIFIED ]] || refuse sops_media_unverified
target_readback=$("${private_environment[@]}" "$verifier" "$target" "$workspace/target.json" \
  "$workspace/target-api" "$workspace/restore-api" </dev/null 3>&- 9>&-) || refuse target_unverified
[[ "$target_readback" =~ ^RECOVERY_TARGET=VERIFIED_COLD_API\ worker_expires=([1-9][0-9]{0,10})$ ]] || refuse target_unverified
worker_expiry=${BASH_REMATCH[1]}
deadline=$expires
if ((worker_expiry < deadline)); then deadline=$worker_expiry; fi
rm -- "$workspace/target-api/client."{crt,key}
rmdir -- "$workspace/target-api"
worker_config="$workspace/restore-api/kubeconfig"
bash "$script_dir/recovery-kubeconfig.sh" "$workspace/target.json" worker >"$worker_config" \
  </dev/null 3>&- 9>&- || refuse target_unverified
flux_media=$("${private_environment[@]}" bash "$script_dir/stage-recovery-flux.sh" "$target" "$generation" \
  "$candidate" "$media" "$workspace/target.json" "$worker_config" --check </dev/null 3>&- 9>&-) || refuse flux_media_unverified
[[ "$flux_media" == RECOVERY_FLUX=MEDIA_VERIFIED ]] || refuse flux_media_unverified
mkdir -- "$workspace/openbao-handoff"
openbao_media=$("${private_environment[@]}" bash "$script_dir/stage-recovery-openbao.sh" "$target" "$generation" \
  "$candidate" "$workspace/target.json" "$worker_config" "$workspace/openbao-storage.json" "$workspace/handoff" \
  "$workspace/openbao-handoff" --check </dev/null 3>&- 9>&-) || refuse openbao_media_unverified
[[ "$openbao_media" == RECOVERY_OPENBAO=MEDIA_VERIFIED ]] || refuse openbao_media_unverified
mail_media=$("${private_environment[@]}" bash "$script_dir/stage-recovery-mail.sh" "$target" "$generation" \
  "$candidate" "$media" "$workspace/target.json" "$worker_config" "$workspace/mail-storage.json" --check "$deadline" \
  </dev/null 3>&- 9>&-) || refuse mail_media_unverified
[[ "$mail_media" == RECOVERY_MAIL=MEDIA_VERIFIED ]] || refuse mail_media_unverified

# Generations carrying the native importer require its receipt for each local
# restore claim. Node identity is live; a receipt for a replaced worker is stale.
if jq -e 'any(.artifacts[]; .kind=="tool" and .name=="recovery-image-import")' \
  "$workspace/platform-artifacts.json" >/dev/null; then
  for storage in "$workspace/openbao-storage.json" "$workspace/mail-storage.json"; do
    [[ $(jq -er '.storage_class' "$storage") == platform-recovery-local ]] || continue
    cache_dir="$state/image-cache"
    private_dir "$cache_dir" || refuse image_cache_unverified
    node=$(jq -er '.node' "$storage")
    image=$(jq -er '.image' "$storage")
    kubectl=$(pinned_tool kubectl) || refuse image_cache_unverified
    node_binding=$("${private_environment[@]}" "$kubectl" --kubeconfig "$worker_config" --request-timeout=12s \
      get node "$node" -o json </dev/null 3>&- 9>&- |
      jq -ce -L "$script_dir" --arg name "$node" '
        include "recovery-local-storage";
        select(.kind=="Node" and .metadata.name==$name and active and
          (.metadata.uid|uid) and .status.nodeInfo.operatingSystem=="linux" and
          (.status.nodeInfo.architecture|IN("amd64","arm64")) and
          ([.status.conditions[] | select(.type=="Ready") | .status]==["True"])) |
        {uid:.metadata.uid,architecture:.status.nodeInfo.architecture}
      ') || refuse image_cache_unverified
    node_uid=$(jq -er '.uid' <<<"$node_binding")
    verified=no
    for cached in "$cache_dir/$node_uid-"*.json; do
      regular "$cached" 65536 && [[ -O "$cached" ]] || continue
      permit_pin=${cached##*/"$node_uid"-}
      permit_pin=${permit_pin%.json}
      [[ "$permit_pin" =~ ^[a-f0-9]{64}$ ]] || continue
      if jq -e --arg generation "$generation" --arg target "$target" --arg config "$expected_target" --arg permit "$permit_pin" \
        --arg storage_bindings "$storage_bindings_pin" \
        --argjson binding "$node_binding" --arg node "$node" --arg image "$image" '
        .schema==1 and .status=="target_images_cached" and .generation_sha256==$generation and
        .target_id==$target and .target_config_sha256==$config and .permit_sha256==$permit and
        .node_uid==$binding.uid and .node_name==$node and .architecture==$binding.architecture and
        (.image_refs | type=="array" and index($image)!=null) and
        ((.storage_bindings_sha256 // "")==$storage_bindings)
      ' "$cached" >/dev/null; then
        verified=yes
        break
      fi
    done
    [[ "$verified" == yes ]] || refuse image_cache_unverified
  done
fi

# An authenticated private workload profile delegates only a scoped handoff.
# Both artifacts must be admitted before decryption or cluster mutation.
activation_assets=$(jq -er '
  [.artifacts[] | select(.kind=="trust" and (.name | IN("private-recovery-boundary.json","private-workloads.json")))] |
  sort_by(.name) |
  if length==0 then "disabled"
  elif map(.name)==["private-recovery-boundary.json","private-workloads.json"] then map(.sha256) | @tsv
  else error("incomplete private recovery profile") end
' "$workspace/platform-artifacts.json") || refuse activation_media_unverified
activation_boundary=''
activation_kubectl=''
activation_workloads=''
if [[ "$activation_assets" != disabled ]]; then
  IFS=$'\t' read -r boundary_sha workloads_sha <<<"$activation_assets"
  [[ "$boundary_sha" =~ ^[a-f0-9]{64}$ && "$workloads_sha" =~ ^[a-f0-9]{64}$ &&
    ! -e "$staged/private-api" && ! -L "$staged/private-api" ]] || refuse activation_media_unverified
  activation_boundary="$workspace/private-recovery-boundary.json"
  boundary_blob="$media/blobs/sha256/$boundary_sha"
  workload_blob="$media/blobs/sha256/$workloads_sha"
  activation_workloads="$workspace/private-workloads.json"
  if ! regular "$boundary_blob" 65536 || ! regular "$workload_blob" 2097152; then
    refuse activation_media_unverified
  fi
  cp -- "$boundary_blob" "$activation_boundary"
  cp -- "$workload_blob" "$activation_workloads"
  [[ $(digest "$activation_boundary") == "$boundary_sha" &&
  $(digest "$script_dir/private-recovery-boundary.json") == "$boundary_sha" &&
  $(digest "$activation_workloads") == "$workloads_sha" ]] || refuse activation_media_unverified
  jq -es --arg namespace platform-recovery-workloads --slurpfile closure "$workspace/platform-artifacts.json" \
    -f "$script_dir/validate-private-recovery-workloads.jq" "$activation_workloads" >/dev/null || refuse activation_media_unverified
  activation_kubectl=$(pinned_tool kubectl) || refuse activation_media_unverified
fi

aws_environment=("${private_environment[@]}" AWS_SHARED_CREDENTIALS_FILE=/dev/null "AWS_CONFIG_FILE=$workspace/aws.config")
credential_source=$("${aws_environment[@]}" aws --profile "$profile" configure get credential_source 3>&- 9>&-) || refuse machine_identity
role=$("${aws_environment[@]}" aws --profile "$profile" configure get role_arn 3>&- 9>&-) || refuse machine_identity
[[ "$credential_source" == Ec2InstanceMetadata &&
  "$role" =~ ^arn:aws:iam::[0-9]{12}:role/[A-Za-z0-9_+=,.@/-]+$ ]] || refuse machine_identity
now=$(date -u +%s)
((not_before <= now && now < deadline)) || refuse authorization
capsule_status=0
"${aws_environment[@]}" \
  RECOVERY_AWS_CALLS_APPROVED=yes "RECOVERY_AWS_PROFILE=$profile" \
  "RECOVERY_DECRYPT_DEADLINE_EPOCH=$deadline" timeout --signal=KILL "$((deadline - now))s" \
  bash "$script_dir/recovery-capsule.sh" open "$trust" "$candidate" "$cutoff" "$workspace" handoff "$generation" \
  </dev/null >/dev/null 3>&- 9>&- || capsule_status=$?
now=$(date -u +%s)
((now < deadline)) || refuse authorization
((capsule_status == 0)) || refuse capsule_unavailable

identity="$workspace/handoff/sops-age"
regular "$identity" 4096 && [[ -O "$identity" && $(stat -c '%a:%h' "$identity") == 600:1 &&
$(stat -f -c '%T' "$identity") == tmpfs ]] || refuse sops_source_unverified
sops_result=$("${private_environment[@]}" timeout --kill-after=15s "$((deadline - now))s" \
  "$sops_verifier" "$media/platform-source.tar" "$source_sha" "$sops" "$identity" </dev/null 3>&- 9>&-) ||
  refuse sops_source_unverified
[[ "$sops_result" == RECOVERY_SOPS=SOURCE_VERIFIED ]] || refuse sops_source_unverified
rm -- "$identity" || refuse handoff_cleanup
now=$(date -u +%s)
((now < deadline)) || refuse authorization

# After this marker a failed or ambiguous operation holds the target for review.
record running || refuse runner_state
# Until the journal records the first mutation the original credentials allow
# a safe retry. Afterwards only the private workspace holds them.
if ! rm -- "$staged/"{target-api,restore-api}"/client."{crt,key} ||
  ! rmdir -- "$staged/"{target-api,restore-api}; then
  remove_workspace || :
  report operator_review_required
  exit 1
fi
if ! restore_checkpoint sops_source_verified; then
  report operator_review_required
  exit 1
fi
now=$(date -u +%s)
if ((now >= deadline)); then
  remove_workspace || :
  report operator_review_required
  exit 1
fi
if ! worker_notice=$("${private_environment[@]}" timeout --kill-after=15s "$((deadline - now))s" \
  bash -c "$(declare -f restore_checkpoint)
$(
    cat <<'RESTORE_WORKER'
    flux=$1 bao=$2 mail=$3 storage=$4 mail_storage=$5 credentials=$6 expiry=$7
    shift 7
    target=$1 generation=$2 candidate=$3 media=$4 handoff=$5 config=$6 kubeconfig=$7
    activation_boundary=$8 activation_issuer=$9 activation_kubectl=${10} verifier=${11} activation_workloads=${12}
    state=${13} permit_digest=${14}
    progress="$state/restore-progress.json"
    checkpoint() { restore_checkpoint "$1" || { printf "checkpoint\n"; exit 1; }; }
    if ! flux_result=$(bash "$flux" "$target" "$generation" "$candidate" "$media" "$config" "$kubeconfig") ||
      [[ "$flux_result" != RECOVERY_FLUX=STAGED_SUSPENDED ]]; then
      case "$flux_result" in
        'RECOVERY_FLUX=REFUSED stage=operator_rollout') printf 'flux_operator_rollout\n' ;;
        'RECOVERY_FLUX=REFUSED stage=controller_readiness') printf 'flux_controller_readiness\n' ;;
        *) printf 'flux\n' ;;
      esac
      exit 1
    fi
    checkpoint flux_staged_held
    [[ $(bash "$bao" "$target" "$generation" "$candidate" "$config" "$kubeconfig" "$storage" "$handoff" "$credentials") == RECOVERY_OPENBAO=RESTORED ]] ||
      { printf "openbao\n"; exit 1; }
    rm -f -- "$handoff/root-token" "$handoff/unseal-key" "$handoff/openbao-age" && rmdir -- "$handoff" ||
      { printf "handoff_cleanup\n"; exit 1; }
    checkpoint openbao_restored
    if ! mail_result=$(bash "$mail" "$target" "$generation" "$candidate" "$media" "$config" "$kubeconfig" \
      "$mail_storage" "$credentials/kopia-password" "$expiry"); then
      if [[ "$mail_result" =~ ^RECOVERY_MAIL=REFUSED\ stage=(inputs|media|image|storage|credential|workload|transfer|restore|finish)$ ]]; then
        printf "mail_%s\n" "${BASH_REMATCH[1]}"
      else
        printf "mail_process\n"
      fi
      exit 1
    fi
    [[ "$mail_result" == RECOVERY_MAIL=TARGET_MAILBOX_READ ]] || exit 1
    rm -- "$credentials/kopia-password" && rmdir -- "$credentials" || { printf "handoff_cleanup\n"; exit 1; }
    checkpoint mail_verified
    [[ $(bash "$flux" "$target" "$generation" "$candidate" "$media" "$config" "$kubeconfig" --verify-held) == RECOVERY_FLUX=HELD_VERIFIED ]] ||
      { printf "platform_hold\n"; exit 1; }
    checkpoint flux_hold_verified
    if [[ -n "$activation_boundary" ]]; then
      [[ $(bash "$activation_issuer" --activator "$activation_kubectl" "$verifier" "$kubeconfig" "$target" \
        "${config%/*}" "$activation_boundary" "$activation_workloads") == RECOVERY_PRIVATE_API=STAGED ]] ||
        { printf "activation_handoff\n"; exit 1; }
    fi
RESTORE_WORKER
  )" _ "$script_dir/stage-recovery-flux.sh" "$script_dir/stage-recovery-openbao.sh" "$script_dir/stage-recovery-mail.sh" \
  "$workspace/openbao-storage.json" "$workspace/mail-storage.json" "$workspace/openbao-handoff" "$deadline" \
  "$target" "$generation" "$candidate" "$media" "$workspace/handoff" "$workspace/target.json" "$worker_config" \
  "$activation_boundary" "$script_dir/issue-recovery-target-credentials.sh" "$activation_kubectl" "$verifier" "$activation_workloads" \
  "$state" "$permit_digest" </dev/null 3>&- 9>&-); then
  remove_workspace || :
  case "$worker_notice" in
    flux_operator_rollout | flux_controller_readiness)
      if ! record running "$worker_notice"; then
        report operator_review_required
        exit 1
      fi
      ;;
  esac
  if [[ "$worker_notice" =~ ^(flux(_operator_rollout|_controller_readiness)?|openbao|platform_hold|activation_handoff|handoff_cleanup|checkpoint|mail_(inputs|media|image|storage|credential|workload|transfer|restore|finish|process))$ ]]; then
    report_review_reason "$worker_notice"
  else
    report operator_review_required
  fi
  exit 1
fi
if [[ -n "$activation_boundary" ]]; then
  now=$(date -u +%s)
  if ((now >= deadline)) || [[ -e "$staged/private-api" || -L "$staged/private-api" ]] ||
    ! mv -T -- "$workspace/private-api" "$staged/private-api"; then
    report operator_review_required
    exit 1
  fi
  staged_private_api="$staged/private-api"
fi
remove_workspace || {
  report operator_review_required
  exit 1
}
restore_checkpoint volatile_cleanup_complete || {
  report operator_review_required
  exit 1
}
record restored_held || {
  report operator_review_required
  exit 1
}
staged_private_api=
report restored_held
