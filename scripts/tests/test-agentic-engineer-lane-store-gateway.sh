#!/usr/bin/env bash
# Prove a run reaches its role store's WebDAV methods through Substrate's egress gateway.
#
# A run reaches its role store only through Substrate's egress gateway, agentgateway in AUTO mode.
# It decides whether a plaintext connection is HTTP from the connection's first bytes, and knows
# only nine standard methods there (crates/agentgateway/src/proxy/gateway.rs, `METHODS`). A
# PROPFIND, MKCOL, LOCK or UNLOCK that opens a connection is taken for opaque TCP and dropped, so the
# lane's first full run stopped at its first store request with an empty reply. After that first
# request the gateway parses every request on the connection as HTTP, whatever its method. So
# lane-state, which takes a run's lease and restores and saves its memory, opens the connection of
# each WebDAV method with an OPTIONS.
#
# This runs the gateway image Substrate deploys, with the AUTO bind Substrate configures for its
# plaintext egress, in front of the store's own pinned rclone, and proves:
# - a WebDAV method that opens a connection gets no reply at all, which is why lane-state sends an OPTIONS first;
# - opened the same way, PROPFIND, MKCOL, LOCK and UNLOCK reach the store through the gateway, with
#   their real statuses, headers and bodies, and a standard PUT that carries the lease's token lands;
# - lane-state itself saves a run's memory through the gateway and restores it in a later run.
set -euo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
dir="${root}/k8s/bases/infrastructure/lane-store"
# The gateway image Substrate's control-plane chart runs as atenet-egress. The chart, not this
# repository, chooses it, so the pin below is the one chart 1.1.0 deploys; moving the chart fails
# this test until the pin follows it.
gateway_image='cr.agentgateway.dev/agentgateway:v0.0.0-alpha.9dcde506@sha256:73f8032edd52b7c9776e032f3e6663a74806eaf4974a9a193d034c85ea05d1e9'
gateway_chart='1.1.0'
# An explicit template also makes BSD mktemp honor a Docker-visible TMPDIR.
work="$(mktemp -d "${TMPDIR:-/tmp}/lane-store-gateway.XXXXXX")"
network=''
containers=()
completed=0
# Remove the containers, their network and the work directory on exit, and fail any exit that did
# not reach the PASS.
cleanup() {
  local name
  for name in "${containers[@]}"; do
    docker rm -f "${name}" >/dev/null 2>&1 || true
  done
  if [[ -n "${network}" ]]; then
    docker network rm "${network}" >/dev/null 2>&1 || true
  fi
  rm -rf "${work}"
  if [[ "${completed}" != 1 ]]; then
    printf 'FAIL: agentic-engineer lane store gateway: aborted before completion\n' >&2
    exit 1
  fi
}
trap cleanup EXIT
# Print one failure reason and stop.
fail() {
  printf 'FAIL: agentic-engineer lane store gateway: %s\n' "$1" >&2
  exit 1
}
for tool in curl docker go yq; do
  command -v "${tool}" >/dev/null || fail "${tool} is required"
done

chart="$(yq '.spec.ref.tag' "${root}/k8s/bases/infrastructure/substrate/oci-repository-control-plane.yaml")"
[[ "${chart}" == "${gateway_chart}" ]] ||
  fail "Substrate's chart is ${chart}, not ${gateway_chart}: pin the gateway image that chart deploys as atenet-egress here"

# A run reaches its store through lane-state, which opens the connection of each WebDAV method it sends
# with an OPTIONS. This helper does the same with curl, so each method's own reply shows what passes.
grep -Fq 'opening, err := s.request(ctx, http.MethodOptions, "/", nil, nil)' \
  "${root}/scripts/kagent-harness/cmd/lane-state/store.go" ||
  fail 'lane-state no longer opens its WebDAV connections with an OPTIONS'
A='Authorization: Basic kagent-credential-injected'
dav() {
  m=$1 p=$2
  shift 2
  curl -sS -o /dev/null -X OPTIONS -H "$A" "$S/" --next -sS -D - -X "$m" -H "$A" "$@" "$S/$p"
}
lockinfo='<lockinfo xmlns="DAV:"><lockscope><exclusive/></lockscope><locktype><write/></locktype><owner>OWNER</owner></lockinfo>'

