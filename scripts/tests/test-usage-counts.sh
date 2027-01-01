#!/usr/bin/env bash
# Prove what the public address for KSail's anonymous usage counts keeps and refuses.
#
# 1. Static: only the Gateway may send, only Coroot may read, the collector can reach nothing, and one
#    path is public.
# 2. Behaviour: runs the Deployment's own pinned image with its own configuration. Every valid count is
#    counted once, every changed one is dropped, and no free text from a sender comes out.
set -euo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
app="${root}/k8s/bases/infrastructure/usage-counts"
work="$(mktemp -d "${TMPDIR:-/tmp}/usage-counts.XXXXXX")"
container=''
completed=0
cleanup() {
  if [[ -n "${container}" ]]; then
    docker rm -f "${container}" >/dev/null 2>&1 || true
  fi
  rm -rf "${work}"
  if [[ "${completed}" != 1 ]]; then
    printf 'FAIL: usage counts: aborted before completion\n' >&2
    exit 1
  fi
}
trap cleanup EXIT
fail() {
  printf 'FAIL: usage counts: %s\n' "$1" >&2
  exit 1
}
for tool in curl docker jq kubectl yq; do
  command -v "${tool}" >/dev/null || fail "${tool} is required"
done

# check <rendered.json>: prints the first reason the app is not acceptable.
check() {
  jq -r '
    def one($k): [.[] | select(.kind == $k)] | if length == 1 then .[0] else {} end;
    one("Deployment").spec as $d | $d.template.spec as $pod | ($pod.containers[0] // {}) as $c |
    one("CiliumNetworkPolicy").spec as $cnp | one("HTTPRoute").spec as $route |
    {"app.kubernetes.io/name": "usage-counts", "app.kubernetes.io/instance": "usage-counts"} as $labels |
    if ([.[].kind] | sort) != ["CiliumNetworkPolicy", "ConfigMap", "Deployment", "HTTPRoute", "Namespace", "NetworkPolicy", "PodDisruptionBudget", "Service"]
      then "the app has other parts than reviewed"
    elif one("ConfigMap").metadata.annotations["kustomize.toolkit.fluxcd.io/substitute"] != "disabled" then "Flux may change the configuration"
    elif $pod.automountServiceAccountToken != false then "the collector has a Kubernetes token"
    elif ($pod.containers | length) != 1 or ($pod | has("initContainers")) or ($pod | has("hostNetwork")) then "the pod runs more than the collector"
    elif ($c.image | test("^docker\\.io/otel/opentelemetry-collector-contrib:[^@]+@sha256:[0-9a-f]{64}$") | not) then "the image is not pinned"
    elif $c.securityContext.readOnlyRootFilesystem != true or $c.securityContext.allowPrivilegeEscalation != false or
      $c.securityContext.capabilities.drop != ["ALL"] or $c.securityContext.runAsNonRoot != true then "the container is not locked down"
    elif $cnp.endpointSelector.matchLabels != ($labels | with_entries(.key |= "k8s:" + .)) then "the policy does not select the collector"
    elif $cnp.enableDefaultDeny != {"ingress": true, "egress": true} or ($cnp | has("egress")) then "the collector can reach something"
    elif $cnp.ingress != [
      {"fromEntities": ["ingress"], "toPorts": [{"ports": [{"port": "4318", "protocol": "TCP"}]}]},
      {"fromEndpoints": [{"matchLabels": {"k8s:io.kubernetes.pod.namespace": "observability", "app.kubernetes.io/managed-by": "coroot-operator",
        "app.kubernetes.io/part-of": "coroot", "app.kubernetes.io/component": "coroot-cluster-agent"}}],
        "toPorts": [{"ports": [{"port": "9464", "protocol": "TCP"}]}]}] then "someone else can send or read"
    elif one("NetworkPolicy").spec != {"podSelector": {}, "policyTypes": ["Ingress", "Egress"]} then "the namespace is not closed by default"
    elif ($route.rules | length) != 1 or $route.rules[0].matches != [{"method": "POST", "path": {"type": "Exact", "value": "/v1/metrics"}}]
      then "the route publishes more than one path"
    elif (["CF-Connecting-IP", "CF-Connecting-IPv6", "CF-IPCountry", "Cookie", "Forwarded", "True-Client-IP", "User-Agent", "X-Envoy-External-Address", "X-Forwarded-For", "X-Real-Ip"] - $route.rules[0].filters[0].requestHeaderModifier.remove) != []
      then "the collector sees who sent a count"
    else empty end' "$1"
}

kubectl kustomize "${app}" | yq -o=json -I=0 '.' | jq -s '.' >"${work}/app.json" || fail 'the app does not render'
reason="$(check "${work}/app.json")" || fail 'the checks did not run'
[[ -z "${reason}" ]] || fail "${reason}"

# Each way to loosen it must be refused.
refuses() {
  jq "$2" "${work}/app.json" >"${work}/loose.json"
  cmp -s "${work}/app.json" "${work}/loose.json" && fail "the change '$1' changed nothing"
  [[ -n "$(check "${work}/loose.json")" ]] || fail "the check accepts: $1"
}
refuses 'a way out' 'map(if .kind == "CiliumNetworkPolicy" then .spec.egress = [{"toEntities": ["world"]}] else . end)'
refuses 'another reader' 'map(if .kind == "CiliumNetworkPolicy" then .spec.ingress[1].fromEndpoints = [{}] else . end)'
refuses 'another path' 'map(if .kind == "HTTPRoute" then .spec.rules[0].matches[0].path.type = "PathPrefix" else . end)'
refuses 'sender addresses' 'map(if .kind == "HTTPRoute" then .spec.rules[0].filters[0].requestHeaderModifier.remove -= ["CF-Connecting-IP"] else . end)'
refuses 'an unpinned image' 'map(if .kind == "Deployment" then .spec.template.spec.containers[0].image |= sub("@.*"; "") else . end)'
refuses 'Flux substitution' 'map(if .kind == "ConfigMap" then del(.metadata.annotations) else . end)'

jq -r '.[] | select(.kind == "ConfigMap") | .data["config.yaml"]' "${work}/app.json" >"${work}/config.yaml"
# Without groupbyattrs, a sender can fill the memory with empty entity references.
[[ "$(yq -r '.service.pipelines.metrics.processors | join(" ")' "${work}/config.yaml")" == 'filter batch transform groupbyattrs delta_to_cumulative' ]] ||
  fail 'the processing steps or their order changed'
image="$(jq -r '.[] | select(.kind == "Deployment") | .spec.template.spec.containers[0].image' "${work}/app.json")"
# shellcheck source=/dev/null
source "${root}/scripts/tests/lib/pinned-download.shlib"
docker_download pull --quiet "${image}" >/dev/null || fail "${image} was not downloaded"
# The configuration goes in through the environment, because the container's disk is read-only as in production.
USAGE_CONFIG="$(cat "${work}/config.yaml")"
export USAGE_CONFIG
container="$(docker run --pull=never --detach --read-only --cap-drop ALL --user 65532:65532 --env USAGE_CONFIG \
  --publish 127.0.0.1::4318 --publish 127.0.0.1::9464 "${image}" --config=env:USAGE_CONFIG)"
send_url="http://$(docker port "${container}" 4318/tcp | head -1)/v1/metrics"
read_url="http://$(docker port "${container}" 9464/tcp | head -1)/metrics"

good='{"schema":"1","version":"7.219.17","os":"linux","arch":"amd64","interface":"cli","operation":"cluster.create","distribution":"talos","provider":"docker","gitops":"flux","experimental":false,"outcome":"ok","error_class":"none","duration":"1-5m"}'
# send <expected status> <change of the values> [change of the whole request]
send() {
  local status
  status="$(jq -cn --argjson good "${good}" '
    ($good | '"$2"') as $values |
    {resourceMetrics: [{resource: {attributes: []}, scopeMetrics: [{metrics: [{name: "ksail.operations", unit: "{operation}",
      sum: {aggregationTemporality: 1, isMonotonic: true, dataPoints: [{asInt: "1", startTimeUnixNano: "1000000000", timeUnixNano: "1000000001",
        attributes: ($values | to_entries | map({key, value: (if (.value | type) == "boolean" then {boolValue: .value} else {stringValue: .value} end)}))}]}}]}]}]} |
    '"${3:-.}" | curl --silent --max-time 10 --output /dev/null --write-out '%{http_code}' \
    --header 'Content-Type: application/json' --data-binary @- "${send_url}" || true)"
  [[ "${status}" == "$1" ]] || fail "expected $1 but got ${status} for: $2 ${3:-}"
}
metric='.resourceMetrics[0].scopeMetrics[0].metrics[0]'
point="${metric}.sum.dataPoints[0]"

for _ in $(seq 1 30); do
  curl --silent --fail --max-time 2 --output /dev/null "${read_url}" && break
  sleep 1
done
curl --silent --fail --max-time 2 --output /dev/null "${read_url}" || {
  docker logs "${container}" >&2
  fail 'the collector did not start'
}

# Counted: one with free text everywhere and a clock far ahead, which comes first because the first
# description is the one shown and the first clock is the one that could block later counts; two hundred
# plain ones, many at the same moment; one failure; and one with a sender description.
send 200 . '.resourceMetrics[0] |= (.schemaUrl = "http://leaked" | .scopeMetrics[0] |= (.schemaUrl = "http://leaked" |
  .scope = {name: "leaked", version: "leaked", attributes: [{key: "x", value: {stringValue: "leaked"}}]} |
  .metrics[0].unit = "leaked" | .metrics[0].description = "leaked" |
  .metrics[0].sum.dataPoints[0] |= (.startTimeUnixNano = "8999999999999999999" | .timeUnixNano = "9000000000000000000")))'
