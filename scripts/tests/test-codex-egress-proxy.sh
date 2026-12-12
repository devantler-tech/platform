#!/usr/bin/env bash
# Prove what the Codex subscription binding's egress proxy lets through.
#
# 1. Its rendered manifests: it takes connections only from the lane's runs, connects only to the listed
#    hosts, and the hosts are one list in the proxy, its network policy and the runs' hosts file.
# 2. The pinned Envoy with its real configuration, between a client and a server that answers to every
#    name on one address, as shared hosts do: a listed name reaches its own address, and any other name,
#    no name and plain text are closed, also when the client asks for them on a listed host's address.
set -euo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
infrastructure="${root}/k8s/providers/hetzner/infrastructure"
lane="${infrastructure}/agents/codex-subscription"
work="$(mktemp -d)"
name="codex-egress-test-$$"
completed=0
# Remove everything on exit, and fail any exit that did not reach the final PASS.
cleanup() {
  docker rm -f "${name}-proxy" "${name}-server" "${name}-other" "${name}-client" >/dev/null 2>&1 || true
  docker network rm "${name}" >/dev/null 2>&1 || true
  rm -rf "${work}"
  if [[ "${completed}" != 1 ]]; then
    printf 'FAIL: Codex egress proxy: aborted before completion\n' >&2
    exit 1
  fi
}
trap cleanup EXIT
# Print one failure reason and stop.
fail() {
  printf 'FAIL: Codex egress proxy: %s\n' "$1" >&2
  exit 1
}
for tool in docker jq kubectl openssl yq; do
  command -v "${tool}" >/dev/null || fail "${tool} is required"
done

