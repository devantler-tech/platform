#!/usr/bin/env bash
# Resync Velero's ExternalSecrets from OpenBao and wait until each one has
# synced since this call, so Velero's backup location uses the vault's current
# values. The rebuild runs it after restoring OpenBao (dr-rebuild.yaml).
#
# External Secrets syncs an ExternalSecret again when its labels or annotations
# change, and once that sync succeeds it records a hash of them in
# status.syncedResourceVersion. This annotates every ExternalSecret in the
# namespace that refreshes with a value unique to the call, then waits until
# each one carries that value, records a new hash and is Ready. An
# ExternalSecret with a refresh interval of 0 or refreshPolicy CreatedOnce never
# syncs again once it has synced, so it is left out; at least one must remain.
#
# Usage: resync-velero-external-secrets.sh <value-unique-to-this-call> [namespace]
# RESYNC_ATTEMPTS (default 60) and RESYNC_INTERVAL (seconds, default 10) bound
# the wait.
set -euo pipefail

token="${1:?usage: resync-velero-external-secrets.sh <value-unique-to-this-call> [namespace]}"
namespace="${2:-velero}"
attempts="${RESYNC_ATTEMPTS:-60}"
interval="${RESYNC_INTERVAL:-10}"

list() {
  kubectl -n "$namespace" get externalsecrets.external-secrets.io -o json
}

# Name -> synced hash before the call, for every ExternalSecret that refreshes.
if ! before=$(list | jq -ce '
  [.items[] |
    select((.spec.refreshPolicy // "Periodic") != "CreatedOnce") |
    select((.spec.refreshInterval // "1h") | test("^[0.]+[a-z]*$") | not) |
    {key: .metadata.name, value: (.status.syncedResourceVersion // "")}] |
  select(length > 0) | from_entries'); then
  echo "::error::No ExternalSecret in $namespace refreshes from its store." >&2
  exit 1
fi

while IFS= read -r name; do
  if ! kubectl -n "$namespace" annotate externalsecrets.external-secrets.io "$name" \
    "force-sync=$token" --overwrite >/dev/null; then
    echo "::error::Could not ask External Secrets to resync $namespace/$name." >&2
    exit 1
  fi
done < <(jq -r 'keys[]' <<<"$before")

for ((i = 1; i <= attempts; i++)); do
  if list | jq -e --argjson before "$before" --arg token "$token" '
    ([.items[] | {key: .metadata.name, value: .}] | from_entries) as $now |
    $before | to_entries | all(
      $now[.key] as $es |
      ($es != null) and
      (($es.metadata.annotations["force-sync"] // "") == $token) and
      (($es.status.syncedResourceVersion // "") != "") and
      (($es.status.syncedResourceVersion // "") != .value) and
      any($es.status.conditions[]?; .type == "Ready" and .status == "True")
    )' >/dev/null; then
    echo "RESYNCED namespace=$namespace externalsecrets=$(jq -r 'keys | join(",")' <<<"$before")"
    exit 0
  fi
  echo "  ...waiting for $namespace's ExternalSecrets to sync again (${i}/${attempts})"
  sleep "$interval"
done
echo "::error::Not every ExternalSecret in $namespace synced again and became Ready." >&2
exit 1
