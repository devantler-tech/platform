#!/usr/bin/env bash
# Only recovery-request supplies the generation. The dedicated service owns all other inputs.
set +x
set -Eeuo pipefail
umask 077
export LC_ALL=C
exec 3>&1 2>/dev/null

refuse() { printf '{"status":"refused","reason":"%s"}\n' "$1" >&3; exit 1; }
report() { printf '{"status":"%s","generation_sha256":"%s"}\n' "$1" "$generation" >&3; }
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
profile=$(jq -er '.aws_profile' "$settings")
state="$runner/state"
private_dir "$state" || refuse runner_configuration
private_dir "$volatile_parent" || refuse runner_configuration
[[ ! "$state" -ef "$volatile_parent" && $(stat -f -c '%T' -- "$volatile_parent") == tmpfs ]] || refuse runner_configuration
case $(stat -f -c '%T' -- "$state") in tmpfs | ramfs) refuse runner_state ;; esac
# Anonymous process memory and tmpfs can both reach disk through swap.
awk 'NR > 1 {exit 1} END {if (NR == 0) exit 1}' /proc/swaps || refuse volatile_storage
IFS= read -r core_pattern </proc/sys/kernel/core_pattern || refuse volatile_storage
[[ "$core_pattern" != '|'* ]] || refuse volatile_storage
ulimit -c 0 || refuse volatile_storage

workspace=
remove_workspace() {
  if [[ -n "$workspace" ]]; then
    rm -rf -- "$workspace" && [[ ! -e "$workspace" ]] || return 1
    workspace=
  fi
}
trap 'remove_workspace || :' EXIT
trap 'exit 130' INT
trap 'exit 143' TERM
workspace=$(mktemp -d "$volatile_parent/recovery-run.XXXXXXXX") || refuse volatile_storage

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
    "operation","schema","target_config_sha256","target_id","worker_sha256"] and
  .schema == 2 and .operation == "restore_isolated" and .generation_sha256 == $generation and .target_id == $target and
  ([.aws_config_sha256,.mail_storage_sha256,.openbao_storage_sha256,.target_config_sha256,.worker_sha256] |
    all(.[]; type == "string" and test("\\A[0-9a-f]{64}\\z")))
' "$permit" >/dev/null || refuse authorization
not_before=$(epoch "$(jq -er '.not_before' "$permit")") || refuse authorization
expires=$(epoch "$(jq -er '.expires_at' "$permit")") || refuse authorization
now=$(date -u +%s)
((not_before <= now && now < expires && expires - not_before <= 14400)) || refuse authorization
permit_digest=$(digest "$permit")
expected_worker=$(jq -er '.worker_sha256' "$permit")
expected_config=$(jq -er '.aws_config_sha256' "$permit")
expected_target=$(jq -er '.target_config_sha256' "$permit")
expected_storage=$(jq -er '.openbao_storage_sha256' "$permit")
expected_mail=$(jq -er '.mail_storage_sha256' "$permit")

lock="$state/target.lock"
[[ ! -L "$lock" && ( ! -e "$lock" || ( -f "$lock" && -O "$lock" ) ) ]] || refuse runner_configuration
exec 9>>"$lock"
flock -n 9 || { report in_progress; exit 1; }
receipt="$state/receipt.json"
if [[ -e "$receipt" || -L "$receipt" ]]; then
  if canonical_json "$receipt" 1024 &&
    jq -e --arg generation "$generation" --arg target "$target" --arg permit "$permit_digest" '
      keys == ["generation_sha256","permit_sha256","schema","status","target_id"] and
      .schema == 1 and .status == "restored_isolated" and .generation_sha256 == $generation and
      .permit_sha256 == $permit and .target_id == $target' "$receipt" >/dev/null; then
    report restored_isolated
    exit 0
  fi
  report operator_review_required
  exit 1
fi

record() {
  local next
  next=$(mktemp "$state/.receipt.XXXXXXXX") || return
  jq -ncjS --arg generation "$generation" --arg permit "$permit_digest" --arg target "$target" --arg status "$1" '
    {schema:1,generation_sha256:$generation,permit_sha256:$permit,target_id:$target,status:$status}
  ' >"$next" && mv -fT -- "$next" "$receipt" && sync -f -- "$state"
}
regular "$runner/restore-worker" 1048576 && regular "$runner/aws.config" 16384 && regular "$runner/target.json" 8192 &&
  regular "$runner/openbao-storage.json" 4096 && regular "$runner/mail-storage.json" 4096 &&
  [[ ${RECOVERY_AWS_CALLS_APPROVED:-} == yes ]] || refuse runner_configuration
mkdir -- "$workspace/home" "$workspace/tmp"
cp -- "$runner/restore-worker" "$runner/aws.config" "$runner/target.json" \
  "$runner/openbao-storage.json" "$runner/mail-storage.json" "$workspace/"
[[ $(digest "$workspace/restore-worker") == "$expected_worker" &&
   $(digest "$workspace/aws.config") == "$expected_config" &&
   $(digest "$workspace/openbao-storage.json") == "$expected_storage" &&
   $(digest "$workspace/mail-storage.json") == "$expected_mail" &&
   $(digest "$workspace/target.json") == "$expected_target" ]] || refuse authorization
bash "$script_dir/recovery-capsule.sh" preflight "$trust" "$candidate" "$cutoff" "$generation" "$media" \
  </dev/null >/dev/null 3>&- 9>&- || refuse generation_unavailable_or_unverified

