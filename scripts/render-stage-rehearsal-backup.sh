#!/usr/bin/env bash
set -euo pipefail

if [[ $# != 2 || ! $1 =~ ^(seed|restore)$ || ! ${GITHUB_RUN_ID:-} =~ ^[1-9][0-9]{6,14}$ ||
  ! ${GITHUB_SHA:-} =~ ^[a-f0-9]{40}$ || ! -f $2 || -L $2 ]]; then
  echo 'Usage: render-stage-rehearsal-backup.sh <seed|restore> <verified session file>' >&2
  exit 1
fi

phase=$1
session=$2
endpoint=$(jq -er --arg phase "$phase" --arg run "$GITHUB_RUN_ID" --arg sha "$GITHUB_SHA" '
  select(.phase == $phase and .platformRun == $run and .platformHead == $sha
    and .bucket == "platform-recovery-rehearsal" and (.expiresAt | fromdateiso8601) >= (now + 300)) |
  .endpoint | select(test("\\Ahttps://[a-f0-9]{32}\\.r2\\.cloudflarestorage\\.com\\z"))
' "$session") || {
  echo 'The Stage backup session is expired or has the wrong scope.' >&2
  exit 1
}

case "$phase" in
  seed) velero_mode=ReadWrite ;;
  restore) velero_mode=ReadOnly ;;
esac
cd "$(dirname "${BASH_SOURCE[0]}")/.."

jq -n --arg endpoint "$endpoint" --arg mode "$velero_mode" --arg run "$GITHUB_RUN_ID" '{
  apiVersion: "velero.io/v1",
  kind: "BackupStorageLocation",
  metadata: {name: "default", namespace: "velero"},
  spec: {
    provider: "aws", accessMode: $mode, default: true,
    objectStorage: {bucket: "platform-recovery-rehearsal", prefix: ("velero/stage-" + $run)},
    credential: {name: "stage-recovery-r2", key: "cloud"},
    config: {region: "auto", s3ForcePathStyle: "true", s3Url: $endpoint, checksumAlgorithm: ""}
  }
}' | yq -P '.'
printf '%s\n' '---'
yq -o=json '.' k8s/bases/infrastructure/umami/object-store.yaml |
  jq -e --arg endpoint "$endpoint" '
    .spec.configuration |= (
      .destinationPath = "s3://platform-recovery-rehearsal/cnpg/umami-db" |
      .endpointURL = $endpoint |
      .s3Credentials.sessionToken = {name: "umami-db-backup-r2", key: "SESSION_TOKEN"}
    )
  ' | yq -P '.'