# The store's image and arguments, without the credential: the gateway's egress policy adds that,
# and it has no part in which methods pass.
deployment="${dir}/deployment-lane-store.yaml"
store_image="$(yq '.spec.template.spec.containers[] | select(.name == "webdav") | .image' "${deployment}")"
[[ "${store_image}" =~ ^docker\.io/rclone/rclone:[^@]+@sha256:[0-9a-f]{64}$ ]] ||
  fail "the store does not run a digest-pinned rclone: ${store_image}"
args=()
while IFS= read -r arg; do
  case "${arg}" in
    --htpasswd=*) ;;
    *) args+=("${arg}") ;;
  esac
done < <(yq '.spec.template.spec.containers[] | select(.name == "webdav") | .args[]' "${deployment}")
[[ "${args[*]:0:4}" == 'serve webdav /data --addr=:8080' ]] ||
  fail "the store no longer serves WebDAV from /data on :8080: ${args[*]}"

# shellcheck source=/dev/null
source "${root}/scripts/tests/lib/pinned-download.shlib"
docker_download pull --quiet "${store_image}" >/dev/null || fail "${store_image} was not downloaded"
docker_download pull --quiet "${gateway_image}" >/dev/null || fail "${gateway_image} was not downloaded"
network="lane-store-gateway-$$-${RANDOM}"
docker network create "${network}" >/dev/null
store="${network}-store"
containers+=("${store}")
mkdir -p "${work}/data" "${work}/gateway"
docker run --pull=never -d --name "${store}" --network "${network}" --user "$(id -u):$(id -g)" --read-only --tmpfs /tmp \
  --cap-drop ALL --security-opt no-new-privileges --mount "type=bind,src=${work}/data,dst=/data" \
  "${store_image}" "${args[@]}" >/dev/null
store_ip="$(docker inspect -f '{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}' "${store}")"
[[ -n "${store_ip}" ]] || fail 'the store got no address on the test network'
# Substrate's egress bind is AUTO; its HTTP listener carries every plaintext request a run sends.
# The HTTPS and TLS listeners beside it take only TLS, so they play no part in what follows.
cat >"${work}/gateway/config.yaml" <<YAML
binds:
- port: 3000
  protocol: AUTO
  listeners:
  - protocol: HTTP
    routes:
    - backends:
      - host: ${store_ip}:8080
YAML
chmod -R a+rX "${work}/gateway"
gateway="${network}-gateway"
containers+=("${gateway}")
docker run --pull=never -d --name "${gateway}" --network "${network}" --read-only --tmpfs /tmp --cap-drop ALL \
  --security-opt no-new-privileges --mount "type=bind,src=${work}/gateway,dst=/etc/agentgateway,readonly" \
  -p 127.0.0.1::3000 "${gateway_image}" -f /etc/agentgateway/config.yaml >/dev/null

