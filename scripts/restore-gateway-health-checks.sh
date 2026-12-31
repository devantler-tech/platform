#!/usr/bin/env bash
# Keep provider responses, identifiers and credentials out of public workflow logs.
set +x
set -euo pipefail

fail() {
  printf '%s\n' "$1" >&2
  exit 1
}

if [[ "$#" != 1 || ( "$1" != inspect && "$1" != restore ) ]]; then
  printf 'Usage: %s inspect|restore\n' "${0##*/}" >&2
  exit 2
fi
readonly mode="$1"
readonly gateway_name=platform-gateway
readonly api='https://api.hetzner.cloud/v1'
readonly gateway_query="${api}/load_balancers?name=${gateway_name}&page=1&per_page=50"

for tool in curl jq; do
  command -v "${tool}" >/dev/null 2>&1 || fail "${tool} is required for gateway recovery."
done
[[ -n "${HCLOUD_TOKEN:-}" && "${HCLOUD_TOKEN}" != *[[:space:][:cntrl:]]* ]] ||
  fail 'A valid HCLOUD_TOKEN is required for gateway recovery.'

api_request() {
  local accepted_statuses="$1"
  shift
  local response status
  # Ignore curl's startup config, bypass proxies and redirects, and never retry writes.
  response="$(printf 'Authorization: Bearer %s\n' "${HCLOUD_TOKEN}" |
    curl --disable --silent --proto '=https' --noproxy '*' --connect-timeout 5 --max-time 10 \
      --max-filesize 524288 --header @- --write-out $'\n%{http_code}' "$@" 2>/dev/null)" || return 1
  status="${response##*$'\n'}"
  [[ "${status}" =~ ^(${accepted_statuses})$ ]] || return 1
  printf '%s\n' "${response%$'\n'*}"
}

read_gateway() {
  local response
  response="$(api_request 200 --url "${gateway_query}")" || return 1
  # The name-filtered list includes full service definitions. Require explicit
  # pagination and both listener identities before creating any update request.
  jq -ecs --arg name "${gateway_name}" '
    def positive_integer: type == "number" and . > 0 and . == floor and . <= 9007199254740991;
    def port: positive_integer and . <= 65535;
    def listener:
      .protocol == "tcp" and (.destination_port | port) and (.proxyprotocol | type == "boolean")
      and (.health_check |
        (.protocol == "tcp" or .protocol == "http" or .protocol == "https")
        and (.port | port) and (.interval | positive_integer)
        and (.timeout | positive_integer) and (.retries | positive_integer));

    select(length == 1) | .[0] | select(.error == null)
    | select(.meta.pagination |
        .page == 1 and .per_page == 50 and .previous_page == null
        and has("next_page") and .next_page == null
        and has("last_page") and (.last_page == 1 or .last_page == null)
        and has("total_entries") and (.total_entries == 1 or .total_entries == null))
    | .load_balancers | select(type == "array" and length == 1) | .[0]
    | select(.name == $name and (.id | positive_integer))
    | select(.services | type == "array" and ([.[].listen_port] | sort == [80, 443]) and all(.[]; listener))
    | {id, services: (.services | sort_by(.listen_port) | map({
        listen_port, protocol, destination_port, proxyprotocol,
        health_check: (.health_check | {protocol, port, interval, timeout, retries})
      }))}
  ' <<<"${response}" 2>/dev/null
}

action_state() {
  local response="$1" gateway_id="$2" expected_id="${3:-}"
  jq -ers --argjson gateway_id "${gateway_id}" --arg id "${expected_id}" '
    select(length == 1) | .[0] | select(.error == null) | .action
    | select(.command == "update_service"
        and (.id | type == "number" and . > 0 and . == floor and . <= 9007199254740991)
        and ($id == "" or (.id | tostring) == $id)
        and (.resources | type == "array" and length == 1
          and .[0].type == "load_balancer" and .[0].id == $gateway_id)
        and (.status == "running" or .status == "success") and .error == null)
    | [.id, .status] | @tsv
  ' <<<"${response}" 2>/dev/null
}

restore_listener() {
  local gateway_id="$1" port="$2" request="$3"
  local response action action_id status
  if ! response="$(api_request '200|201' --url "${api}/load_balancers/${gateway_id}/actions/update_service" \
    --request POST --header 'Content-Type: application/json' --data-binary "${request}")" ||
    ! action="$(action_state "${response}" "${gateway_id}")"; then
    fail "Could not confirm the provider accepted the update for listener ${port}. Inspect before retrying."
  fi
  read -r action_id status <<<"${action}"

  local deadline="$((SECONDS + 30))"
  while [[ "${status}" == running && "${SECONDS}" -lt "${deadline}" ]]; do
    sleep 2
    if ! response="$(api_request 200 --url "${api}/load_balancers/actions/${action_id}")" ||
      ! action="$(action_state "${response}" "${gateway_id}" "${action_id}")"; then
      fail "Could not verify the provider update for listener ${port}. Inspect before retrying."
    fi
    read -r action_id status <<<"${action}"
  done
  [[ "${status}" == success ]] || fail "The provider update for listener ${port} is still pending. Inspect before retrying."
}

print_protocols() {
  jq -r '.services[] | "Listener \(.listen_port) health check protocol is \(.health_check.protocol)."' <<<"$1" 2>/dev/null
}

before="$(read_gateway)" || fail 'Could not verify the gateway and both listener configurations.'
if [[ "${mode}" == inspect ]]; then
  print_protocols "${before}"
  exit 0
fi

gateway_id="$(jq -er '.id' <<<"${before}" 2>/dev/null)" || fail 'Could not prepare the gateway update.'
# Only change the health-check protocol. The TCP check carries forward the
# common health-check settings and the request omits HTTP-only options.
requests="$(jq -c '.services[] | select(.health_check.protocol != "tcp") |
  {listen_port, health_check: (.health_check | .protocol = "tcp")}' <<<"${before}" 2>/dev/null)" ||
  fail 'Could not prepare the gateway updates.'
if [[ -n "${requests}" ]]; then
  while IFS= read -r request; do
    port="$(jq -er '.listen_port' <<<"${request}" 2>/dev/null)" || fail 'Could not prepare a listener update.'
    restore_listener "${gateway_id}" "${port}" "${request}"
  done <<<"${requests}"
fi

after="$(read_gateway)" || fail 'Could not verify the gateway after recovery. Inspect before retrying.'
jq -en --argjson before "${before}" --argjson after "${after}" '
  ($after | all(.services[]; .health_check.protocol == "tcp")) and
  (($before | del(.services[].health_check.protocol)) == ($after | del(.services[].health_check.protocol)))
' >/dev/null 2>&1 || fail 'Could not verify both TCP checks with the original listener settings. Inspect before retrying.'
print_protocols "${after}"
