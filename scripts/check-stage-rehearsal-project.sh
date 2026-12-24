#!/usr/bin/env bash
set +x
set -euo pipefail

: "${HCLOUD_TOKEN:?The protected Stage cloud credential is required}"

inventory() {
  local resource="$1" filter="${2:-}"
  printf 'Authorization: Bearer %s\n' "$HCLOUD_TOKEN" |
    curl --disable --fail --no-progress-meter --proto '=https' --proto-default https \
      --connect-timeout 5 --max-time 12 --retry 2 --retry-max-time 30 --header @- \
      "api.hetzner.cloud/v1/$resource?per_page=1$filter" |
    jq -er --arg resource "$resource" '
      select(.[$resource] | type == "array") | (.[$resource] | length > 0) | tostring
    '
}

# Provisioning starts from an empty Stage project. Reading all these endpoints
# avoids treating a project with an idle snapshot or unattached volume as empty.
for resource in servers networks volumes load_balancers primary_ips floating_ips firewalls placement_groups ssh_keys; do
  result=$(inventory "$resource") || {
    echo "Stage inventory is unavailable for $resource." >&2
    exit 1
  }
  if [[ $result != false ]]; then
    echo "Stage project has existing $resource." >&2
    exit 1
  fi
done
result=$(inventory images '&type=snapshot') || {
  echo 'Stage snapshot inventory is unavailable.' >&2
  exit 1
}
if [[ $result != false ]]; then
  echo 'Stage project has existing snapshots.' >&2
  exit 1
fi
echo 'Verified that the Stage project has no existing infrastructure.'
