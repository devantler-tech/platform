#!/usr/bin/env bash
# Lists the Hetzner server types that could replace the control planes' or the workers' type at a
# lower price today.
#
# Usage: find-cheaper-control-plane-types.sh <server-types.json> <ksail-config> [workers]
#
# The JSON is the answer of GET /v1/server_types. A type qualifies when it is x86, has at least the
# cores, memory and disk these servers need, can be ordered now in a configured location, and
# costs less there than the current type costs in the location they run in. The current
# type itself and types Hetzner is phasing out are left out.
#
# Prints one line per type and location, cheapest first: "<type> <location> <price> <current price>".
# Prints nothing when there is none. Exit 2 means the input could not be read, never "none".
set -euo pipefail

readonly types_file="${1:?server types JSON is required}"
readonly config="${2:?KSail configuration is required}"

case "${3:-control-planes}" in
  # What the control planes need (platform#7896), and the smallest disk among the 16 GB types in use.
  control-planes) key=controlPlaneServerType min_cores=8 min_memory=16 min_disk=160 ;;
  # What the workers need to carry the platform and a full copy of its volumes (platform#5582).
  workers) key=workerServerType min_cores=16 min_memory=32 min_disk=320 ;;
  *) echo "Unknown servers: $3" >&2 && exit 2 ;;
esac
readonly key min_cores min_memory min_disk

unreadable() {
  printf 'CHEAPER-TYPES=UNKNOWN %s\n' "$1" >&2
  exit 2
}

current=$(FIELD="$key" yq -er '.spec.provider.hetzner[strenv(FIELD)]' "$config") ||
  unreadable 'no type for these servers in the KSail configuration'
home=$(yq -er '.spec.provider.hetzner.location' "$config") ||
  unreadable 'no location in the KSail configuration'
locations=$(yq -er -o=json -I=0 \
  '[.spec.provider.hetzner.location] + .spec.provider.hetzner.fallbackLocations' "$config") ||
  unreadable 'no locations in the KSail configuration'

jq -er --arg current "$current" --arg home "$home" --argjson wanted "$locations" \
  --argjson cores "$min_cores" --argjson memory "$min_memory" --argjson disk "$min_disk" '
  def price($type; $location):
    [$type.prices[] | select(.location == $location) | .price_monthly.net | tonumber]
    | first
    | if . != null and . <= 0 then error("a price is not above zero") else . end;

  if (.server_types | type) != "array" or (.meta.pagination | has("next_page") | not)
    or .meta.pagination.next_page != null
  then error("the list of server types is missing or incomplete") else . end
  | if any(.server_types[]; (.cores | type) != "number" or (.memory | type) != "number"
      or (.disk | type) != "number" or (.architecture | type) != "string")
    then error("a server type has no size") else . end
  | .server_types as $all
  | ([$all[] | select(.name == $current)] | first
     // error("the current server type is not listed")) as $now
  | (price($now; $home)
     // error("the current server type has no price")) as $paid
  | if any($now.locations[]; .name == $home) then .
    else error("the current server type is not listed where the servers run") end
  | [ $all[]
      | select(.name != $current)
      | select(.architecture == "x86" and .cores >= $cores and .memory >= $memory and .disk >= $disk)
      | . as $type
      | .locations[]
      | select(.name as $name | $wanted | index($name))
      | if (.available | type) != "boolean" then error("availability is missing") else . end
      | select(.available and .deprecation == null)
      | {type: $type.name, location: .name, price: price($type; .name)}
      | if .price == null then error("a price is missing") else . end
      | select(.price < $paid)
    ]
  | sort_by(.price, .type, .location)
  | map("\(.type) \(.location) \(.price * 100 | round / 100) \($paid * 100 | round / 100)")
  | "ok", .[]
' "$types_file" | sed 1d || unreadable 'the server types could not be read'
