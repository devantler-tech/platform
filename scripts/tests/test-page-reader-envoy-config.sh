#!/usr/bin/env bash
# Prove that the agents' page reader reads public pages and nothing else.
#
# The shipped configuration runs in its own pinned Envoy, on a Docker network that has no way out.
# On that network 203.0.113.0/24 plays the internet: a stand-in website answers there with a
# certificate this test makes. The names of the website are the only thing the test adds.
set -euo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
reader_dir="${root}/k8s/providers/hetzner/infrastructure/agents/page-reader"
# Under TMPDIR when set, so a Docker VM that shares only the home folder can mount it.
work="$(mktemp -d "${TMPDIR:-/tmp}/page-reader-envoy.XXXXXX")"
network="page-reader-test-$$"
completed=0
# Remove everything the test made, and fail any exit that did not reach the final PASS.
cleanup() {
  [[ -z "${reader:-}" ]] || docker rm -f "${reader}" >/dev/null 2>&1 || true
  [[ -z "${website:-}" ]] || docker rm -f "${website}" >/dev/null 2>&1 || true
  docker network rm "${network}" >/dev/null 2>&1 || true
  rm -rf "${work}"
  if [[ "${completed}" != 1 ]]; then
    printf 'FAIL: page reader: aborted before completion\n' >&2
    exit 1
  fi
}
trap cleanup EXIT
# Print one failure reason and stop.
fail() {
  printf 'FAIL: page reader: %s\n' "$1" >&2
  exit 1
}
for tool in docker jq openssl yq; do
  command -v "${tool}" >/dev/null || fail "${tool} is required"
done

deployment="${reader_dir}/deployment.yaml"
envoy_image="$(yq '.spec.template.spec.containers[0].image' "${deployment}")"
[[ "${envoy_image}" == docker.io/envoyproxy/envoy:*@sha256:* ]] || fail "unexpected envoy image: ${envoy_image}"
curl_image="$(yq '.spec.template.spec.initContainers[0].image' "${reader_dir}/../model-proxy/deployment.yaml")"
[[ "${curl_image}" == *curl*@sha256:* ]] || fail "unexpected curl image: ${curl_image}"

# The page reader has nothing to lose: no secret, no token and no second container.
yq -o=json '.spec.template.spec' "${deployment}" | jq -e '
  .automountServiceAccountToken == false and (.containers | length) == 1 and (has("initContainers") | not)
  and (.containers[0] | (has("env") or has("envFrom")) | not)
  and [.volumes[] | keys[] | select(. != "name")] == ["configMap"]
' >/dev/null || fail 'the pod holds more than its configuration'

# Envoy and the network policy refuse the same addresses.
yq '.data["envoy.yaml"]' "${reader_dir}/config-map.yaml" >"${work}/shipped.yaml"
in_envoy="$(yq -o=json '.' "${work}/shipped.yaml" | jq -c '[.. | objects | .not_rule? // empty |
  .matcher.typed_config.upstream_ip | "\(.address_prefix)/\(.prefix_len)"] | sort')"
in_policy="$(yq -o=json '.spec.egress' "${reader_dir}/cilium-network-policy.yaml" |
  jq -c '[.[].toCIDRSet[]? | select(.cidr == "0.0.0.0/0") | .except[]] | sort')"
[[ "${in_envoy}" == "${in_policy}" && "$(jq length <<<"${in_envoy}")" -ge 10 ]] ||
  fail "Envoy and the network policy refuse different addresses: ${in_envoy} and ${in_policy}"
yq -o=json '.spec' "${reader_dir}/cilium-network-policy.yaml" | jq -e '
  [.egress[] | keys[] | select(startswith("to") and . != "toPorts")] == ["toCIDRSet", "toEndpoints"]
  and [.egress[0].toPorts[].ports[].port] == ["443"]
  and [.ingress[].fromEndpoints[].matchLabels] ==
    [{"k8s:io.kubernetes.pod.namespace": "ate-system", "app": "atenet-egress"}]
' >/dev/null || fail 'the network policy opens another way in or out'

# A certificate for the stand-in website, and its pages.
openssl req -x509 -newkey rsa:2048 -nodes -days 2 -subj '/CN=site.example' \
  -addext 'subjectAltName=DNS:site.example,DNS:private-user-images.githubusercontent.com' -keyout "${work}/site.key" -out "${work}/site.crt" 2>/dev/null
mkdir -p "${work}/reader" "${work}/site"
# A picture that is larger than the reader returns.
head -c 3200000 /dev/zero >"${work}/site/large"
cp "${work}/site.crt" "${work}/site.key" "${work}/site/"
cp "${work}/site.crt" "${work}/reader/"
CA=/etc/page-reader/site.crt yq '(.. | select(has("trusted_ca")).trusted_ca.filename) = strenv(CA)' \
  "${work}/shipped.yaml" >"${work}/reader/envoy.yaml"
