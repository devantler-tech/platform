#!/usr/bin/env bash
set -euo pipefail

repo_root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
script="${repo_root}/scripts/restore-gateway-health-checks.sh"
tmp_dir="$(mktemp -d)"
trap 'rm -rf "${tmp_dir}"' EXIT

mkdir "${tmp_dir}/bin"
cat >"${tmp_dir}/bin/curl" <<'EOF'
#!/usr/bin/env bash
set -euo pipefail

readonly api='https://api.hetzner.cloud/v1'
readonly gateway_id=7966821
readonly private_body='provider-only message for 192.0.2.23 and 7966821'

# Refuse unexpected methods, origins, credential handling and any option that
# could add redirects, retries, or a request without a timeout.
expected_options="--disable --silent --proto =https --noproxy * --connect-timeout 5 --max-time 10 --max-filesize 524288 --header @- --write-out "
expected_options+=$'\n%{http_code}'
[[ "$#" -ge 18 && "${*:1:16}" == "${expected_options}" && "${17}" == --url ]]
read -r header
[[ "${header}" == 'Authorization: Bearer disposable-gateway-test-token' ]]
if read -r extra; then
  exit 91
fi
url="${18}"
shift 18

list_gateway() {
  jq -c '{load_balancers: [.], meta: {pagination: {
    page: 1, per_page: 50, last_page: 1, total_entries: 1, next_page: null
  }}}' "${FAKE_DIR}/gateway.json"
}

apply_update() {
  local port="$1"
  jq --argjson port "${port}" '
    (.services[] | select(.listen_port == $port) | .health_check) |=
      (.protocol = "tcp" | del(.http))
  ' "${FAKE_DIR}/gateway.json" >"${FAKE_DIR}/updated.json"
  mv "${FAKE_DIR}/updated.json" "${FAKE_DIR}/gateway.json"
}

action_response() {
  local response_code="$1" action_id="$2" status="$3"
  jq -cn --argjson action_id "${action_id}" --argjson gateway_id "${gateway_id}" --arg status "${status}" \
    --arg private_body "${private_body}" '{action: {
    id: $action_id, command: "update_service", status: $status,
    resources: [{id: $gateway_id, type: "load_balancer"}],
    error: (if $status == "error" then {message: $private_body} else null end)
  }}'
  printf '%s' "${response_code}"
}

case "${url}" in
  "${api}/load_balancers?name=platform-gateway&page=1&per_page=50")
    [[ "$#" == 0 ]]
    printf 'list\n' >>"${FAKE_DIR}/calls"
    if [[ -f "${FAKE_DIR}/response.json" ]]; then
      cat "${FAKE_DIR}/response.json"
    else
      list_gateway
    fi
    printf '%s' "${FAKE_LIST_STATUS:-200}"
    ;;
  "${api}/load_balancers/${gateway_id}/actions/update_service")
    [[ "$#" == 6 && "$1 $2 $3 $4 $5" == '--request POST --header Content-Type: application/json --data-binary' ]]
    port="$(jq -er '.listen_port | select(. == 80 or . == 443)' <<<"$6")"
    printf 'update %s\n' "${port}" >>"${FAKE_DIR}/calls"
    [[ ! -f "${FAKE_DIR}/pending" ]]
    # The update carries every common check setting with the original value.
    # No forwarding service setting or HTTP check setting belongs in it.
    jq -e --argjson request "$6" '
      .services[] | select(.listen_port == $request.listen_port) |
      .health_check.protocol != "tcp" and $request == {
        listen_port, health_check: (.health_check | {port, interval, timeout, retries, protocol: "tcp"})
      }
    ' "${FAKE_DIR}/gateway.json" >/dev/null
    if [[ "${port}" == 443 && -e "${FAKE_DIR}/reject-443" ]]; then
      printf '%s\n' "${private_body}" >&2
      printf '{"error":{"message":"%s"}}\n503' "${private_body}"
    elif [[ "${port}" == 80 && -e "${FAKE_DIR}/async-80" ]]; then
      touch "${FAKE_DIR}/pending"
      action_response 201 805555 running
    else
      if [[ "${port}" != 443 || ! -e "${FAKE_DIR}/ignore-443" ]]; then
        apply_update "${port}"
      fi
      if [[ "${port}" == 443 && -e "${FAKE_DIR}/changed-timeout" ]]; then
        jq '(.services[] | select(.listen_port == 443) | .health_check.timeout) += 1' \
          "${FAKE_DIR}/gateway.json" >"${FAKE_DIR}/updated.json"
        mv "${FAKE_DIR}/updated.json" "${FAKE_DIR}/gateway.json"
      fi
      action_response "${FAKE_POST_STATUS:-201}" "${port}5555" success
    fi
    ;;
  "${api}/load_balancers/actions/805555")
    [[ "$#" == 0 && -f "${FAKE_DIR}/pending" ]]
    printf 'action 80\n' >>"${FAKE_DIR}/calls"
    if [[ -e "${FAKE_DIR}/reject-action" ]]; then
      action_response 200 805555 error
    else
      apply_update 80
      rm "${FAKE_DIR}/pending"
      action_response 200 805555 success
    fi
    ;;
  *) exit 92 ;;