# Read at once: a later count would replace the description.
sleep 3
curl --silent --fail --max-time 5 "${read_url}" >"${work}/first"
grep -q '^ksail_operations_total' "${work}/first" || fail 'the first count did not arrive'
if grep -qi leaked "${work}/first"; then fail 'free text from the first sender came out'; fi
pids=()
for _ in $(seq 1 20); do
  (for _ in $(seq 1 10); do send 200 .; done) &
  pids+=("$!")
done
for pid in "${pids[@]}"; do wait "${pid}" || fail 'a plain count was refused'; done
# The flagged count is dropped. It comes first, because it would then hide the real one.
send 200 '.outcome = "error" | .error_class = "cluster"' "${point}.flags = 1"
send 200 '.outcome = "error" | .error_class = "cluster"'
send 200 . '.resourceMetrics[0].resource.attributes = [{key: "host.name", value: {stringValue: "leaked"}}]'

# Dropped: the sender still sees 200, so that KSail never waits or retries.
send 200 '.path = "/home/jane/leaked"'
send 200 . "${point}.exemplars = [{asInt: \"1\", timeUnixNano: \"5\", filteredAttributes: [{key: \"k\", value: {stringValue: \"leaked\"}}]}]"
send 200 . "${metric}.metadata = [{key: \"k\", value: {stringValue: \"leaked\"}}]"
send 200 . "${point}.attributes += [{key: \"os\", value: {stringValue: \"leaked\"}}]"
for key in schema version os arch interface operation distribution provider gitops experimental outcome error_class duration; do
  send 200 ".${key} = \"Leaked value\""
  send 200 "del(.${key})"
