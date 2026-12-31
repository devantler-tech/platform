#!/usr/bin/env bash
# Stops when the engine of a Longhorn volume is fixed to a server that is about to leave.
# Longhorn never lets such a server be emptied. Clear it with clear-engine-server.yaml.
#
# Usage: require-free-engines.sh <volumes.json> <leaving servers.json>, both kubectl lists.
# Exits 0 when no engine is in the way, and 1 when one is or the input cannot be read.
set -euo pipefail

fixed=$(jq -er --slurpfile leaving "$2" '
  if (.items | length) == 0 or ($leaving[0].items | length) == 0 then error("nothing to check") else . end
  | [$leaving[0].items[].metadata.name] as $names
  | [.items[] | select(.spec.engineNodeID as $server | $names | index($server))] | length' "$1") || {
  echo "::error::The volumes or the servers cannot be read."
  exit 1
}
if [[ "${fixed}" != 0 ]]; then
  echo "::error::${fixed} volumes have their engine fixed to a server that would leave. Clear them with clear-engine-server.yaml first."
  exit 1
fi