cat >"${work}/site/envoy.yaml" <<'YAML'
static_resources:
  listeners:
    - address: {socket_address: {address: 0.0.0.0, port_value: 443}}
      filter_chains:
        - transport_socket:
            name: tls
            typed_config:
              "@type": type.googleapis.com/envoy.extensions.transport_sockets.tls.v3.DownstreamTlsContext
              common_tls_context:
                tls_certificates:
                  - {certificate_chain: {filename: /site/site.crt}, private_key: {filename: /site/site.key}}
          filters:
            - name: http
              typed_config:
                "@type": type.googleapis.com/envoy.extensions.filters.network.http_connection_manager.v3.HttpConnectionManager
                stat_prefix: site
                http_filters:
                  - name: router
                    typed_config: {"@type": type.googleapis.com/envoy.extensions.filters.http.router.v3.Router}
                route_config:
                  max_direct_response_body_size_bytes: 4194304
                  virtual_hosts:
                    - name: site
                      domains: ["*"]
                      routes:
                        - match: {path: /page}
                          direct_response:
                            status: 200
                            # Says what arrived, so the test sees what the reader passes on.
                            body_format:
                              text_format_source: {inline_string: "a page|run=%REQ(X-RUN)%|token=%REQ(AUTHORIZATION)%|cookie=%REQ(COOKIE)%"}
                              content_type: text/html
                        - match: {path: /picture}
                          direct_response:
                            status: 200
                            body_format: {text_format_source: {inline_string: "not text"}, content_type: image/png}
                        - match: {path: /1/2-ab.png}
                          direct_response:
                            status: 200
                            body_format: {text_format_source: {inline_string: "a picture"}, content_type: image/png}
                        - match: {path: /1/2-ab.svg}
                          direct_response:
                            status: 200
                            body_format: {text_format_source: {inline_string: "a drawing"}, content_type: image/svg+xml}
                        - match: {path: /1/2-large.png}
                          direct_response: {status: 200, body: {filename: /site/large}}
                          response_headers_to_add: [{header: {key: content-type, value: image/png}, append_action: OVERWRITE_IF_EXISTS_OR_ADD}]
                        - match: {path: /old/page}
                          direct_response: {status: 302}
                          response_headers_to_add: [{header: {key: location, value: ../page}, append_action: OVERWRITE_IF_EXISTS_OR_ADD}]
                        - match: {path: /away}
                          redirect: {host_redirect: inside.example, path_redirect: /page}
                        - match: {prefix: /}
                          direct_response: {status: 404, body: {inline_string: "no such page"}}
YAML
chmod -R a+rX "${work}"

# shellcheck source=/dev/null
source "${root}/scripts/tests/lib/pinned-download.shlib"
docker_download pull --quiet "${envoy_image}" >/dev/null || fail "${envoy_image} was not downloaded"
docker_download pull --quiet "${curl_image}" >/dev/null || fail "${curl_image} was not downloaded"
docker network create --internal --subnet 203.0.113.0/24 "${network}" >/dev/null
website="$(docker run --pull=never -d --network "${network}" --ip 203.0.113.10 --read-only --cap-drop ALL \
  --sysctl net.ipv4.ip_unprivileged_port_start=0 --security-opt no-new-privileges \
  --mount "type=bind,src=${work}/site,dst=/site,readonly" "${envoy_image}" --config-path /site/envoy.yaml --log-level warn)"
# inside.example is a public name that leads to an internal address. other.example leads to the
# website, but the website's certificate is not for that name.
reader="$(docker run --pull=never -d --network "${network}" --ip 203.0.113.20 --read-only --cap-drop ALL --security-opt no-new-privileges \
  --add-host site.example:203.0.113.10 --add-host other.example:203.0.113.10 --add-host inside.example:10.96.0.1 \
  --add-host metadata.example:169.254.169.254 --add-host own.example:127.0.0.1 \
  --add-host private-user-images.githubusercontent.com:203.0.113.10 \
  --mount "type=bind,src=${work}/reader,dst=/etc/page-reader,readonly" \
  "${envoy_image}" --config-path /etc/page-reader/envoy.yaml --log-level warn)"

run=agentic-engineer/test-1
# ask <path> [curl arguments]: the status, the address of a redirect and the page.
ask() {
  local path="$1"
  shift
  docker run --pull=never --rm --network "${network}" --read-only --cap-drop ALL --entrypoint curl "${curl_image}" \
    -s -m 20 --path-as-is -w '\n%{http_code} %{redirect_url}' -H "X-Run: ${run}" "$@" \
    "http://203.0.113.20:8080${path}" 2>/dev/null || true
}
# expect <status> <path> [curl arguments]: fails unless the page reader answers with that status.
expect() {
  local status="$1" answer
  shift
  answer="$(ask "$@")"
  [[ "$(tail -n 1 <<<"${answer}")" == "${status} "* ]] || {
    docker logs "${reader}" 2>&1 | tail -n 5 >&2
    fail "$1 got '$(tail -n 1 <<<"${answer}")', not ${status}"
  }
}
for _ in {1..20}; do
  answer="$(ask /site.example/page)"
  [[ "${answer}" == 'a page'* ]] && break
  sleep 1