# Wait until a standard request crosses the gateway to the store.
url=''
for attempt in $(seq 1 30); do
  ports="$(docker port "${gateway}" 3000/tcp 2>/dev/null || true)"
  address="${ports%%$'\n'*}"
  if [[ -n "${address}" ]] &&
    [[ "$(curl -sS --max-time 5 -o /dev/null -w '%{http_code}' -X OPTIONS "http://${address}/" 2>/dev/null || true)" == 200 ]]; then
    url="http://${address}"
    break
  fi
  sleep 1
done
[[ -n "${url}" ]] || fail "the gateway did not reach the store after ${attempt} tries: $(docker logs "${gateway}" 2>&1 | tail -c 800)"

# A WebDAV method that opens a connection is taken for opaque TCP and dropped: curl gets no reply.
status=0
curl -sS --max-time 20 -o /dev/null -X PROPFIND -H 'Depth: 0' "${url}/" 2>"${work}/bare.err" || status=$?
[[ "${status}" == 52 ]] ||
  fail "a PROPFIND that opens a connection now gets a reply (curl ${status}): the gateway may pass WebDAV methods, so revisit the helper"

# The helper, pointed at this gateway in place of the cluster's. The helper reads S.
# shellcheck disable=SC2034
S="${url}"
# reply <name> <dav arguments...>: runs the helper, keeps its output as <name>, prints the status.
reply() {
  local name="$1"
  shift
  dav "$@" | tr -d '\r' >"${work}/${name}" || fail "the helper failed for $*: $(cat "${work}/${name}")"
  sed -n '1s/^HTTP\/[0-9.]* \([0-9][0-9][0-9]\).*/\1/p' "${work}/${name}"
}
# header <name> <header>: one header of a kept reply.
header() { awk -v h="$2" 'BEGIN {h = tolower(h) ":"} tolower(substr($0, 1, length(h))) == h {
  sub(/^[^:]*:[[:space:]]*/, ""); print; exit}' "${work}/$1"; }
owner='lane-0123456789abcdef0123456789abcdef'

[[ "$(reply missing PROPFIND memory/ -H 'Depth: 0')" == 404 ]] || fail "PROPFIND of a missing memory/ did not answer 404: $(head -c 300 "${work}/missing")"
[[ "$(reply created MKCOL memory/)" == 201 ]] || fail "MKCOL did not create memory/: $(head -c 300 "${work}/created")"
[[ "$(reply listed PROPFIND memory/ -H 'Depth: 1')" == 207 ]] || fail "PROPFIND did not list memory/: $(head -c 300 "${work}/listed")"
grep -q 'multistatus' "${work}/listed" || fail 'the listing has no multistatus body'
[[ "$(reply locked LOCK memory/ -H 'Timeout: Second-1800' -H 'Content-Type: application/xml' --data-binary "${lockinfo/OWNER/${owner}}")" == 200 ]] ||
  fail "LOCK did not take the lease: $(head -c 300 "${work}/locked")"
token="$(header locked Lock-Token)"
[[ "${token}" =~ ^\<[0-9]+\>$ ]] || fail "the lease reply carried no Lock-Token: ${token}"
grep -Fq ">${owner}<" "${work}/locked" || fail 'the lease reply does not name its holder'
[[ "$(reply refreshed LOCK memory/ -H 'Timeout: Infinite' -H "If: (${token})")" == 200 ]] || fail 'the refresh did not hold the lease'
grep -Fq ">${owner}<" "${work}/refreshed" || fail 'the refresh does not name the holder'
put="$(curl -sS -o /dev/null -w '%{http_code}' -X PUT -H "${A}" -H "If: (${token})" --data-binary memory "${url}/memory/MEMORY.md")"
[[ "${put}" == 201 ]] || fail "a PUT with the lease's token did not land: ${put}"
[[ "$(reply folder MKCOL memory/archive/ -H "If: (${token})")" == 201 ]] || fail 'MKCOL with the lease token did not create a folder'
[[ "$(reply released UNLOCK memory/ -H "Lock-Token: ${token}")" == 204 ]] || fail "UNLOCK did not release the lease: $(head -c 300 "${work}/released")"

# Exercise the role harness's own client through the same pinned gateway and
# store. A later process starts with an empty workspace and must recover the
# cursor before it can return a successful native result.
go -C "${root}/scripts/kagent-harness/cmd/lane-state" build -mod=readonly -o "${work}/lane-state" .
result='{"type":"result","subtype":"success"}'
cat >"${work}/save-cursor.sh" <<'TURN'
test ! -e "$LANE_MEMORY_DIR/cursor"
printf %s checkpoint >"$LANE_MEMORY_DIR/cursor"
printf '%s\n' "$1"
TURN
cat >"${work}/restore-cursor.sh" <<'TURN'
test "$(cat "$LANE_MEMORY_DIR/cursor")" = checkpoint
printf '%s\n' "$1"
TURN
[[ "$("${work}/lane-state" "${url}" /bin/sh -eu "${work}/save-cursor.sh" "${result}")" == "${result}" ]] ||
  fail 'the stateful turn did not save its cursor'
[[ "$("${work}/lane-state" "${url}" /bin/sh -eu "${work}/restore-cursor.sh" "${result}")" == "${result}" ]] ||
  fail 'the next stateful turn did not restore the cursor'

grep -Fq 'bash scripts/tests/test-agentic-engineer-lane-store-gateway.sh' "${root}/.github/workflows/ci.yaml" ||
  fail 'CI does not run this test'

completed=1
printf 'agentic-engineer lane store gateway: PASS\n'
