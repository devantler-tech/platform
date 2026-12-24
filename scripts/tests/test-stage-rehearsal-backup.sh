#!/usr/bin/env bash
set -euo pipefail

cd "$(dirname "${BASH_SOURCE[0]}")/../.."
scratch=$(mktemp -d)
trap 'rm -rf -- "$scratch"' EXIT

export GITHUB_RUN_ID=12345678 GITHUB_SHA=1234567890123456789012345678901234567890
for phase in seed restore; do
  jq -n --arg phase "$phase" --arg run "$GITHUB_RUN_ID" --arg head "$GITHUB_SHA" '{
    phase: $phase, platformRun: $run, platformHead: $head, bucket: "platform-recovery-rehearsal",
    endpoint: "https://0123456789abcdef0123456789abcdef.r2.cloudflarestorage.com",
    expiresAt: ((now + 900) | todate),
    credentials: {sessionToken: "fixture-token-must-not-be-rendered"}
  }' >"$scratch/session.json"
  bash scripts/render-stage-rehearsal-backup.sh "$phase" "$scratch/session.json" >"$scratch/rendered.yaml"
  yq -N -o=json -I=0 '.' "$scratch/rendered.yaml" | jq -es --arg phase "$phase" '
    length == 2 and ([.[] | .kind] | sort) == ["BackupStorageLocation", "ObjectStore"] and
    (.[0].spec.objectStorage.prefix == "velero/stage-12345678" and
      .[0].spec.accessMode == (if $phase == "seed" then "ReadWrite" else "ReadOnly" end)) and
    .[1].spec.configuration.destinationPath == "s3://platform-recovery-rehearsal/cnpg/umami-db" and
    .[1].spec.configuration.s3Credentials.sessionToken.key == "SESSION_TOKEN" and
    (any(.[]; tostring | contains("fixture-token-must-not-be-rendered")) | not)
  ' >/dev/null
done

if bash scripts/render-stage-rehearsal-backup.sh seed "$scratch/session.json" ||
  GITHUB_RUN_ID=87654321 bash scripts/render-stage-rehearsal-backup.sh restore "$scratch/session.json"; then
  echo 'The Stage backup renderer accepted a session issued to a different phase or run.' >&2
  exit 1
fi
jq '.expiresAt = ((now + 15) | todate)' "$scratch/session.json" >"$scratch/expiring.json"
if bash scripts/render-stage-rehearsal-backup.sh restore "$scratch/expiring.json"; then
  echo 'The Stage backup renderer accepted a session near expiry.' >&2
  exit 1
fi

bash scripts/render-stage-rehearsal-mail.sh restore >"$scratch/mail.yaml"
yq -N -o=json -I=0 '.' "$scratch/mail.yaml" | jq -es '
  length == 5 and all(.[]; .metadata.namespace == "private-mail") and
  any(.[]; .kind == "PersistentVolumeClaim" and .spec.storageClassName == "email-encrypted-v2" and
    .spec.selector.matchLabels == {"velero.io/dynamic-pv-restore": "stage-mail-12345678"}) and
  any(.[]; .kind == "StatefulSet" and .metadata.name == "private-mail" and
    .spec.template.metadata.annotations["backup.velero.io/backup-volumes"] == "data-1x" and
    .spec.template.spec.containers[0].ports == [{name: "management", containerPort: 8080}]) and
  any(.[]; .kind == "NetworkPolicy" and .spec.policyTypes == ["Ingress", "Egress"] and
    .spec.ingress == null and .spec.egress == null)
' >/dev/null
bash scripts/render-stage-rehearsal-mail-transfer.sh backup | jq -e '
  .kind == "Backup" and .spec.includedNamespaces == ["private-mail"] and .spec.snapshotVolumes == false
' >/dev/null
bash scripts/render-stage-rehearsal-mail-transfer.sh download 0123456789abcdef0123456789abcdef | jq -e '
  .kind == "DataDownload" and .spec.targetVolume.pvc == "email-data-encrypted-1x" and
  .spec.targetVolume.namespace == "private-mail" and .spec.sourceNamespace == "private-mail"
' >/dev/null
if bash scripts/render-stage-rehearsal-mail-transfer.sh download invalid; then
  echo 'The Stage mail restore accepted a malformed snapshot identity.' >&2
  exit 1
fi

GITHUB_RUN_ATTEMPT=1 bash scripts/render-stage-rehearsal-umami.sh seed |
  yq -o=json '.' | jq -e '.spec.plugins[0].parameters.serverName == "umami-db"' >/dev/null
GITHUB_RUN_ATTEMPT=1 bash scripts/render-stage-rehearsal-umami.sh restore |
  yq -o=json '.' | jq '.metadata.uid = "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"' >"$scratch/umami-cluster.json"
jq -e '
  .spec.plugins[0].parameters.serverName == "umami-db-dr-12345678-1" and .spec.storage.storageClass == "longhorn-v2"
  and .spec.bootstrap.initdb.database == "umami" and .spec.managed == null
' "$scratch/umami-cluster.json" >/dev/null
yq -N -o=json 'select(.kind == "ObjectStore")' "$scratch/rendered.yaml" |
  jq '.metadata.uid = "eeeeeeee-dddd-cccc-bbbb-aaaaaaaaaaaa"' >"$scratch/umami-store.json"
jq -n --slurpfile cluster "$scratch/umami-cluster.json" --slurpfile store "$scratch/umami-store.json" \
  '{cluster: $cluster[0], store: $store[0]}' >"$scratch/umami-before.json"

verify_archive() {
  jq -en --slurpfile before "$scratch/umami-before.json" --slurpfile cluster "$1" --slurpfile store "$2" \
    -f scripts/verify-stage-umami-archive.jq >/dev/null
}
jq '.metadata.generation = 2' "$scratch/umami-cluster.json" >"$scratch/umami-advanced.json"
verify_archive "$scratch/umami-advanced.json" "$scratch/umami-store.json"
for drift in '.metadata.uid = "11111111-2222-3333-4444-555555555555"' \
  '.metadata.deletionTimestamp = "2026-01-01T00:00:00Z"' '.spec.plugins[0].parameters.serverName = "umami-db"'; do
  jq "$drift" "$scratch/umami-cluster.json" >"$scratch/umami-drift.json"
  if verify_archive "$scratch/umami-drift.json" "$scratch/umami-store.json"; then
    printf 'The Stage verifier accepted a changed Umami database: %s\n' "$drift" >&2
    exit 1
  fi
done
for drift in '.metadata.uid = "11111111-2222-3333-4444-555555555555"' \
  '.spec.configuration.destinationPath = "s3://platform-recovery-rehearsal/cnpg/other-run"' \
  'del(.spec.configuration.s3Credentials.sessionToken)'; do
  jq "$drift" "$scratch/umami-store.json" >"$scratch/umami-drift.json"
  if verify_archive "$scratch/umami-cluster.json" "$scratch/umami-drift.json"; then
    printf 'The Stage verifier accepted a changed Umami archive store: %s\n' "$drift" >&2
    exit 1
  fi
done

echo 'PASS: scoped Stage backups, the Stalwart restore inputs, and the recovered Umami archive binding'
