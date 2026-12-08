#!/usr/bin/env bash
# Prove the first lane store keeps its runs' history and is reachable only as intended.
#
# The first kagent lane kept its memory and transcripts in an in-cluster WebDAV store
# (devantler-tech/monorepo#4869, #4870). Each role now keeps its memory in its own store
# (role-stores/), so no Agent writes to this one any more: the maintainer and the Agent Improver read
# its history through the Kubernetes API. This renders the agents and the Substrate base and checks
# that no egress policy names the store, that it still requires its credential, that its reader only
# reads, and that only the gateway and the API server may reach it. Each role's store has a reader
# too, for the runs the harness records there (devantler-tech/monorepo#5335): this also checks that
# it only reads, that it can reach nothing of the store but runs/, and that only the API server may
# reach it.
set -euo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
work="$(mktemp -d)"
completed=0
# Remove the work directory on exit, and fail any exit that did not reach the final PASS.
cleanup() {
  rm -rf "${work}"
  if [[ "${completed}" != 1 ]]; then
    printf 'FAIL: agentic-engineer lane store: aborted before completion\n' >&2
    exit 1
  fi
}
trap cleanup EXIT
# Print one failure reason and stop.
fail() {
  printf 'FAIL: agentic-engineer lane store: %s\n' "$1" >&2
  exit 1
}
for tool in yq kubectl; do
  command -v "${tool}" >/dev/null || fail "${tool} is required"
done

kubectl kustomize "${root}/k8s/providers/hetzner/infrastructure/agents" >"${work}/lane.yaml" ||
  fail 'the agents do not render'
kubectl kustomize "${root}/k8s/bases/infrastructure/substrate" >"${work}/substrate.yaml" ||
  fail 'the Substrate base does not render'
# doc <file> <kind> <name>: one rendered document as JSON, or nothing.
doc() { yq -o=json -I=0 "select(.kind == \"$2\" and .metadata.name == \"$3\")" "${work}/$1"; }
# q <json> <expression>: one value from a document.
q() { yq -p=json -r "$2" <<<"$1"; }

deployment="$(doc lane.yaml Deployment lane-store)"
service="$(doc lane.yaml Service lane-store)"
reader_service="$(doc lane.yaml Service lane-store-reader)"
secret="$(doc lane.yaml ExternalSecret lane-store)"
network="$(doc lane.yaml CiliumNetworkPolicy allow-lane-store)"
workers="$(doc lane.yaml CiliumNetworkPolicy allow-agentic-engineer)"
role="$(doc lane.yaml Role lane-store-reader)"
binding="$(doc lane.yaml RoleBinding lane-store-reader)"
gateway="$(doc substrate.yaml CiliumNetworkPolicy allow-egress-gateway)"
for name in deployment service reader_service secret network workers role binding gateway; do
  [[ -n "${!name}" ]] || fail "the ${name//_/ } is not rendered"
done

container() { q "${deployment}" ".spec.template.spec.containers[] | select(.name == \"$1\") | $2"; }
writer_port="$(container webdav '.ports[] | select(.name == "webdav") | .containerPort')"
reader_port="$(container reader '.ports[] | select(.name == "reader") | .containerPort')"
[[ "$(q "${service}" '.spec.ports[0].targetPort')" == webdav ]] || fail 'the store Service does not front the WebDAV listener'
[[ "$(q "${reader_service}" '.spec.ports[0].targetPort')" == reader ]] ||
  fail 'the reader Service does not front the read-only listener'
# The documented proxy path names no port, and the API server resolves that only to one unnamed
# port; a named port would answer 503 behind a grant that could never be used.
reader_ports="$(q "${reader_service}" '[.spec.ports[] | .name // ""] | join(",")')"
[[ "${reader_ports}" == "" ]] || fail "the reader Service port is named (${reader_ports}), so the proxy path cannot reach it"
service_port="$(q "${service}" '.spec.ports[0].port')"