private_environment=(env -i "PATH=$PATH" LC_ALL=C "HOME=$workspace/home" "TMPDIR=$workspace/tmp")
staged="$volatile_parent/bootstrap-$target"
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
verifier_expected=$(jq -er '
  [.artifacts[] | select(.kind == "tool" and .name == "verify-recovery-target")] |
  if length == 1 then .[0].sha256 else error("missing target verifier") end
' "$workspace/platform-artifacts.json") || refuse target_unverified
verifier=$(type -P verify-recovery-target) || refuse target_unverified
[[ "$verifier" == /* && -x "$verifier" ]] && regular "$verifier" 33554432 &&
  [[ $(digest "$verifier") == "$verifier_expected" ]] || refuse target_unverified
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

aws_environment=("${private_environment[@]}" AWS_SHARED_CREDENTIALS_FILE=/dev/null "AWS_CONFIG_FILE=$workspace/aws.config")
credential_source=$("${aws_environment[@]}" aws --profile "$profile" configure get credential_source 3>&- 9>&-) || refuse machine_identity
role=$("${aws_environment[@]}" aws --profile "$profile" configure get role_arn 3>&- 9>&-) || refuse machine_identity
[[ "$credential_source" == Ec2InstanceMetadata &&
   "$role" =~ ^arn:aws:iam::[0-9]{12}:role/[A-Za-z0-9_+=,.@/-]+$ ]] || refuse machine_identity
now=$(date -u +%s)
((not_before <= now && now < deadline)) || refuse authorization
"${aws_environment[@]}" \
  RECOVERY_AWS_CALLS_APPROVED=yes "RECOVERY_AWS_PROFILE=$profile" \
  bash "$script_dir/recovery-capsule.sh" open "$trust" "$candidate" "$cutoff" "$workspace" handoff "$generation" \
  </dev/null >/dev/null 3>&- 9>&- || refuse capsule_unavailable
now=$(date -u +%s)
((now < deadline)) || refuse authorization

# After this durable marker an interrupted or ambiguous operation needs a human
# to confirm the target is safe to use again. Nothing here authorizes cutover.
record running || refuse runner_state
# Keep the originals available for pre-worker retries. Once the journal
# records a worker attempt, only the private workspace holds its credentials.
if ! rm -- "$staged/"{target-api,restore-api}"/client."{crt,key} ||
  ! rmdir -- "$staged/"{target-api,restore-api}; then
  remove_workspace || :
  report operator_review_required
  exit 1
fi
result="$workspace/result.json"
now=$(date -u +%s)
if ((now >= deadline)); then
  remove_workspace || :
  report operator_review_required
  exit 1
fi
if ! worker_notice=$("${private_environment[@]}" timeout --kill-after=15s "$((deadline - now))s" \
  bash -c '
    flux=$1 bao=$2 mail=$3 worker=$4 storage=$5 mail_storage=$6 credentials=$7 expiry=$8
    shift 8
    [[ $(bash "$flux" "$1" "$2" "$3" "$4" "$7" "$8") == RECOVERY_FLUX=STAGED_SUSPENDED ]] || { printf "flux\n"; exit 1; }
    [[ $(bash "$bao" "$1" "$2" "$3" "$7" "$8" "$storage" "$5" "$credentials") == RECOVERY_OPENBAO=RESTORED ]] ||
      { printf "openbao\n"; exit 1; }
    rm -f -- "$5/root-token" "$5/unseal-key" "$5/openbao-age" || { printf "handoff_cleanup\n"; exit 1; }
    if ! mail_result=$(bash "$mail" "$1" "$2" "$3" "$4" "$7" "$8" "$mail_storage" "$credentials/kopia-password" "$expiry"); then
      if [[ "$mail_result" =~ ^RECOVERY_MAIL=REFUSED\ stage=(inputs|media|image|storage|credential|workload|transfer|restore|finish)$ ]]; then
        printf "mail_%s\n" "${BASH_REMATCH[1]}"
      else
        printf "mail_process\n"
      fi
      exit 1
    fi
    [[ "$mail_result" == RECOVERY_MAIL=TARGET_MAILBOX_READ ]] || exit 1
    rm -- "$credentials/kopia-password" && rmdir -- "$credentials" || exit 1
    proof="${6%/*}/mail-verified"
    printf "%s\n" "$mail_result" >"$proof" || exit 1
    exec bash "$worker" "$@" "$proof" >/dev/null
  ' _ "$script_dir/stage-recovery-flux.sh" "$script_dir/stage-recovery-openbao.sh" "$script_dir/stage-recovery-mail.sh" \
  "$workspace/restore-worker" "$workspace/openbao-storage.json" "$workspace/mail-storage.json" "$workspace/openbao-handoff" "$deadline" \
  "$target" "$generation" "$candidate" "$media" "$workspace/handoff" "$result" "$workspace/target.json" "$worker_config" \
  </dev/null 3>&- 9>&-) ||
  ! canonical_json "$result" 1024 ||
  ! jq -e --arg target "$target" --arg generation "$generation" '
    . == {schema:1,target_id:$target,generation_sha256:$generation,cluster:"verified",openbao:"verified",mail:"verified",cutover:"held"}
  ' "$result" >/dev/null; then
  remove_workspace || :
  if [[ "$worker_notice" =~ ^(flux|openbao|handoff_cleanup|mail_(inputs|media|image|storage|credential|workload|transfer|restore|finish|process))$ ]]; then
    printf '{"status":"operator_review_required","generation_sha256":"%s","reason":"%s"}\n' "$generation" "$worker_notice" >&3
  else
    report operator_review_required
  fi
  exit 1
fi
remove_workspace || { report operator_review_required; exit 1; }
record restored_isolated || { report operator_review_required; exit 1; }
report restored_isolated
