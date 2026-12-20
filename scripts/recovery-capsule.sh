#!/usr/bin/env bash
# Inspection and assembly are offline. wrap and open call KMS only after opt-in.
set +x
set -Eeuo pipefail
umask 077
script_root=$(CDPATH='' cd -- "${BASH_SOURCE[0]%/*}" && pwd -P)

usage() {
  printf '%s\n' 'Usage on a Linux recovery host:' \
    '  recovery-capsule.sh wrap TRUST PACKAGE_ID VOLATILE_PARENT SOPS_ID BAO_ID NEW_CIPHERTEXT' \
    '  recovery-capsule.sh assemble TRUST SOURCE NEW_CANDIDATE CUTOFF SNAPSHOT_OBJECT PACKAGE_ID OPENBAO_VERSION STALWART_VERSION' \
    '  recovery-capsule.sh verify TRUST CANDIDATE INCIDENT_CUTOFF_UTC' \
    '  recovery-capsule.sh preflight TRUST CANDIDATE INCIDENT_CUTOFF_UTC EXPECTED_MANIFEST_SHA256 BOOTSTRAP_MEDIA' \
    '  recovery-capsule.sh verify-control TRUST CANDIDATE EXPECTED_MANIFEST_SHA256' \
    '  recovery-capsule.sh assess-freshness TRUST CANDIDATE EXPECTED_MANIFEST_SHA256' \
    '  recovery-capsule.sh open TRUST CANDIDATE INCIDENT_CUTOFF_UTC VOLATILE_PARENT NEW_OUTPUT_BASENAME [EXPECTED_MANIFEST_SHA256]' \
    '  recovery-capsule.sh open-direct TRUST CANDIDATE INCIDENT_CUTOFF_UTC VOLATILE_PARENT NEW_OUTPUT_BASENAME EXPECTED_MANIFEST_SHA256 SOPS_ID BAO_ID'
}

if [[ $# == 0 || "$1" == --help ]]; then
  usage
  exit 0
fi
operation=$1
case "$operation:$#" in
  wrap:7 | assemble:9 | verify:4 | preflight:6 | verify-control:4 | assess-freshness:4 | open:6 | open:7 | open-direct:9) ;;
  *)
    usage >&2
    exit 2
    ;;
