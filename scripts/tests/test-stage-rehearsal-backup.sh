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

echo 'PASS: scoped Stage backup locations and session reference'
