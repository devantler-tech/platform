#!/usr/bin/env bash
# Shared AWS session boundary for the isolated publisher and archive reader.

recovery_archive_aws_init() {
  local work=$1 mode=$2
  archive_aws_region=$3
  archive_aws_role=$4
  archive_aws_generation=$5
  [[ $archive_aws_generation =~ ^[a-f0-9]{64}$ && "$work" == /* && -d "$work" && -O "$work" &&
    ! -L "$work" && $(stat -c '%a' "$work") == 700 && $(stat -f -c '%T' "$work") == tmpfs ]] || return 1
  case "$mode" in
    reader) archive_aws_profile=recovery-archive ;;
    publisher) archive_aws_profile=recovery-archive-publisher ;;
    *) return 1 ;;
  esac
  mkdir -- "$work/home" || return 1
  archive_aws_name="dr-archive-$mode-${archive_aws_generation:0:24}"
  archive_aws_credentials="$work/session.credentials"
  archive_aws_expiration="$work/session.expiration"
  archive_aws_env=(env -i "PATH=$PATH" LC_ALL=C "HOME=$work/home" "TMPDIR=$work" AWS_CONFIG_FILE=/dev/null
    AWS_EC2_METADATA_V1_DISABLED=true AWS_IGNORE_CONFIGURED_ENDPOINT_URLS=true AWS_STS_REGIONAL_ENDPOINTS=regional
    AWS_MAX_ATTEMPTS=1 AWS_CLI_AUTO_PROMPT=off)
  archive_aws_options=(--region "$archive_aws_region" --no-cli-pager --no-cli-auto-prompt --output json
    --cli-connect-timeout 8 --cli-read-timeout 30)
  [[ $("${archive_aws_env[@]}" AWS_SHARED_CREDENTIALS_FILE=/dev/null aws --version </dev/null 3>&- 4<&-) == aws-cli/2.* ]]
}

recovery_archive_aws_session_valid() {
  local expiry
  [[ -s "$archive_aws_credentials" && -s "$archive_aws_expiration" ]] &&
    IFS= read -r expiry <"$archive_aws_expiration" && [[ "$expiry" =~ ^[1-9][0-9]{9,10}$ ]] &&
    ((expiry > $(date -u +%s) + $1))
}

recovery_archive_aws_assume() {
  local response expiry account expected_arn now
  IFS=: read -r _ _ _ _ account _ <<<"$archive_aws_role"
  expected_arn="arn:aws:sts::$account:assumed-role/${archive_aws_role##*/}/$archive_aws_name"
  response=$("${archive_aws_env[@]}" AWS_SHARED_CREDENTIALS_FILE=/dev/null aws "${archive_aws_options[@]}" \
    sts assume-role --role-arn "$archive_aws_role" --role-session-name "$archive_aws_name" \
    --source-identity "$archive_aws_generation" --duration-seconds 900 </dev/null 3>&- 4<&-) || return 1
  expiry=$(jq -er --arg identity "$archive_aws_generation" --arg arn "$expected_arn" '
    select(.SourceIdentity==$identity and .AssumedRoleUser.Arn==$arn) |
    .Credentials | select(
      (.AccessKeyId | type=="string" and test("\\AASIA[A-Z0-9]{12,124}\\z")) and
      (.SecretAccessKey | type=="string" and test("\\A[A-Za-z0-9/+=]{32,128}\\z")) and
      (.SessionToken | type=="string" and test("\\A[A-Za-z0-9_./+=-]{16,32768}\\z"))
    ) | .Expiration | select(type=="string")
  ' <<<"$response") || return 1
  expiry=$(date -u -d "$expiry" +%s) || return 1
  now=$(date -u +%s)
  ((expiry > now + 60 && expiry <= now + 960)) || return 1
  jq -er --arg profile "$archive_aws_profile" '
    .Credentials | "[\($profile)]\naws_access_key_id = \(.AccessKeyId)\naws_secret_access_key = \(.SecretAccessKey)\naws_session_token = \(.SessionToken)"
  ' <<<"$response" >"$archive_aws_credentials.next" || return 1
  printf '%s\n' "$expiry" >"$archive_aws_expiration.next" || return 1
  mv -fT -- "$archive_aws_credentials.next" "$archive_aws_credentials" &&
    mv -fT -- "$archive_aws_expiration.next" "$archive_aws_expiration"
}

recovery_archive_aws_invoke() {
  "${archive_aws_env[@]}" "AWS_SHARED_CREDENTIALS_FILE=$archive_aws_credentials" AWS_EC2_METADATA_DISABLED=true \
    aws --profile "$archive_aws_profile" "${archive_aws_options[@]}" s3api "$@" </dev/null 3>&- 4<&-
}

recovery_archive_aws() {
  recovery_archive_aws_session_valid 60 || recovery_archive_aws_assume || return 1
  recovery_archive_aws_invoke "$@"
}

recovery_archive_aws_abort() {
  recovery_archive_aws_session_valid 0 || return 1
  recovery_archive_aws_invoke abort-multipart-upload "$@"
}