esac
trust=$2
stage=preflight
fail() {
  printf 'RECOVERY_CAPSULE=REFUSED stage=%s\n' "$stage" >&2
  exit 1
}
trap fail ERR
temp=
sealed_dir=
cleanup() {
  if [[ -n "$temp" ]]; then rm -rf -- "$temp"; fi
  if [[ -n "$sealed_dir" ]]; then rm -rf -- "$sealed_dir"; fi
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

for tool in jq openssl sha256sum stat date cmp; do command -v "$tool" >/dev/null || fail; done

private_dir() {
  [[ "$1" == /* && -d "$1" && ! -L "$1" && -O "$1" && $(stat -c '%a' -- "$1") == 700 ]]
}

regular_file() { [[ -f "$1" && ! -L "$1" && -s "$1" ]]; }
sha256() {
  local digest
  digest=$(sha256sum <"$1") || return
  printf '%s\n' "${digest%% *}"
}
bind_digest() { regular_file "$1" && [[ $(sha256 "$1") == "$2" ]]; }
canonical_json() {
  local limit=$2
  regular_file "$1" && [[ $(stat -c '%s' -- "$1") -le "$limit" ]] &&
    cmp -s -- "$1" <(jq -cjS -s 'if length == 1 then .[0] else error("expected one object") end' "$1" 2>/dev/null)
}

stage=trusted-settings
private_dir "$trust" || fail
settings="$trust/settings.json"
canonical_json "$settings" 8192 || fail
jq -e '
  type == "object" and keys == ["environment","kms_key_arn","max_age_seconds","openbao_recipient","schema","sops_recipient"] and
  .schema == 1 and (.environment | type == "string" and test("\\A[a-z][a-z0-9-]{0,40}\\z")) and
  (.kms_key_arn | type == "string" and test("\\Aarn:aws:kms:[a-z0-9-]+:[0-9]{12}:key/([a-f0-9]{8}(-[a-f0-9]{4}){3}-[a-f0-9]{12}|mrk-[a-f0-9]{32})\\z")) and
  (.max_age_seconds | type == "number" and . == floor and . > 0 and . <= 315360000) and
  (.sops_recipient | type == "string" and test("\\Aage1pq1[023456789ac-hj-np-z]{100,4000}\\z")) and
  (.openbao_recipient | type == "string" and
    ((length == 1959 and test("\\Aage1pq1[02-9ac-hj-np-z]+\\z")) or test("\\Aage1[02-9ac-hj-np-z]{58}\\z"))) and
  .sops_recipient != .openbao_recipient
' "$settings" >/dev/null 2>&1 || fail
environment=$(jq -er '.environment' "$settings")
kms_key=$(jq -er '.kms_key_arn' "$settings")
sops_recipient=$(jq -er '.sops_recipient' "$settings")
bao_recipient=$(jq -er '.openbao_recipient' "$settings")
bao_identity_prefix=AGE-SECRET-KEY-1
if [[ "$bao_recipient" == age1pq1* ]]; then bao_identity_prefix=AGE-SECRET-KEY-PQ-1; fi
max_age=$(jq -er '.max_age_seconds' "$settings")
IFS=: read -r _ _ _ region _ _ <<<"$kms_key"
key_args=(--key-id "$kms_key" --encryption-algorithm SYMMETRIC_DEFAULT)

require_capsule_age() {
  stage=age-toolchain
  local keygen_version encryption_version
  keygen_version=$(age-keygen --version 2>/dev/null) || fail
  # Every capsule contains a post-quantum SOPS identity, even with an older OpenBao lock.
  [[ "$keygen_version" =~ ^v?([1-9][0-9]{0,2})\.(0|[1-9][0-9]{0,2})\.[0-9]{1,3}$ ]] || fail
  ((BASH_REMATCH[1] > 1 || BASH_REMATCH[2] >= 3)) || fail
  if [[ "$operation" == open || "$operation" == open-direct ]]; then
    encryption_version=$(age --version 2>/dev/null) || fail
    [[ "${encryption_version#v}" == "${keygen_version#v}" ]] || fail
  fi
}

prepare_kms() {
  stage=approved-aws-session
  [[ ${RECOVERY_AWS_CALLS_APPROVED:-} == yes &&
    ${RECOVERY_AWS_PROFILE:-} =~ ^[A-Za-z0-9][A-Za-z0-9_.-]*$ &&
    ! "$RECOVERY_AWS_PROFILE" =~ ^[Tt][Vv]2([.-]|$) ]] || fail
  require_capsule_age
  stage=approved-aws-session
  command -v aws >/dev/null || fail
  case $(aws --version 2>/dev/null) in aws-cli/2.*) ;; *) fail ;; esac
  unset AWS_PROFILE AWS_DEFAULT_PROFILE AWS_ACCESS_KEY_ID AWS_SECRET_ACCESS_KEY AWS_SESSION_TOKEN AWS_SECURITY_TOKEN \
    AWS_WEB_IDENTITY_TOKEN_FILE AWS_ROLE_ARN AWS_CONTAINER_CREDENTIALS_FULL_URI AWS_CONTAINER_CREDENTIALS_RELATIVE_URI \
    AWS_CONTAINER_AUTHORIZATION_TOKEN AWS_CONTAINER_AUTHORIZATION_TOKEN_FILE \
    AWS_EC2_METADATA_SERVICE_ENDPOINT AWS_EC2_METADATA_SERVICE_ENDPOINT_MODE
  export AWS_EC2_METADATA_DISABLED=true AWS_IGNORE_CONFIGURED_ENDPOINT_URLS=true AWS_MAX_ATTEMPTS=1 AWS_CLI_AUTO_PROMPT=off
  local credential_source history aws_config
  credential_source=$(aws --profile "$RECOVERY_AWS_PROFILE" configure get credential_source 2>/dev/null || :)
  if [[ "$credential_source" == Ec2InstanceMetadata ]]; then
    # Keep AssumeRole session caches with the other volatile recovery material.
    # The runner supplies the named profile from its approved config.
    aws_config=${AWS_CONFIG_FILE:-${HOME:-}/.aws/config}
    [[ "$aws_config" == /* && -f "$aws_config" && ! -L "$aws_config" ]] || fail
    export AWS_CONFIG_FILE="$aws_config" AWS_SHARED_CREDENTIALS_FILE=/dev/null
    export AWS_EC2_METADATA_DISABLED=false AWS_EC2_METADATA_V1_DISABLED=true
    export HOME="$temp/aws-home"
    mkdir -- "$HOME" || fail
  fi
  history=$(aws --profile "$RECOVERY_AWS_PROFILE" configure get cli_history 2>/dev/null || :)
  [[ "$history" != enabled ]] || fail
}

aws_kms() {
  aws --profile "$RECOVERY_AWS_PROFILE" --region "$region" --no-cli-pager --no-cli-auto-prompt --output json \
    --cli-connect-timeout 8 --cli-read-timeout 25 kms "$@" 2>"$temp/aws.err"
}

prepare_volatile() {
  local core_pattern
  stage=volatile-workspace
  private_dir "$1" && [[ $(stat -f -c '%T' -- "$1") == tmpfs ]] || fail
  awk 'NR > 1 {exit 1} END {if (NR == 0) exit 1}' /proc/swaps || fail
  IFS= read -r core_pattern </proc/sys/kernel/core_pattern || fail
  [[ "$core_pattern" != '|'* ]] || fail
  ulimit -c 0 || fail
  temp=$(mktemp -d "$1/.recovery-capsule.XXXXXXXX")
}

context_for() { printf 'environment=%s,purpose=platform-dr,package=%s' "$environment" "$1"; }

select_lock() {
  local inventory=$1 cutoff=$2
  regular_file "$inventory" && [[ $(stat -c '%s' -- "$inventory") -le 10485760 ]] || return 1
  jq -ers -L "$script_root" --arg stamp "$cutoff" '
    include "recovery-source"; recovery_select_lock($stamp)
  ' "$inventory" 2>/dev/null
}

assemble_candidate() {
  local source=$1 output=$2 snapshot=$3 package=$4 openbao_version=$5 stalwart_version=$6
  local snapshot_stamp lock parent file
  stage=assembly-inputs
  private_dir "$source" || fail
  [[ ! "$source" -ef "$trust" &&
    ! -L "$source/openbao-snapshots" && ! -L "$source/openbao-unseal" &&
    "$snapshot" =~ ^openbao-snapshots/openbao-([0-9]{8}-[0-9]{6})\.snap$ ]] || fail
  snapshot_stamp=${BASH_REMATCH[1]}
  [[ "$package" =~ ^[a-f0-9]{32}$ && "$output" == /* && ! -e "$output" && ! -L "$output" ]] || fail
  parent=$(dirname -- "$output")
  private_dir "$parent" || fail
  lock=$(select_lock "$source/openbao-lock-list.json" "$snapshot_stamp") || fail
  sealed_dir=$(mktemp -d "$parent/.recovery-generation.XXXXXXXX")
  candidate="$sealed_dir/candidate"
  mkdir -- "$candidate"
  for file in capsule.kms platform-artifacts.json openbao-lock-list.json mail-backup.json mail-volume.json kopia-repository.tar; do
    regular_file "$source/$file" || fail
    cp -- "$source/$file" "$candidate/$file"
  done
  for file in "$snapshot" "$lock"; do regular_file "$source/$file" || fail; done
  cp -- "$source/$snapshot" "$candidate/openbao.snap"
  cp -- "$source/$lock" "$candidate/openbao-lock.age"
  [[ $(stat -c '%s' -- "$candidate/mail-volume.json") -le 2097152 &&
  $(stat -c '%s' -- "$candidate/platform-artifacts.json") -le 2097152 ]] || fail
  stage=assembly-manifest
  jq -ncjS --arg env "$environment" --arg package "$package" --arg snapshot "$snapshot" --arg lock "$lock" \
    --arg bao "$openbao_version" --arg mail "$stalwart_version" \
    --slurpfile artifacts "$candidate/platform-artifacts.json" --slurpfile volume "$candidate/mail-volume.json" \
    --arg cipher "$(sha256 "$candidate/capsule.kms")" --arg raft "$(sha256 "$candidate/openbao.snap")" \
    --arg pair "$(sha256 "$candidate/openbao-lock.age")" --arg inventory "$(sha256 "$candidate/openbao-lock-list.json")" \
    --arg backup "$(sha256 "$candidate/mail-backup.json")" --arg receipt "$(sha256 "$candidate/mail-volume.json")" \
    --arg archive "$(sha256 "$candidate/kopia-repository.tar")" --arg closure "$(sha256 "$candidate/platform-artifacts.json")" '
      {schema:1,environment:$env,package:{id:$package,sha256:$cipher},snapshot:{object:$snapshot,sha256:$raft},
       lock:{object:$lock,inventory_sha256:$inventory,sha256:$pair},
       mail:{archive_sha256:$archive,backup_sha256:$backup,receipt_sha256:$receipt,
         claim_uid:$volume[0].metadata.labels["velero.io/pvc-uid"],snapshot_id:$volume[0].status.snapshotID},
       platform:{artifact_closure_sha256:$closure,git_commit:$artifacts[0].git_commit,
         manifest_digest:$artifacts[0].root_manifest_digest,openbao_version:$bao,stalwart_version:$mail}}
    ' >"$candidate/generation.json" 2>/dev/null || fail
}

if [[ "$operation" == wrap ]]; then
  package=$3
  output=$7
  stage=wrap-inputs
  [[ "$package" =~ ^[a-f0-9]{32}$ && "$output" == /* && ! -e "$output" && ! -L "$output" ]] || fail
  output_parent=$(dirname -- "$output")
  private_dir "$output_parent" || fail
  for identity in "$5" "$6"; do
    regular_file "$identity" && [[ -O "$identity" && $(stat -c '%a' -- "$identity") == 600 &&
    $(stat -f -c '%T' -- "$identity") == tmpfs && $(stat -c '%s' -- "$identity") -le 16384 ]] || fail
  done
  prepare_volatile "$4"
  prepare_kms
  stage=wrap-recipients
  [[ $(age-keygen -y "$5" 2>/dev/null) == "$sops_recipient" &&
  $(age-keygen -y "$6" 2>/dev/null) == "$bao_recipient" ]] || fail
  jq -ncjS --rawfile sops "$5" --rawfile bao "$6" --arg bao_prefix "$bao_identity_prefix" '
    def line($prefix): split("\n") | map(select(startswith($prefix))) | if length == 1 then .[0] else error("identity shape") end;
    {sops:($sops|line("AGE-SECRET-KEY-PQ-1")),bao:($bao|line($bao_prefix))}
  ' >"$temp/plain.json" 2>/dev/null || fail
  [[ $(stat -c '%s' -- "$temp/plain.json") -le 4096 ]] || fail
  stage=kms-encrypt
  aws_kms encrypt "${key_args[@]}" --encryption-context "$(context_for "$package")" \
    --plaintext "fileb://$temp/plain.json" >"$temp/encrypt.json" || fail
  # Stage only ciphertext alongside the destination for an atomic no-clobber
  # link. All plaintext, including the input identities, stays on tmpfs.
  stage=ciphertext-output
  sealed_dir=$(mktemp -d "$output_parent/.capsule-output.XXXXXXXX")
  jq -er --arg key "$kms_key" 'select(.KeyId == $key and .EncryptionAlgorithm == "SYMMETRIC_DEFAULT") | .CiphertextBlob' "$temp/encrypt.json" |
    openssl base64 -A -d >"$sealed_dir/capsule.kms" || fail
  regular_file "$sealed_dir/capsule.kms" || fail
  ln -T -- "$sealed_dir/capsule.kms" "$output" || fail
  printf 'RECOVERY_CAPSULE=WRAPPED\n'
  exit
fi

if [[ "$operation" == assemble ]]; then
  cutoff=$5
  assemble_candidate "$3" "$4" "$6" "$7" "$8" "$9"
  manifest="$candidate/generation.json"
else
  candidate=$3
  cutoff=$4
  stage=trusted-checkpoint
  private_dir "$candidate" && [[ ! "$candidate" -ef "$trust" ]] || fail
  checkpoint="$trust/checkpoint.json"
  manifest="$candidate/generation.json"
  canonical_json "$checkpoint" 1024 || fail
  canonical_json "$manifest" 16384 || fail
  jq -e '
    type == "object" and keys == ["manifest_sha256","signer_sha256"] and
    all(.[]; type == "string" and test("\\A[a-f0-9]{64}\\z"))
  ' "$checkpoint" >/dev/null 2>&1 || fail
  approved_manifest=$(jq -er '.manifest_sha256' "$checkpoint")
  if [[ "$operation" == preflight && "$5" != "$approved_manifest" ]]; then fail; fi
  if [[ ("$operation" == verify-control || "$operation" == assess-freshness) && "$4" != "$approved_manifest" ]]; then fail; fi
  if [[ "$operation" == open && $# == 7 && "$7" != "$approved_manifest" ]]; then fail; fi
  if [[ "$operation" == open-direct && "$7" != "$approved_manifest" ]]; then fail; fi
  bind_digest "$trust/signer.pem" "$(jq -er '.signer_sha256' "$checkpoint")" || fail
  bind_digest "$manifest" "$approved_manifest" || fail
  regular_file "$candidate/generation.sig" && [[ $(stat -c '%s' -- "$candidate/generation.sig") -le 1024 ]] || fail
  openssl dgst -sha256 -sigopt rsa_padding_mode:pss -sigopt rsa_mgf1_md:sha256 -sigopt rsa_pss_saltlen:32 \
    -verify "$trust/signer.pem" -signature "$candidate/generation.sig" "$manifest" >/dev/null 2>&1 || fail
fi

stage=generation-schema
jq -e --arg env "$environment" '
  def matches($pattern): type == "string" and test($pattern);
  def digest: matches("\\A[a-f0-9]{64}\\z");
  def source($pattern): type == "object" and keys == ["object","sha256"] and
    (.object | matches($pattern)) and (.sha256 | digest);
  type == "object" and keys == ["environment","lock","mail","package","platform","schema","snapshot"] and
  .schema == 1 and .environment == $env and
  (.lock | type == "object" and keys == ["inventory_sha256","object","sha256"] and
    (.object | matches("\\Aopenbao-unseal/[0-9]{8}-[0-9]{6}\\.age\\z")) and
    ([.inventory_sha256,.sha256] | all(.[]; digest))) and
  (.snapshot | source("\\Aopenbao-snapshots/openbao-[0-9]{8}-[0-9]{6}\\.snap\\z")) and
  (.package | type == "object" and keys == ["id","sha256"] and
    (.id | matches("\\A[a-f0-9]{32}\\z")) and (.sha256 | digest)) and
  (.platform | type == "object" and keys == ["artifact_closure_sha256","git_commit","manifest_digest","openbao_version","stalwart_version"] and
    (.artifact_closure_sha256 | digest) and (.git_commit | matches("\\A[a-f0-9]{40}\\z")) and
    (.manifest_digest | matches("\\Asha256:[a-f0-9]{64}\\z")) and
    ([.openbao_version,.stalwart_version] | all(.[]; matches("\\A[0-9]+\\.[0-9]+\\.[0-9]+\\z")))) and
  (.mail | type == "object" and keys == ["archive_sha256","backup_sha256","claim_uid","receipt_sha256","snapshot_id"] and
    ([.archive_sha256,.backup_sha256,.receipt_sha256] | all(.[]; digest)) and
    (.claim_uid | matches("\\A[a-f0-9]{8}(-[a-f0-9]{4}){3}-[a-f0-9]{12}\\z")) and
    (.snapshot_id | matches("\\A[a-f0-9]{32}\\z")))
' "$manifest" >/dev/null 2>&1 || fail

# Rollback and freshness checks use only authenticated metadata.
if [[ "$operation" != verify-control && "$operation" != assess-freshness ]]; then
  stage=artifact-digests
  bound=0
  while IFS=$'\t' read -r name expected; do
    bind_digest "$candidate/$name" "$expected" || fail
    bound=$((bound + 1))
  done < <(jq -er '[
    ["capsule.kms",.package.sha256], ["openbao.snap",.snapshot.sha256], ["openbao-lock.age",.lock.sha256], ["openbao-lock-list.json",.lock.inventory_sha256],
    ["mail-backup.json",.mail.backup_sha256], ["mail-volume.json",.mail.receipt_sha256],
    ["kopia-repository.tar",.mail.archive_sha256], ["platform-artifacts.json",.platform.artifact_closure_sha256]
  ] | .[] | @tsv' "$manifest")
  [[ "$bound" == 8 && $(stat -c '%s' -- "$candidate/capsule.kms") -le 8192 ]] || fail
fi

stage=platform-artifact-binding
artifacts="$candidate/platform-artifacts.json"
regular_file "$artifacts" && [[ $(stat -c '%s' -- "$artifacts") -le 2097152 ]] || fail
if [[ "$operation" == verify-control || "$operation" == assess-freshness ]]; then
  bind_digest "$artifacts" "$(jq -er '.platform.artifact_closure_sha256' "$manifest")" || fail
fi
jq -e -s --slurpfile m "$manifest" '
  length == 1 and
  (.[0] | type == "object" and keys == ["artifacts","git_commit","root_manifest_digest","schema","source_bundle_sha256"] and
    .schema == 1 and .git_commit == $m[0].platform.git_commit and .root_manifest_digest == $m[0].platform.manifest_digest and
    (.source_bundle_sha256 | type == "string" and test("\\A[a-f0-9]{64}\\z")) and
    (.artifacts | type == "array" and length > 0 and
      all(.[]; type == "object" and keys == ["kind","name","sha256"] and
        (.kind | IN("chart","image","oci","tool","trust")) and (.name | type == "string" and length > 0) and
        (.sha256 | type == "string" and test("\\A[a-f0-9]{64}\\z"))) and
      (map([.kind,.name]) | length == (unique | length)) and
      any(.[]; .kind == "oci" and ("sha256:" + .sha256) == $m[0].platform.manifest_digest)))
' "$artifacts" >/dev/null 2>&1 || fail
if [[ "$operation" == verify-control ]]; then
  printf 'RECOVERY_GENERATION=CONTROL_VERIFIED\n'
  exit
fi

stage=native-mail-receipts
backup="$candidate/mail-backup.json"
volume="$candidate/mail-volume.json"
inventory="$candidate/openbao-lock-list.json"
for metadata in "$backup" "$volume"; do
  regular_file "$metadata" && [[ $(stat -c '%s' -- "$metadata") -le 2097152 ]] || fail
done
if [[ "$operation" == assess-freshness ]]; then
  stage=artifact-digests
  regular_file "$inventory" && [[ $(stat -c '%s' -- "$inventory") -le 10485760 ]] || fail
  bind_digest "$inventory" "$(jq -er '.lock.inventory_sha256' "$manifest")" || fail
  bind_digest "$backup" "$(jq -er '.mail.backup_sha256' "$manifest")" || fail
  bind_digest "$volume" "$(jq -er '.mail.receipt_sha256' "$manifest")" || fail
  stage=native-mail-receipts
fi
jq -e -s -L "$script_root" --slurpfile b "$backup" --slurpfile m "$manifest" '
  include "recovery-source";
  length == 1 and ($b | length == 1) and ($m | length == 1) and
  recovery_backup($b[0]) and
  (.[0] | recovery_volume_identity($b[0];$m[0].mail.claim_uid) and recovery_volume_complete and
    .status.snapshotID == $m[0].mail.snapshot_id)
' "$volume" >/dev/null 2>&1 || fail

epoch() {
  [[ "$1" =~ ^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}Z$ ]] || return 1
  local parsed
  parsed=$(date -u -d "$1" +'%s %Y-%m-%dT%H:%M:%SZ' 2>/dev/null) || return
  [[ "${parsed#* }" == "$1" ]] || return 1
  printf '%s\n' "${parsed%% *}"
}

stage='backup-generation-window'
snapshot_name=$(jq -er '.snapshot.object' "$manifest")
lock_name=$(jq -er '.lock.object' "$manifest")
snapshot_time=${snapshot_name#openbao-snapshots/openbao-}
lock_time=${lock_name#openbao-unseal/}
snapshot_time=${snapshot_time%.snap}
lock_time=${lock_time%.age}
selected_lock=$(select_lock "$inventory" "$snapshot_time") || fail
[[ "$selected_lock" == "$lock_name" ]] || fail
stamp_to_utc() {
  printf '%s-%s-%sT%s:%s:%sZ\n' "${1:0:4}" "${1:4:2}" "${1:6:2}" "${1:9:2}" "${1:11:2}" "${1:13:2}"
}
if [[ "$operation" == assess-freshness ]]; then cutoff=$(date -u +'%Y-%m-%dT%H:%M:%SZ') || fail; fi
cutoff_epoch=$(epoch "$cutoff") || fail
snapshot_epoch=$(epoch "$(stamp_to_utc "$snapshot_time")") || fail
lock_epoch=$(epoch "$(stamp_to_utc "$lock_time")") || fail
mail_epoch=$(epoch "$(jq -er '.status.completionTimestamp' "$volume")") || fail
backup_epoch=$(epoch "$(jq -er '.status.completionTimestamp' "$backup")") || fail
((lock_epoch <= snapshot_epoch && mail_epoch <= backup_epoch && backup_epoch <= cutoff_epoch && snapshot_epoch <= cutoff_epoch)) || fail
oldest_epoch=$snapshot_epoch
if ((mail_epoch < oldest_epoch)); then oldest_epoch=$mail_epoch; fi
age_seconds=$((cutoff_epoch - oldest_epoch))
if [[ "$operation" == assess-freshness ]]; then
  freshness=backup_current
  if ((age_seconds > max_age)); then freshness=backup_stale; fi
  jq -nc --arg generation "$approved_manifest" --arg status "$freshness" --arg assessed_at "$cutoff" \
    --argjson oldest "$oldest_epoch" --argjson age "$age_seconds" --argjson limit "$max_age" '
      {schema:1,generation_sha256:$generation,status:$status,assessed_at:$assessed_at,
       oldest_backup_at:($oldest|todateiso8601),backup_age_seconds:$age,max_age_seconds:$limit}
    '
  [[ "$freshness" == backup_current ]] || exit 1
  exit
fi
((age_seconds <= max_age)) || fail

if [[ "$operation" == assemble ]]; then
  stage=atomic-candidate
  mv -nT -- "$candidate" "$4"
  [[ ! -e "$candidate" && -d "$4" ]] || fail
  printf 'RECOVERY_GENERATION=ASSEMBLED_UNSIGNED\n'
  exit
fi
if [[ "$operation" == verify ]]; then
  printf 'RECOVERY_GENERATION=VERIFIED_OFFLINE\n'
  exit
fi
if [[ "$operation" == preflight ]]; then
  stage=bootstrap-media
  media=$6
  private_dir "$media" && [[ ! "$media" -ef "$trust" &&
    ! -L "$media/blobs" && ! -L "$media/blobs/sha256" ]] || fail
  bind_digest "$media/platform-source.tar" "$(jq -er '.source_bundle_sha256' "$artifacts")" || fail
  artifact_digests=$(jq -ers '.[0].artifacts | map(.sha256) | unique[]' "$artifacts") || fail
  while IFS= read -r digest; do
    [[ "$digest" =~ ^[a-f0-9]{64}$ ]] || fail
    bind_digest "$media/blobs/sha256/$digest" "$digest" || fail
  done <<<"$artifact_digests"
  printf 'RECOVERY_GENERATION=BOOTSTRAP_VERIFIED\n'
  exit
fi

stage='output-target'
[[ "$6" =~ ^[a-zA-Z0-9][a-zA-Z0-9._-]{0,79}$ ]] || fail
prepare_volatile "$5"
stage='output-target'
output="$5/$6"
[[ ! -e "$output" && ! -L "$output" ]] || fail
mkdir -- "$temp/output"
if [[ "$operation" == open-direct ]]; then
  require_capsule_age
  stage=direct-identities
  for identity in "$8" "$9"; do
    [[ "$identity" == /* ]] && private_dir "$(dirname -- "$identity")" && regular_file "$identity" &&
      [[ -O "$identity" && $(stat -c '%a:%h' -- "$identity") == 600:1 &&
        $(stat -f -c '%T' -- "$identity") == tmpfs && $(stat -c '%s' -- "$identity") -le 16384 ]] || fail
  done
  cp -- "$manifest" "$temp/generation.json"
  bind_digest "$temp/generation.json" "$approved_manifest" || fail
  manifest="$temp/generation.json"
  cp -- "$8" "$temp/output/sops-age"
  cp -- "$9" "$temp/openbao-age"
else
  prepare_kms
  stage=kms-decrypt
  package=$(jq -er '.package.id' "$manifest")
  # Re-bind the small ciphertext after moving it into the private workspace.
  cp -- "$candidate/capsule.kms" "$temp/capsule.kms"
  bind_digest "$temp/capsule.kms" "$(jq -er '.package.sha256' "$manifest")" || fail
  # The managed executor's authorization can expire while the payloads are rehashed.
  if [[ -v RECOVERY_DECRYPT_DEADLINE_EPOCH ]]; then
    stage=decrypt-authorization
    [[ "$RECOVERY_DECRYPT_DEADLINE_EPOCH" =~ ^[1-9][0-9]{0,10}$ ]] || fail
    now=$(date -u +%s) || fail
    ((now < RECOVERY_DECRYPT_DEADLINE_EPOCH)) || fail
    stage=kms-decrypt
  fi
  aws_kms decrypt "${key_args[@]}" --encryption-context "$(context_for "$package")" \
    --ciphertext-blob "fileb://$temp/capsule.kms" >"$temp/decrypt.json" || fail
  jq -er --arg key "$kms_key" 'select(.KeyId == $key and .EncryptionAlgorithm == "SYMMETRIC_DEFAULT") | .Plaintext' "$temp/decrypt.json" |
    openssl base64 -A -d >"$temp/identities.json" || fail
  stage='identity-readback'
  canonical_json "$temp/identities.json" 4096 || fail
  jq -er 'select(keys == ["bao","sops"]) | .sops | select(type == "string" and startswith("AGE-SECRET-KEY-PQ-1"))' \
    "$temp/identities.json" >"$temp/output/sops-age" 2>/dev/null || fail
  jq -er --arg bao_prefix "$bao_identity_prefix" \
    'select(keys == ["bao","sops"]) | .bao | select(type == "string" and startswith($bao_prefix))' \
    "$temp/identities.json" >"$temp/openbao-age" 2>/dev/null || fail
fi
stage='identity-readback'
[[ $(age-keygen -y "$temp/output/sops-age" 2>/dev/null) == "$sops_recipient" &&
$(age-keygen -y "$temp/openbao-age" 2>/dev/null) == "$bao_recipient" ]] || fail
stage=openbao-lock
cp -- "$candidate/openbao-lock.age" "$temp/lock.age"
bind_digest "$temp/lock.age" "$(jq -er '.lock.sha256' "$manifest")" || fail
age --decrypt --identity "$temp/openbao-age" --output "$temp/pair.json" "$temp/lock.age" 2>/dev/null || fail
canonical_json "$temp/pair.json" 2048 || fail
jq -e 'keys == ["root-token","unseal-key"] and
  (.["root-token"] | type == "string" and test("\\A[A-Za-z0-9._-]{8,256}\\z")) and
  (.["unseal-key"] | type == "string" and test("\\A[A-Za-z0-9+/]{16,512}={0,2}\\z"))
' "$temp/pair.json" >/dev/null 2>&1 || fail
jq -erj '.["root-token"]' "$temp/pair.json" >"$temp/output/root-token"
jq -erj '.["unseal-key"]' "$temp/pair.json" >"$temp/output/unseal-key"
if [[ "$operation" == open-direct ]]; then
  jq -erj '.snapshot.sha256' "$manifest" >"$temp/output/snapshot.sha256" || fail
fi
stage=atomic-handoff
mv -nT -- "$temp/output" "$output"
[[ ! -e "$temp/output" && -d "$output" ]] || fail
printf 'RECOVERY_CAPSULE=OPENED_VOLATILE\n'
