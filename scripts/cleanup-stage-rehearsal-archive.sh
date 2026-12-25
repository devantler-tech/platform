#!/usr/bin/env bash
set +x
set -euo pipefail

cd "$(dirname "${BASH_SOURCE[0]}")/.."
# shellcheck source=scripts/stage-rehearsal-workflow.shlib
source scripts/stage-rehearsal-workflow.shlib
if [[ $# != 1 || ! $1 =~ ^(seed|restore)$ ]] || ! require_stage_rehearsal_workflow; then
  echo 'Fixture cleanup requires the protected Stage rehearsal workflow.' >&2
  exit 1
fi

session="/dev/shm/platform-stage-r2-$GITHUB_RUN_ID-$1/session.json"
custody="/dev/shm/platform-stage-fixture-$GITHUB_RUN_ID-$GITHUB_RUN_ATTEMPT"
[[ -f $session && ! -L $session && -d $custody && ! -L $custody && -s $custody/source-uid ]]
endpoint=$(jq -er --arg phase "$1" --arg run "$GITHUB_RUN_ID" --arg head "$GITHUB_SHA" '
  select(.phase == $phase and .platformRun == $run and .platformHead == $head
    and .bucket == "platform-recovery-rehearsal" and (.expiresAt | fromdateiso8601) >= (now + 90)) |
  .endpoint | select(test("\\Ahttps://[a-f0-9]{32}\\.r2\\.cloudflarestorage\\.com\\z"))
' "$session") || {
  echo 'Stage fixture cleanup needs a valid write session for this run.' >&2
  exit 1
}

aws_stage() {
  AWS_ACCESS_KEY_ID=$(jq -er '.credentials.accessKeyId' "$session") \
  AWS_SECRET_ACCESS_KEY=$(jq -er '.credentials.secretAccessKey' "$session") \
  AWS_SESSION_TOKEN=$(jq -er '.credentials.sessionToken' "$session") \
  AWS_CONFIG_FILE=/dev/null AWS_SHARED_CREDENTIALS_FILE=/dev/null AWS_EC2_METADATA_DISABLED=true \
  AWS_MAX_ATTEMPTS=2 aws --no-cli-pager --region auto --cli-connect-timeout 5 --cli-read-timeout 10 \
    --endpoint-url "$endpoint" "$@" 2>/dev/null
}

# The seed issuer checks that the dedicated fixture bucket is empty before it
# grants write access. Remove only the two Barman servers and this run's Velero
# prefix, and then read those same prefixes back.
for prefix in "cnpg/umami-db/umami-db/" "cnpg/umami-db/umami-db-dr-$GITHUB_RUN_ID-$GITHUB_RUN_ATTEMPT/" \
  "velero/stage-$GITHUB_RUN_ID/"; do
  if ! aws_stage s3 rm "s3://platform-recovery-rehearsal/$prefix" --recursive --only-show-errors; then
    echo 'Could not remove the Stage archive fixture.' >&2
    exit 1
  fi
  count=$(aws_stage s3api list-objects-v2 --bucket platform-recovery-rehearsal \
    --prefix "$prefix" --max-keys 1 --query KeyCount --output text)
  [[ $count == 0 ]] || {
    echo 'Objects remain under a Stage rehearsal prefix.' >&2
    exit 1
  }
done
rm -rf -- "$custody"
echo 'Removed the Stage rehearsal archive fixtures and verified the prefixes are empty.'