# No Agent writes to the store any more: no egress policy names its address, and no Agent names a
# policy for it. Both lists are checked to be there first, so an empty render cannot pass.
origin="http://lane-store.agentic-engineer.svc.cluster.local:${service_port}"
[[ -n "$(yq 'select(.kind == "EgressPolicy") | .metadata.name' "${work}/lane.yaml")" &&
-n "$(yq 'select(.kind == "Agent") | .metadata.name' "${work}/lane.yaml")" ]] ||
  fail 'the agents render no egress policy or no Agent'
[[ -z "$(origin="${origin}" yq 'select(.kind == "EgressPolicy") | .spec.destinations[].origin | select(. == strenv(origin))' "${work}/lane.yaml")" ]] ||
  fail "an egress policy still names the store at ${origin}"
[[ -z "$(yq 'select(.kind == "Agent") | .spec.egressPolicyRefs[].name | select(. == "lane-store")' "${work}/lane.yaml")" ]] ||
  fail 'an Agent still names the store policy'

# The store still requires its one credential: a bcrypt htpasswd entry for its user, from a password
# generated in-cluster. ESO's htpasswd takes the hash as a third argument.
[[ "$(q "${secret}" '.spec.target.template.data.htpasswd')" == '{{ htpasswd "agentic-engineer" .password "bcrypt" }}' ]] ||
  fail 'the store does not check a bcrypt htpasswd entry for the same user'
grep -qx -- '--htpasswd=/etc/lane-store/htpasswd' <<<"$(container webdav '.args[]')" || fail 'the WebDAV listener does not require the credential'
mount="$(container webdav '.volumeMounts[] | select(.mountPath == "/etc/lane-store") | .name')"
source="$(q "${deployment}" ".spec.template.spec.volumes[] | select(.name == \"${mount}\") | .secret.secretName")"
[[ "${source}" == lane-store ]] || fail 'the WebDAV listener does not read the credential from the store Secret'

# The reader only reads.
grep -qx -- '--read-only' <<<"$(container reader '.args[]')" || fail 'the reader is not read-only'
[[ "$(container reader '.volumeMounts[] | select(.name == "data") | .readOnly')" == true ]] ||
  fail "the reader's data mount is writable"

# Network: deny by default, the gateway on the WebDAV port, the API server on the reader port,
# no egress, and the namespace's worker policy leaves the store alone.
[[ "$(q "${network}" '.spec.enableDefaultDeny.ingress')" == true && "$(q "${network}" '.spec.enableDefaultDeny.egress')" == true ]] ||
  fail 'the store policy does not deny by default'
[[ "$(q "${network}" '.spec.egress // [] | length')" == 0 ]] || fail 'the store may make outbound calls'
[[ "$(q "${network}" '.spec.ingress | length')" == 2 ]] || fail 'the store admits more than the gateway and the API server'
# Every rule is exactly one peer list and its ports, so no second selector, CIDR or port can widen
# a listener; the reader has no credential of its own.
shapes="$(q "${network}" '[.spec.ingress[] | keys | sort | join("+")] | sort | join(",")')"
[[ "${shapes}" == 'fromEndpoints+toPorts,fromEntities+toPorts' ]] || fail "an ingress rule admits other peers: ${shapes}"
[[ "$(q "${network}" '.spec.ingress[] | select(.fromEndpoints) | .fromEndpoints | length')" == 1 ]] ||
  fail 'the WebDAV rule admits more than one peer selector'
# rule_ports <peer key>: every port the rule with that peer list admits, as port/protocol.
rule_ports() { q "${network}" ".spec.ingress[] | select(.$1) | [.toPorts[].ports[] | (.port | tostring) + \"/\" + .protocol] | join(\",\")"; }
[[ "$(rule_ports fromEndpoints)" == "${writer_port}/TCP" ]] || fail "the WebDAV rule admits ports $(rule_ports fromEndpoints)"
[[ "$(rule_ports fromEntities)" == "${reader_port}/TCP" ]] || fail "the reader rule admits ports $(rule_ports fromEntities)"
gateway_peer="$(q "${network}" '.spec.ingress[] | select(.fromEndpoints) | .fromEndpoints[0].matchLabels | to_entries | map(.key + "=" + .value) | sort | join(",")')"
[[ "${gateway_peer}" == 'app=atenet-egress,k8s:io.kubernetes.pod.namespace=ate-system' ]] ||
  fail "the WebDAV port admits more than the egress gateway: ${gateway_peer}"
