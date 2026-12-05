#!/usr/bin/env bash
set -euo pipefail

require_pass() {
  local report="$1" test_name="$2"
  jq -es --arg name "$test_name" 'any(.[]; .Action == "pass" and .Test == $name)' "$report" >/dev/null
}

backup=/data/artifacts/vault-backup-tooling.jsonl
VAULT_BACKUP_TOOLING_NATIVE_TEST=1 timeout 5m go test -count=1 -json ./scripts/tests/vault-backup-recovery | tee "$backup"
require_pass "$backup" TestPinnedSnapshotReadbackTooling

longhorn=/data/artifacts/longhorn-readonly.jsonl
LONGHORN_UI_NATIVE_TEST=1 timeout 5m go test -race -count=1 -json ./scripts/tests/longhorn-ui-readonly | tee "$longhorn"
require_pass "$longhorn" TestReadOnlyRequestsAgainstNativeTraefik

recovery=/data/artifacts/openbao-recovery.jsonl
shellcheck scripts/run-openbao-backup-sandbox.sh
recovery_image=$(go run ./scripts/openbao-backup-recovery image)
docker pull "$recovery_image"
OPENBAO_BACKUP_RECOVERY_NATIVE_TEST=1 timeout 8m go test -count=1 -json ./scripts/openbao-backup-recovery | tee "$recovery"
require_pass "$recovery" TestPinnedServerRestoresSnapshotAndRejectsInvalidRecovery
require_pass "$recovery" TestPinnedServerRestoresCanonicalEmailCredentials
require_pass "$recovery" TestPinnedServerRestoresEmailStorageKeyAndAccountCredentials
require_pass "$recovery" TestPinnedServerRestoresTheFullOriginalRetainedInputRecord