esac
EOF
chmod +x "${tmp_dir}/bin/curl"

fixture() {
  export FAKE_DIR="${tmp_dir}/$1"
  mkdir "${FAKE_DIR}"
  : >"${FAKE_DIR}/calls"
  cat >"${FAKE_DIR}/gateway.json" <<'EOF'
{
  "id": 7966821,
  "name": "platform-gateway",
  "public_net": {"ipv4": {"ip": "192.0.2.23"}},
  "services": [
    {"listen_port": 443, "destination_port": 31443, "protocol": "tcp", "proxyprotocol": true,
     "health_check": {"protocol": "https", "port": 32443, "interval": 25, "timeout": 9,
                      "retries": 4, "http": {"domain": "provider-only.example", "path": "/ready"}}},
    {"listen_port": 80, "destination_port": 31080, "protocol": "tcp", "proxyprotocol": false,
     "health_check": {"protocol": "http", "port": 32080, "interval": 19, "timeout": 7,
                      "retries": 3, "http": {"path": "/ready"}}}
  ]
}
EOF
}

mutate_gateway() {
  jq "$1" "${FAKE_DIR}/gateway.json" >"${FAKE_DIR}/changed.json"
  mv "${FAKE_DIR}/changed.json" "${FAKE_DIR}/gateway.json"
}

run() {
  PATH="${tmp_dir}/bin:${PATH}" HCLOUD_TOKEN=disposable-gateway-test-token \
    bash "${script}" "$@" >"${FAKE_DIR}/stdout" 2>"${FAKE_DIR}/stderr"
}

fail() {
  printf 'FAIL %s: %s\n' "${FAKE_DIR##*/}" "$1" >&2
  exit 1
}

expect_success() {
  run "$1" || fail 'gateway operation failed'
  [[ "$(<"${FAKE_DIR}/stdout")" == "$2" ]] || fail 'unexpected protocol output'
  [[ ! -s "${FAKE_DIR}/stderr" ]] || fail 'unexpected error output'
}

expect_failure() {
  if run "$1"; then
    fail 'gateway operation unexpectedly passed'
  fi
  [[ ! -s "${FAKE_DIR}/stdout" ]] || fail 'failure emitted unexpected output'
  [[ "$(<"${FAKE_DIR}/stderr")" == "$2" ]] || fail 'failure emitted an unexpected diagnostic'
}

expect_calls() {
  [[ "$(<"${FAKE_DIR}/calls")" == "$1" ]] || fail 'unexpected sequence of provider calls'
}

readonly all_tcp=$'Listener 80 health check protocol is tcp.\nListener 443 health check protocol is tcp.'
readonly unverified='Could not verify the gateway and both listener configurations.'

fixture inspect
expect_success inspect $'Listener 80 health check protocol is http.\nListener 443 health check protocol is https.'
expect_calls list

fixture unknown-page-totals
printf '{"load_balancers":[%s],"meta":{"pagination":{"page":1,"per_page":50,"last_page":null,"total_entries":null,"next_page":null}}}\n' \
  "$(<"${FAKE_DIR}/gateway.json")" >"${FAKE_DIR}/response.json"