done
[[ "${answer}" == $'a page|run=-|token=-|cookie=-\n200 '* ]] || {
  docker logs "${reader}" 2>&1 | tail -n 20 >&2
  fail "a public page did not arrive as expected: ${answer}"
}
answer="$(ask /site.example/page -H 'Authorization: Bearer x' -H 'Cookie: a=b')"
[[ "${answer}" == 'a page|run=-|token=-|cookie=-'* ]] || fail "a header of the caller was passed on: ${answer}"
expect 404 /site.example/nothing
expect 415 /site.example/picture
# A redirect comes back through the page reader, where the next address is checked as well.
[[ "$(ask /site.example/away | tail -n 1)" == '30'?' http://203.0.113.20:8080/inside.example/page' ]] ||
  fail 'a redirect leads around the page reader'
[[ "$(ask /site.example/old/page -L)" == 'a page|'*$'\n200 ' ]] ||
  fail 'a redirect to a page nearby is lost'
printf 'page reader reads a public page: OK\n'

# Public names that lead inside, a certificate for another name, and addresses that are not public names.
expect 403 /inside.example/page
expect 403 /metadata.example/latest/meta-data
expect 403 /own.example/page
expect 503 /other.example/page
for path in /127.0.0.1/ /localhost/ /169.254.169.254/ /2130706433/ /kubernetes.default.svc/ \
  /kubernetes.default.svc.cluster.local/ /site.example:8443/page /user@site.example/page /site.example/../inside.example/page; do
  expect 403 "${path}"
done
expect 405 /site.example/page -X POST
expect 405 /site.example/page -X GET --data-raw text
run=x expect 400 /site.example/page
expect 414 "/site.example/$(printf 'a%.0s' {1..200})"
printf 'page reader refuses everything else: OK\n'

# A picture from a GitHub comment comes with a long signed address. Nothing else gets that room.
pictures=/private-user-images.githubusercontent.com/1
signature="jwt=head.$(printf 'secret%.0s' {1..100}).tail"
[[ "$(ask "${pictures}/2-ab.png?${signature}")" == $'a picture\n200 ' ]] || fail 'a picture from a comment is lost'
expect 415 "${pictures}/2-ab.svg?${signature}"
expect 500 "${pictures}/2-large.png?${signature}"
expect 415 "${pictures}/2-ab.png"
expect 414 "${pictures}/2-ab.png?${signature}&more=text"
expect 414 "${pictures}/2-ab.png?${signature}$(printf 'a%.0s' {1..1500})"
expect 414 "/site.example/1/2-ab.png?${signature}"
# The signature opens the picture, so the log leaves it out. Envoy writes its log every ten seconds.
for _ in {1..20}; do
  docker logs "${reader}" >"${work}/log" 2>&1
  [[ "$(grep -Fc "${pictures}/2-ab.png?(left out)" "${work}/log")" -ge 3 ]] && break
  sleep 1
done
[[ "$(grep -Fc "${pictures}/2-ab.png?(left out)" "${work}/log")" -ge 3 ]] || fail 'a picture is missing in the log'
! grep -Fq secretsecret "${work}/log" || fail 'the log holds the signature of a picture'
printf 'page reader reads a picture from a comment: OK\n'

# Envoy goes on when a script fails, so a script that never leaves its note has to read nothing.
docker rm -f "${reader}" >/dev/null
sed 's/metadata:set(note, "host", host)/error("broken")/' "${work}/reader/envoy.yaml" >"${work}/reader/broken.yaml"
grep -Fq 'error("broken")' "${work}/reader/broken.yaml" || fail 'the broken script was not made'
chmod a+r "${work}/reader/broken.yaml"
reader="$(docker run --pull=never -d --network "${network}" --ip 203.0.113.20 --read-only --cap-drop ALL --security-opt no-new-privileges \
  --add-host site.example:203.0.113.10 --mount "type=bind,src=${work}/reader,dst=/etc/page-reader,readonly" \
  "${envoy_image}" --config-path /etc/page-reader/broken.yaml --log-level critical)"
for _ in {1..20}; do
  answer="$(ask /site.example/page | tail -n 1)"
  [[ "${answer}" == '000 '* || -z "${answer}" ]] || break
  sleep 1
done
[[ "${answer}" == '403 '* ]] || fail "a broken script let a request through: ${answer}"
# Sixty questions a minute are allowed, and the next ones are not.
docker run --pull=never --rm --network "${network}" --read-only --cap-drop ALL --entrypoint sh "${curl_image}" -c '
  i=0; while [ "$i" -lt 70 ]; do
    curl -s -o /dev/null -w "%{http_code}\n" -H "X-Run: agentic-engineer/test-1" http://203.0.113.20:8080/site.example/page
    i=$((i + 1))
  done' >"${work}/many"
grep -qx 429 "${work}/many" || fail 'nothing limits how many pages are read'
printf 'page reader stays within its limits: OK\n'

completed=1
printf 'page reader: PASS\n'
