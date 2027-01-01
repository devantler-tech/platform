#!/usr/bin/env bash
# Succeeds only when a Hetzner server type can be ordered in one location for no more than a given price.
#
# Usage: require-orderable-server-type.sh <server-types.json> <type> <location> <highest price>
#
# The JSON is the answer of GET /v1/server_types. The price is in EUR a month for one server, without
# VAT and without its IPv4 address. Hetzner says whether a type is in stock, not how many are left.
set -euo pipefail

readonly types_file="${1:?server types JSON is required}" type="${2:?a server type is required}"
readonly location="${3:?a location is required}" highest="${4:-}"

stop() {
  printf '::error::%s Nothing was changed.\n' "$1"
  exit 1
}

[[ "${highest}" =~ ^[0-9]+([.][0-9]{1,2})?$ ]] || stop 'Give the highest price for one server, for example 129.99.'

price=$(jq -er --arg type "${type}" --arg location "${location}" '
  [.server_types[] | select(.name == $type)] | if length == 1 then first else error("not listed once") end
  | if any(.locations[]; .name == $location and .available == true) then . else error("not in stock") end
  | [.prices[] | select(.location == $location) | .price_monthly.net | tonumber]
  | if length == 1 and first > 0 then first else error("no price") end' "${types_file}") ||
  stop "Hetzner does not offer ${type} in ${location} with a price now."

jq -en --argjson price "${price}" --argjson highest "${highest}" '$price <= $highest' >/dev/null ||
  stop "${type} costs EUR ${price} a month in ${location}, more than ${highest}."

printf '%s can be ordered in %s for EUR %s a month.\n' "${type}" "${location}" "${price}"