expect_success inspect $'Listener 80 health check protocol is http.\nListener 443 health check protocol is https.'
expect_calls list

fixture already-restored
mutate_gateway '.services[].health_check |= (.protocol = "tcp" | del(.http))'
expect_success restore "${all_tcp}"
expect_calls $'list\nlist'

fixture incomplete-pagination
printf '{"load_balancers":[%s],"meta":{"pagination":{"page":1,"per_page":50,"last_page":1,"total_entries":1}}}\n' \
  "$(<"${FAKE_DIR}/gateway.json")" >"${FAKE_DIR}/response.json"
expect_failure restore "${unverified}"
expect_calls list

fixture another-page
printf '{"load_balancers":[%s],"meta":{"pagination":{"page":1,"per_page":50,"last_page":2,"total_entries":51,"next_page":2}}}\n' \
  "$(<"${FAKE_DIR}/gateway.json")" >"${FAKE_DIR}/response.json"
expect_failure restore "${unverified}"
expect_calls list

fixture ambiguous-target
jq -c '{load_balancers: [., .], meta: {pagination: {
  page: 1, per_page: 50, last_page: null, total_entries: null, next_page: null
}}}' "${FAKE_DIR}/gateway.json" >"${FAKE_DIR}/response.json"
expect_failure restore "${unverified}"
expect_calls list

fixture truncated-json
printf '{"public_net":{"ip":"192.0.2.23"}\n' >"${FAKE_DIR}/response.json"
expect_failure inspect "${unverified}"
expect_calls list

fixture redirected-list
FAKE_LIST_STATUS=302 expect_failure restore "${unverified}"
expect_calls list

for invalid in wrong-name missing-listener duplicate-listener wrong-service-protocol missing-check-setting unknown-check-protocol; do
  fixture "${invalid}"
  case "${invalid}" in
    wrong-name) mutate_gateway '.name = "platform-gateway-other"' ;;
    missing-listener) mutate_gateway '.services |= .[1:]' ;;
    duplicate-listener) mutate_gateway '.services[0].listen_port = 80' ;;
    wrong-service-protocol) mutate_gateway '.services[0].protocol = "https"' ;;
    missing-check-setting) mutate_gateway 'del(.services[0].health_check.port)' ;;
    unknown-check-protocol) mutate_gateway '.services[0].health_check.protocol = "provider-only message"' ;;
  esac
  expect_failure restore "${unverified}"
  expect_calls list
done

fixture restore-both
touch "${FAKE_DIR}/async-80"
expect_success restore "${all_tcp}"
expect_calls $'list\nupdate 80\naction 80\nupdate 443\nlist'

fixture partial-restore
touch "${FAKE_DIR}/reject-443"
expect_failure restore 'Could not confirm the provider accepted the update for listener 443. Inspect before retrying.'
expect_calls $'list\nupdate 80\nupdate 443'
rm "${FAKE_DIR}/reject-443"
expect_success inspect $'Listener 80 health check protocol is tcp.\nListener 443 health check protocol is https.'
FAKE_POST_STATUS=200 expect_success restore "${all_tcp}"
expect_calls $'list\nupdate 80\nupdate 443\nlist\nlist\nupdate 443\nlist'

fixture failed-action
touch "${FAKE_DIR}/async-80" "${FAKE_DIR}/reject-action"
expect_failure restore 'Could not verify the provider update for listener 80. Inspect before retrying.'
expect_calls $'list\nupdate 80\naction 80'

fixture failed-final-verification
touch "${FAKE_DIR}/ignore-443"
expect_failure restore 'Could not verify both TCP checks with the original listener settings. Inspect before retrying.'
expect_calls $'list\nupdate 80\nupdate 443\nlist'

fixture changed-final-settings
touch "${FAKE_DIR}/changed-timeout"
expect_failure restore 'Could not verify both TCP checks with the original listener settings. Inspect before retrying.'
expect_calls $'list\nupdate 80\nupdate 443\nlist'

printf 'PASS: gateway inspection, recovery, verification and safe retry\n'