kubectl kustomize "${lane}" >"${work}/rendered.yaml"
# Print one rendered object, by kind and name, as JSON.
object() { kind="$1" name="$2" yq -o=json -I=0 'select(.kind == strenv(kind) and .metadata.name == strenv(name))' "${work}/rendered.yaml"; }
# Fail unless a jq condition holds for the object on standard input.
holds() { jq -e "$2" >/dev/null || fail "$1"; }
hosts='["api.github.com","auth.openai.com","chatgpt.com","github.com","release-assets.githubusercontent.com"]'
object CiliumNetworkPolicy codex-egress | holds 'the proxy takes connections from elsewhere, or connects elsewhere' "(has(\"specs\") | not) and .metadata.namespace == \"codex-engineer\" and (.spec | (keys == [\"egress\", \"endpointSelector\", \"ingress\"])
  and .endpointSelector == {\"matchLabels\": {\"app.kubernetes.io/name\": \"codex-egress\"}}
  and .ingress == [{\"fromEndpoints\": [{\"matchLabels\": {\"k8s:io.kubernetes.pod.namespace\": \"codex-engineer\", \"app.kubernetes.io/name\": \"codex-engineer\"}}], \"toPorts\": [{\"ports\": [{\"port\": \"8443\", \"protocol\": \"TCP\"}]}]}]
  and (.egress | length == 2) and ([.egress[0].toFQDNs[].matchName] | sort) == ${hosts} and (.egress[0] | keys == [\"toFQDNs\", \"toPorts\"])
  and .egress[0].toPorts == [{\"ports\": [{\"port\": \"443\", \"protocol\": \"TCP\"}]}]
  and .egress[1].toEndpoints == [{\"matchLabels\": {\"k8s:io.kubernetes.pod.namespace\": \"kube-system\", \"k8s-app\": \"kube-dns\"}}] and (.egress[1] | keys == [\"toEndpoints\", \"toPorts\"])
  and (.egress[1].toPorts | length == 1) and .egress[1].toPorts[0].ports == [{\"port\": \"53\", \"protocol\": \"UDP\"}, {\"port\": \"53\", \"protocol\": \"TCP\"}]
  and ([.egress[1].toPorts[0].rules.dns[].matchName] | sort) == ${hosts})"
deployment="$(object Deployment codex-egress)"
pod="$(jq -c '.spec.template.spec' <<<"${deployment}")"
holds 'the proxy is not under its policy' '.spec.template.metadata.labels == {"app.kubernetes.io/name": "codex-egress"}' <<<"${deployment}"
holds 'the proxy does not run its configuration, or not as the Service and the runs expect it' '.spec.replicas == 1 and .spec.selector.matchLabels == {"app.kubernetes.io/name": "codex-egress"} and (.spec.template.spec | (has("hostNetwork") | not) and (.containers | length == 1) and (has("initContainers") | not) and (.containers[0] | .args[:2] == ["--config-path", "/etc/codex-egress/envoy.yaml"] and .ports == [{"name": "tls", "containerPort": 8443, "protocol": "TCP"}] and .readinessProbe.tcpSocket == {"port": "tls"} and .volumeMounts == [{"name": "config", "mountPath": "/etc/codex-egress", "readOnly": true}]) and .volumes == [{"name": "config", "configMap": {"name": "codex-egress"}}])' <<<"${deployment}"
object Service codex-egress | holds 'the proxy is offered outside the cluster' '.spec | .type == "ClusterIP" and ((has("externalIPs") or has("loadBalancerIP")) | not)'
holds 'the proxy has a credential or a Kubernetes token' '.automountServiceAccountToken == false and ([.volumes[] | keys[]] | unique) == ["configMap", "name"] and all(.containers[]; (has("env") or has("envFrom")) | not)' <<<"${pod}"
holds 'the proxy is not hardened' 'all(.containers[]; .securityContext.readOnlyRootFilesystem and .securityContext.capabilities.drop == ["ALL"] and .securityContext.allowPrivilegeEscalation == false)' <<<"${pod}"
image="$(jq -r '.containers | map(.image) | join(" ")' <<<"${pod}")"
[[ "${image}" =~ ^[^\ ]+@sha256:[0-9a-f]{64}$ ]] || fail "the proxy's image is not pinned by digest: ${image}"
mkdir -p "${work}/proxy" "${work}/server"
object ConfigMap codex-egress | jq -er '.data["envoy.yaml"]' >"${work}/proxy/envoy.yaml" || fail 'the proxy has no configuration'
# shellcheck disable=SC2016 # a jq variable, not an expansion
yq -o=json -I=0 'explode(.)' "${work}/proxy/envoy.yaml" | holds 'a run could stop the proxy with slow connections, or the proxy asks for names with suffixes' '.static_resources as $s
  | $s.listeners[0].per_connection_buffer_limit_bytes == 32768 and $s.clusters[0].per_connection_buffer_limit_bytes == 32768 and ($s.clusters | length == 1)
  and .overload_manager.resource_monitors[0].name == "envoy.resource_monitors.global_downstream_max_connections" and .overload_manager.resource_monitors[0].typed_config.max_active_downstream_connections == 24
  and $s.listeners[0].filter_chains[0].filters[0].typed_config.dns_cache_config.typed_dns_resolver_config.typed_config.dns_resolver_options.no_default_search_domain == true
  and $s.clusters[0].cluster_type.typed_config.dns_cache_config == $s.listeners[0].filter_chains[0].filters[0].typed_config.dns_cache_config
  and $s.listeners[0].filter_chains[0].filters[1].typed_config.idle_timeout == "900s"'
yq -o=json -I=0 "${work}/proxy/envoy.yaml" | holds 'the proxy lists other hosts, or has another listener, chain or an admin port' ".static_resources.listeners as \$l
  | (has(\"admin\") | not) and (\$l | length == 1) and (\$l[0].filter_chains | length == 1) and (\$l[0] | has(\"default_filter_chain\") | not)
  and (\$l[0].filter_chains[0].filter_chain_match | keys == [\"server_names\", \"transport_protocol\"] and .transport_protocol == \"tls\" and (.server_names | sort) == ${hosts})"

# A server that answers to every name, and another that stands for a shared address's other sites.
openssl req -x509 -newkey rsa:2048 -nodes -days 2 -subj /CN=test -keyout "${work}/server/key.pem" -out "${work}/server/cert.pem" 2>/dev/null
chmod 644 "${work}/server/key.pem"
# Print an Envoy that terminates TLS and answers with its own name and the host it was asked for.
server() {
  cat <<CONFIG
static_resources:
  listeners:
    - address: {socket_address: {address: 0.0.0.0, port_value: 443}}
      filter_chains:
        - transport_socket:
            name: tls
            typed_config:
              "@type": type.googleapis.com/envoy.extensions.transport_sockets.tls.v3.DownstreamTlsContext
              common_tls_context:
                tls_certificates: [{certificate_chain: {filename: /conf/cert.pem}, private_key: {filename: /conf/key.pem}}]
          filters:
            - name: envoy.filters.network.http_connection_manager
              typed_config:
                "@type": type.googleapis.com/envoy.extensions.filters.network.http_connection_manager.v3.HttpConnectionManager
                stat_prefix: http
                route_config: {virtual_hosts: [{name: all, domains: ["*"], routes: [{match: {prefix: /}, direct_response: {status: 200, body: {inline_string: "$1"}}}]}]}
                http_filters: [{name: router, typed_config: {"@type": type.googleapis.com/envoy.extensions.filters.http.router.v3.Router}}]
CONFIG
}
server main >"${work}/server/main.yaml"
server other >"${work}/server/other.yaml"
docker network create --internal "${name}" >/dev/null
# Start a container: its name, image, entry arguments after --, with a folder copied in first.
aliases=()
while IFS= read -r host; do
  if [[ "${host}" == github.com ]]; then other=(--network-alias "${host}"); else aliases+=(--network-alias "${host}"); fi
done < <(jq -r '.[]' <<<"${hosts}")
docker create --name "${name}-server" --user 0 --network "${name}" "${aliases[@]}" --network-alias api.openai.com --network-alias example.com "${image}" --config-path /conf/main.yaml --log-level error >/dev/null
docker create --name "${name}-other" --user 0 --network "${name}" "${other[@]}" "${image}" --config-path /conf/other.yaml --log-level error >/dev/null
docker create --name "${name}-proxy" --user 65532:65532 --cap-drop ALL --security-opt no-new-privileges --network "${name}" --network-alias codex-egress-proxy \
  "${image}" --config-path /etc/codex-egress/envoy.yaml --log-level warn >/dev/null
docker cp -q "${work}/server" "${name}-server:/conf"
docker cp -q "${work}/server" "${name}-other:/conf"
docker cp -q "${work}/proxy" "${name}-proxy:/etc/codex-egress"
docker start "${name}-server" "${name}-other" "${name}-proxy" >/dev/null
client="$(kubectl kustomize "${infrastructure}" |
  yq -o=json -I=0 'select(.kind == "Job" and .metadata.name == "codex-engineer-probe-v2").spec.template.spec.containers[0].image' |
  jq -ser 'select(length == 1 and (.[0] | type) == "string") | .[0]')" ||
  fail 'the V2 probe did not provide exactly one client image'
[[ "${client}" =~ ^[^[:space:]]+@sha256:[0-9a-f]{64}$ ]] || fail 'the V2 probe client image is not pinned by digest'
cat >"${work}/client.sh" <<'CLIENT'
#!/bin/sh
set -eu
die() { echo "case failed: $1"; exit 1; }
# One request through the proxy: the name in the handshake, then curl's other arguments.
ask() { name="$1"; shift; code=0; body="$(curl -q -s -k --connect-timeout 5 --max-time 10 --connect-to "${name}:443:codex-egress-proxy:8443" "https://${name}/" "$@")" || code=$?; }
tries=0
until ask chatgpt.com; test "${code}" = 0; do tries=$((tries + 1)); test "${tries}" -lt 40 || die "the proxy does not answer (${code})"; sleep 0.5; done
for name in chatgpt.com auth.openai.com api.github.com release-assets.githubusercontent.com; do
  ask "${name}"; { test "${code}" = 0 && test "${body}" = main; } || die "${name} is not reached: ${code} ${body}"
done
ask github.com; { test "${code}" = 0 && test "${body}" = other; } || die "github.com does not lead to its own address: ${code} ${body}"
# The same server answers to these names, so only the proxy can refuse them.
for name in api.openai.com example.com www.chatgpt.com chatgpt.com.example.com xchatgpt.com githubusercontent.com codex-egress-proxy; do
  ask "${name}"; test "${code}" = 35 || die "${name} is not closed: ${code} ${body}"
done
curl -q -s -k --max-time 10 https://api.openai.com/ >/dev/null || die 'the control does not reach api.openai.com without the proxy'
# No name: an address is never sent as one.
address="$(getent hosts codex-egress-proxy | awk '{print $1; exit}')"
code=0; curl -q -s -k --max-time 10 "https://${address}:8443/" >/dev/null || code=$?; test "${code}" = 35 || die "a handshake without a name is not closed: ${code}"
code=0; curl -q -s --max-time 15 "http://codex-egress-proxy:8443/" -H 'Host: chatgpt.com' >/dev/null || code=$?; test "${code}" != 0 || die 'plain text is answered'
code=0; curl -q -s -k --max-time 15 -x http://codex-egress-proxy:8443 https://api.openai.com/ >/dev/null || code=$?; test "${code}" != 0 || die 'the proxy takes CONNECT'
ask chatgpt.com; { test "${code}" = 0 && test "${body}" = main; } || die "the proxy does not answer any more: ${code}"
echo done
CLIENT
docker create --name "${name}-client" --user 0 --network "${name}" --entrypoint sh "${client}" /client.sh >/dev/null
docker cp -q "${work}/client.sh" "${name}-client:/client.sh"
docker start -a "${name}-client" >"${work}/out" 2>&1 || {
  cat "${work}/out" >&2
  docker logs "${name}-proxy" 2>&1 | tail -n 5 >&2
  fail 'a case failed'
}
[[ "$(tail -n 1 "${work}/out")" == 'done' ]] || fail "the cases did not all run: $(cat "${work}/out")"
completed=1
printf 'PASS: Codex egress proxy\n'
