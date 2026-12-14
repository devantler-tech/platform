#!/usr/bin/env bash
# Simulated STS. Each S3 call has to carry the acquired generation scope.

fixture_archive_session() {
  local mode=$1 role=$2 fixture=$3 expected_profile=$4 generation name identity arn expiry
  shift 4
  [[ ! -v AWS_ACCESS_KEY_ID && ! -v AWS_SECRET_ACCESS_KEY && ! -v AWS_SESSION_TOKEN && ! -v AWS_ENDPOINT_URL &&
    ! -v RECOVERY_ARCHIVE_PUBLISH_APPROVED && ! -v RECOVERY_AWS_CALLS_APPROVED && ! -v HCLOUD_TOKEN &&
    "$AWS_CONFIG_FILE" == /dev/null && "$AWS_EC2_METADATA_V1_DISABLED" == true &&
    "$AWS_IGNORE_CONFIGURED_ENDPOINT_URLS" == true && "$AWS_STS_REGIONAL_ENDPOINTS" == regional &&
    $(stat -f -c '%T' "$HOME") == tmpfs && $(stat -f -c '%T' "$TMPDIR") == tmpfs ]]
  if (: <&4) 2>/dev/null; then exit 2; fi
  if [[ "$*" == --version ]]; then
    printf '%s\n' aws-cli/2.fixture
    exit
  fi
  if [[ "${11:-}" == sts ]]; then
    [[ "$AWS_SHARED_CREDENTIALS_FILE" == /dev/null && ! -v AWS_EC2_METADATA_DISABLED &&
      "${*:1:6}" == '--region eu-west-1 --no-cli-pager --no-cli-auto-prompt --output json' &&
      "${*:7:7}" == '--cli-connect-timeout 8 --cli-read-timeout 30 sts assume-role --role-arn' &&
      "${14}" == "$role" && "${15}" == --role-session-name && "${17}" == --source-identity &&
      "${*:19:2}" == '--duration-seconds 900' && $# == 20 ]]
    generation=${18}
    [[ "$generation" =~ ^[a-f0-9]{64}$ && "$generation" == "$(<"$fixture/generation")" ]]
    name="dr-archive-$mode-${generation:0:24}"
    [[ "${16}" == "$name" ]]
    identity=$generation
    if [[ -f "$fixture/wrong-session-identity" ]]; then identity=$(printf '%064d' 0); fi
    arn="arn:aws:sts::123456789012:assumed-role/${role##*/}/$name"
    if [[ -f "$fixture/wrong-session-role" ]]; then arn="${arn%/*}/unexpected-role-session"; fi
    expiry=$(date -u -d '15 minutes' +%FT%TZ)
    if [[ -f "$fixture/expired-session" ]]; then expiry=$(date -u -d '1 minute ago' +%FT%TZ); fi
    printf '%s\n' "$generation" >>"$fixture/sessions"
    printf '%s\n' "$generation" >"$TMPDIR/fixture-identity"
    jq -nc --arg identity "$identity" --arg arn "$arn" --arg expiry "$expiry" --arg token "fictional-session-$generation" '{
      SourceIdentity:$identity,AssumedRoleUser:{Arn:$arn},
      Credentials:{AccessKeyId:"ASIAFIXTUREARCHIVE99",SecretAccessKey:"ArchiveFixtureSecret000000000000000000000",
                   SessionToken:$token,Expiration:$expiry}}'
    exit
  fi
  [[ "$AWS_EC2_METADATA_DISABLED" == true && "$AWS_SHARED_CREDENTIALS_FILE" == "$TMPDIR/session.credentials" &&
    $(stat -c '%a' "$AWS_SHARED_CREDENTIALS_FILE") == 600 ]]
  generation=$(<"$TMPDIR/fixture-identity")
  [[ "$generation" =~ ^[a-f0-9]{64}$ &&
    "$generation" == "$(<"$fixture/generation")" && "$1" == --profile && "$2" == "$expected_profile" ]]
  grep -Fxq "[$expected_profile]" "$AWS_SHARED_CREDENTIALS_FILE"
  grep -Fxq "aws_session_token = fictional-session-$generation" "$AWS_SHARED_CREDENTIALS_FILE"
}