done
send 200 . "${point}.asInt = \"1000000\""
send 200 . "${point}.asInt = \"-5\""
send 200 . "${point} |= (del(.asInt) | .asDouble = 1)"
send 200 . "${metric}.name = \"leaked\""
send 200 . "${metric}.sum.aggregationTemporality = 2"
send 200 . "${metric}.sum.isMonotonic = false"
send 200 . "${metric} |= (.gauge = {dataPoints: .sum.dataPoints} | del(.sum))"
send 400 ".path = (\"x\" * 2000)"

sleep 4
curl --silent --fail --max-time 5 "${read_url}" >"${work}/answer"
grep -v '^#' "${work}/answer" | sort >"${work}/metrics"
labels() { printf 'ksail_operations_total{arch="amd64",distribution="talos",duration="1-5m",error_class="%s",experimental="false",gitops="flux",interface="cli",operation="cluster.create",os="linux",outcome="%s",provider="docker",schema="1",version="7.219.17"} %s\n' "$@"; }
{
  labels cluster error 1
  labels none ok 202
} | sort >"${work}/want"
diff "${work}/want" "${work}/metrics" >&2 || fail 'the totals are not exactly the valid counts'
if grep -qi leaked "${work}/answer"; then fail 'free text from a sender came out'; fi
docker logs "${container}" >"${work}/log" 2>&1
if grep -qi leaked "${work}/log"; then fail 'free text from a sender reached the log'; fi
if grep -q $'\terror\t' "${work}/log"; then
  cat "${work}/log" >&2
  fail 'the collector reported an error'
fi

completed=1
printf 'PASS: usage counts: 203 valid counts kept, 38 changed ones dropped, no free text came out\n'
