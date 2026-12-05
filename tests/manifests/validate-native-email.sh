#!/usr/bin/env bash
set -euo pipefail

custody=/data/artifacts/vault-email-custody.jsonl
EMAIL_CREDENTIAL_NATIVE_TEST=1 timeout 5m go test -count=1 -json ./scripts/tests/vault-email-credentials | tee "$custody"
jq -es 'any(.[]; .Action == "pass" and .Test == "TestPinnedOpenBaoPreservesValuesAndVersions")' "$custody" >/dev/null

mail=/data/artifacts/mail-configuration.log
shellcheck scripts/tests/test-private-mail-configuration.sh
# Nested fixture containers need additional startup time on the same hosted runner.
status=0
timeout 15m bash scripts/tests/test-private-mail-configuration.sh 2>&1 | tee "$mail" || status=$?
if ((status != 0)); then
  printf 'Native mail configuration fixture exited with status %d\n' "$status" >&2
  exit "$status"
fi
grep -Fq 'PASS: native mail configuration, receiving continuity' "$mail"

gateway=/data/artifacts/gateway-client-identity.jsonl
EMAIL_CLIENT_IDENTITY_NATIVE_TEST=1 timeout 5m go test -count=1 -json ./scripts/tests/ingress-client-address | tee "$gateway"
jq -es '
  [.[] | select(.Action == "pass") | .Test] as $passed |
  all(["TestNativeGatewayReplacesSpoofedClientIdentity", "TestNativeProxyGatewayReplacesSpoofedClientIdentity",
    "TestNativeGatewayPhysicalPeerFenceRejectsForgedTransport"][]; . as $test | $passed | index($test) != null)
' "$gateway" >/dev/null