[[ "$(q "${network}" '.spec.ingress[] | select(.fromEntities) | .fromEntities | sort | join(",")')" == host,kube-apiserver,remote-node ]] ||
  fail 'the reader port admits more than the API server'
[[ "$(q "${workers}" '[.spec.endpointSelector.matchExpressions[] | select(.key == "app.kubernetes.io/name" and .operator == "NotIn") | .values[]] | sort | join(" ")')" == lane-store ]] ||
  fail "the namespace's worker policy also selects the store"
[[ "$(q "${gateway}" ".spec.egress[] | select(.toEndpoints[0].matchLabels[\"app.kubernetes.io/name\"] == \"lane-store\") | .toPorts[0].ports[0].port")" == "${writer_port}" ]] ||
  fail 'the egress gateway may not reach the WebDAV port'

# The read grant: get on that one Service's proxy, for the maintainer only.
grant="$(q "${role}" '[.rules[] | (.resources | join(",")) + "|" + (.resourceNames | join(",")) + "|" + (.verbs | join(","))] | join(";")')"
[[ "${grant}" == 'services/proxy|lane-store-reader|get' ]] || fail "the reader Role grants more than get on the reader proxy: ${grant}"
holders="$(q "${binding}" '.roleRef.name + "|" + ([.subjects[].name] | join(","))')"
# shellcheck disable=SC2016 # Flux substitutes the maintainer's address after this render
[[ "${holders}" == 'lane-store-reader|oidc:${admin_email}' ]] || fail "the reader grant is not bound to the maintainer alone: ${holders}"

# Each role store's reader serves runs/ and nothing else of the store. Its only mount of the store's
# volume is runs/, read-only, so memory/ is not there to serve; it mounts no credential and shares
# no scratch space with the store. Who may read it is checked with the cluster reader
# (test-agentic-engineer-cluster-reader.sh).
for role in agentic-engineer agent-improver; do
  store="${role}-lane-store"
  role_deployment="$(doc lane.yaml Deployment "${store}")"
  role_reader_service="$(doc lane.yaml Service "${store}-reader")"
  role_network="$(doc lane.yaml CiliumNetworkPolicy "${store}")"
  [[ -n "${role_deployment}" && -n "${role_reader_service}" && -n "${role_network}" ]] ||
    fail "the ${role} store, its reader Service or its policy is not rendered"
  # role_container <name> <expression>: one value from a container of this role's store.
  role_container() { q "${role_deployment}" ".spec.template.spec.containers[] | select(.name == \"$1\") | $2"; }
  [[ "$(q "${role_deployment}" '[.spec.template.spec.containers[].name] | sort | join(",")')" == reader,webdav ]] ||
    fail "the ${role} store does not run exactly its WebDAV listener and its reader"
  grep -qx -- '--read-only' <<<"$(role_container reader '.args[]')" || fail "the ${role} reader is not read-only"
  [[ "$(role_container reader '[.args[]] | .[0:3] | join(" ")')" == 'serve http /data' ]] ||
    fail "the ${role} reader does not serve its mounted folder"
  data_volume="$(q "${role_deployment}" '.spec.template.spec.volumes[] | select(.persistentVolumeClaim) | .name')"
  [[ "${data_volume}" == data ]] || fail "the ${role} store's volume is not the one checked here: ${data_volume}"
  reader_mounts="$(role_container reader '[.volumeMounts[] | .name + ":" + .mountPath + ":" + (.subPath // "") + ":" + ((.readOnly // false) | tostring)] | sort | join(",")')"
  [[ "${reader_mounts}" == 'data:/data/runs:runs:true,reader-tmp:/tmp::false' ]] ||
    fail "the ${role} reader mounts more of the store than runs/, read-only: ${reader_mounts}"
  [[ "$(q "${role_deployment}" '.spec.template.spec.volumes[] | select(.name == "reader-tmp") | has("emptyDir")')" == true ]] ||
    fail "the ${role} reader's scratch space is not its own empty folder"
  [[ "$(q "${role_deployment}" '[.spec.template.spec.containers[] | select(.name != "reader") | .volumeMounts[] | select(.name == "reader-tmp")] | length')" == 0 ]] ||
    fail "the ${role} reader shares its scratch space with the store"
  # The folder exists before the reader mounts it, made by the store's own user, with anything
  # else in its place (a file, a link) moved aside into a new folder of its own first, and the
  # store does not start unless runs/ is then a real folder.
  init_names="$(q "${role_deployment}" '[.spec.template.spec.initContainers[].name] | join(",")')"
  [[ "${init_names}" == make-runs-folder ]] || fail "the ${role} store runs other init containers: ${init_names}"
  init_script="$(q "${role_deployment}" '.spec.template.spec.initContainers[0] | (.command | join(" ")) + " " + (.args | join(" "))')"
  # The expected script is literal text: the store's shell expands it, this test does not.
  # shellcheck disable=SC2016
  [[ "${init_script}" == '/bin/sh -c set -e; if [ -L /data/runs ] || { [ -e /data/runs ] && [ ! -d /data/runs ]; }; then mv /data/runs "$(mktemp -d /data/runs.displaced.XXXXXX)/"; fi; mkdir -p /data/runs; [ -d /data/runs ] && [ ! -L /data/runs ]' ]] ||
    fail "the ${role} store does not make runs/ a folder before its reader starts: ${init_script}"
  [[ "$(q "${role_deployment}" '[.spec.template.spec.initContainers[0].volumeMounts[] | .name + ":" + .mountPath + ":" + ((.readOnly // false) | tostring)] | sort | join(",")')" == 'data:/data:false,tmp:/tmp:false' ]] ||
    fail "the ${role} store's init container mounts more than the store's volume and scratch space"
  # The reader sees a new run within seconds, and its probes need no listing of the store.
  grep -qx -- '--dir-cache-time=10s' <<<"$(role_container reader '.args[]')" || fail "the ${role} reader keeps folders cached"
  [[ "$(role_container reader '[.readinessProbe, .livenessProbe] | map(.tcpSocket.port) | join(",")')" == reader,reader ]] ||
    fail "the ${role} reader is not probed on its port alone"
  for container in reader make-runs-folder; do
    [[ "$(q "${role_deployment}" "[.spec.template.spec.initContainers[], .spec.template.spec.containers[]] | map(select(.name == \"${container}\")) | .[0].image")" == "$(role_container webdav '.image')" ]] ||
      fail "the ${role} ${container} does not run the store's own image"
  done
  [[ "$(q "${role_reader_service}" '.spec.selector."app.kubernetes.io/name"')" == "${store}" ]] ||
    fail "the ${role} reader Service does not select the ${role} store"
  [[ "$(q "${role_reader_service}" '[.spec.ports[] | (.name // "") + ":" + (.targetPort | tostring)] | join(",")')" == ':reader' ]] ||
    fail "the ${role} reader Service does not front exactly the reader on one unnamed port"
  role_reader_port="$(role_container reader '.ports[] | select(.name == "reader") | .containerPort')"
  [[ "$(q "${role_network}" '[.spec.ingress[] | select(.fromEntities) | .fromEntities | sort | join(",")] | join(";")')" == host,kube-apiserver,remote-node ]] ||
    fail "the ${role} reader port admits more than the API server"
  [[ "$(q "${role_network}" "[.spec.ingress[] | select(.fromEntities) | .toPorts[].ports[] | (.port | tostring) + \"/\" + .protocol] | join(\",\")")" == "${role_reader_port}/TCP" ]] ||
    fail "the ${role} API server rule admits other ports"
  [[ "$(q "${role_network}" "[.spec.ingress[] | select(.fromEndpoints) | .toPorts[].ports[] | (.port | tostring)] | join(\",\")")" != *"${role_reader_port}"* ]] ||
    fail "the ${role} egress gateway may reach the reader"
done

grep -Fq 'bash scripts/tests/test-agentic-engineer-lane-store.sh' "${root}/.github/workflows/ci.yaml" ||
  fail 'CI does not run this test'

completed=1
printf 'agentic-engineer lane store: PASS\n'
