#!/usr/bin/env bash
# Resync Velero's ExternalSecrets from OpenBao and wait until each one has
# synced since this call, so Velero's backup location uses the vault's current
# values. The rebuild runs it after restoring OpenBao (dr-rebuild.yaml).
#
# External Secrets syncs an ExternalSecret again when its labels or annotations
# change, and once that sync succeeds it records a hash of them in
# status.syncedResourceVersion. This annotates every ExternalSecret in the
# namespace that refreshes with a value unique to the call, then waits until
# each one carries that value, records a new hash and is Ready. Once it has
# synced, an ExternalSecret with refreshPolicy CreatedOnce never syncs again,
# and neither does a Periodic one (the default) whose refresh interval is zero
# or negative, so both are left out; at least one must remain. OnChange syncs
# on every change, whatever its interval. Of those left out, one that never
# synced is waited for until it has synced and is Ready, and one that synced
# and reads a store (not a generator) fails the call, since nothing would
# replace the value it read.
#
# The annotation is written under its own field manager. Flux takes over and
# removes fields written by a manager whose name starts with "kubectl", which
# would undo the request before External Secrets acts on it.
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

if ! all=$(list); then
  echo "::error::Could not list the ExternalSecrets in $namespace." >&2
  exit 1
fi
# Name -> synced hash before the call, for every ExternalSecret that refreshes.
# A Go duration is zero or less when it is negative or every number in it is 0.
if ! before=$(jq -ce '
  [.items[] |
    (.spec.refreshPolicy // "Periodic") as $policy |
    select($policy == "OnChange" or ($policy != "CreatedOnce" and
      ((.spec.refreshInterval // "1h") | test("^-|^0$|^([0.]+(ns|us|µs|ms|s|m|h))+$") | not))) |
    {key: .metadata.name, value: (.status.syncedResourceVersion // "")}] |
  select(length > 0) | from_entries' <<<"$all"); then
  echo "::error::No ExternalSecret in $namespace refreshes from its store." >&2
  exit 1
fi
# Every other ExternalSecret syncs at most once more. One that synced and reads
# a store (anything but a generator) keeps the value it read, which can be the
# fresh vault's, and no resync replaces it, so the call fails. One that never
# synced syncs now, from the restored vault: it is waited for until Ready.
if ! stale=$(jq -r --argjson before "$before" '
  .items[] | select(.metadata.name as $name | $before | has($name) | not) |
  select((.status.syncedResourceVersion // "") != "") |
  select(any((.spec.data // [])[], (.spec.dataFrom // [])[]; .sourceRef.generatorRef == null)) |
  .metadata.name' <<<"$all") ||
  ! pending=$(jq -ce --argjson before "$before" '
  [.items[] | select(.metadata.name as $name | $before | has($name) | not) |
    select((.status.syncedResourceVersion // "") == "") | .metadata.name]' <<<"$all"); then
  echo "::error::Could not read the ExternalSecrets in $namespace." >&2
  exit 1
fi
if [[ -n "$stale" ]]; then
  echo "::error::$(tr '\n' ' ' <<<"$stale")in $namespace read a store but never sync again, so they may keep the fresh vault's values." >&2
  exit 1
fi

while IFS= read -r name; do
  if ! kubectl -n "$namespace" annotate externalsecrets.external-secrets.io "$name" \
    "force-sync=$token" --overwrite --field-manager=dr-resync >/dev/null; then
    echo "::error::Could not ask External Secrets to resync $namespace/$name." >&2
    exit 1
  fi
done < <(jq -r 'keys[]' <<<"$before")

for ((i = 1; i <= attempts; i++)); do
  if list | jq -e --argjson before "$before" --argjson pending "$pending" --arg token "$token" '
    ([.items[] | {key: .metadata.name, value: .}] | from_entries) as $now |
    ($before | to_entries | all(
      $now[.key] as $es |
      ($es != null) and
      (($es.metadata.annotations["force-sync"] // "") == $token) and
      (($es.status.syncedResourceVersion // "") != "") and
      (($es.status.syncedResourceVersion // "") != .value) and
      any($es.status.conditions[]?; .type == "Ready" and .status == "True")
    )) and ($pending | all(
      $now[.] as $es |
      ($es != null) and (($es.status.syncedResourceVersion // "") != "") and any($es.status.conditions[]?; .type == "Ready" and .status == "True")
    ))' >/dev/null; then
    echo "RESYNCED namespace=$namespace externalsecrets=$(jq -r 'keys | join(",")' <<<"$before") synced-once=$(jq -r 'join(",")' <<<"$pending")"
    exit 0
  fi
  echo "  ...waiting for $namespace's ExternalSecrets to sync again (${i}/${attempts})"
  sleep "$interval"
done
echo "::error::Not every ExternalSecret in $namespace synced again and became Ready." >&2
exit 1
