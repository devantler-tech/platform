#!/usr/bin/env bash
# Prove each role's lane store is reachable only as intended, and that the first lane store is gone.
#
# The first kagent lane kept its memory and transcripts in one in-cluster WebDAV store
# (devantler-tech/monorepo#4869, #4870). Each role now keeps its memory in its own store
# (role-stores/), and the first store was retired with its history. This renders the agents and the
# Substrate base and checks that nothing of the first store renders and nothing still reaches it;
# that each role's store requires its credential, denies by default, admits only the egress gateway
# on its WebDAV port and only the API server on its reader's port; and that each store's reader, for
# the runs the harness records there (devantler-tech/monorepo#5335), only reads and can reach nothing
# of the store but runs/.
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
# doc <file> <kind> <name> [namespace]: one rendered document as JSON, or nothing. A name that
# renders more than once without a namespace to tell the documents apart fails the test.
doc() {
  local found
  found="$(yq -o=json -I=0 "select(.kind == \"$2\" and .metadata.name == \"$3\"${4:+ and .metadata.namespace == \"$4\"})" "${work}/$1")"
  [[ "$(grep -c . <<<"${found}")" -le 1 ]] || fail "more than one $2 named $3 renders${4:+ in $4}"
  printf '%s' "${found}"
}
# q <json> <expression>: one value from a document.
q() { yq -p=json -r "$2" <<<"$1"; }

workers="$(doc lane.yaml CiliumNetworkPolicy allow-agentic-engineer)"
gateway="$(doc substrate.yaml CiliumNetworkPolicy allow-egress-gateway)"
for name in workers gateway; do
  [[ -n "${!name}" ]] || fail "the ${name} policy is not rendered"
done

# The first store is gone: none of its objects renders, the egress gateway keeps no rule for it, no
# egress policy names its address and no Agent names a policy for it. Both lists are checked to be
# there first, so an empty render cannot pass.
[[ -n "$(yq 'select(.kind == "EgressPolicy") | .metadata.name' "${work}/lane.yaml")" &&
-n "$(yq 'select(.kind == "Agent") | .metadata.name' "${work}/lane.yaml")" ]] ||
  fail 'the agents render no egress policy or no Agent'
first="$(yq -r 'select(.metadata.name == "lane-store" or .metadata.name == "lane-store-reader" or .metadata.name == "allow-lane-store") | .kind + "/" + .metadata.name' "${work}/lane.yaml")"
[[ -z "${first}" ]] || fail "the first store still renders: ${first//$'\n'/ }"
[[ "$(q "${gateway}" '[.spec.egress[] | select(.toEndpoints[0].matchLabels["app.kubernetes.io/name"] == "lane-store")] | length')" == 0 ]] ||
  fail 'the egress gateway still has a rule for the first store'
[[ -z "$(yq 'select(.kind == "EgressPolicy") | .spec.destinations[].origin | select(test("^https?://lane-store[.:]"))' "${work}/lane.yaml")" ]] ||
  fail 'an egress policy still names the first store'
[[ -z "$(yq 'select(.kind == "Agent") | .spec.egressPolicyRefs[].name | select(. == "lane-store")' "${work}/lane.yaml")" ]] ||
  fail 'an Agent still names the first store policy'
[[ "$(q "${workers}" '[.spec.endpointSelector.matchExpressions[] | select(.key == "app.kubernetes.io/name")] | length')" == 0 ]] ||
  fail "the namespace's worker policy still leaves out the first store by name"

# The namespace's worker policy leaves every role's store to that store's own policy.
[[ "$(q "${workers}" '[.spec.endpointSelector.matchExpressions[] | select(.key == "app.kubernetes.io/component" and .operator == "NotIn") | .values[]] | join(" ")')" == role-state-store ]] ||
  fail "the namespace's worker policy also selects the role stores"

# Each role store's reader serves runs/ and nothing else of the store. Its only mount of the store's
# volume is runs/, read-only, so memory/ is not there to serve; it mounts no credential and shares
# no scratch space with the store. Who may read it is checked with the cluster reader
# (test-agentic-engineer-cluster-reader.sh).
for role in agentic-engineer agentic-engineer-claude-2 agentic-engineer-openai agentic-engineer-openai-2 agentic-engineer-openai-3 agent-improver; do
  store="${role}-lane-store"
  role_deployment="$(doc lane.yaml Deployment "${store}")"
  role_reader_service="$(doc lane.yaml Service "${store}-reader")"
  role_network="$(doc lane.yaml CiliumNetworkPolicy "${store}" agentic-engineer)"
  [[ -n "${role_deployment}" && -n "${role_reader_service}" && -n "${role_network}" ]] ||
    fail "the ${role} store, its reader Service or its policy is not rendered"
  # role_container <name> <expression>: one value from a container of this role's store.
  role_container() { q "${role_deployment}" ".spec.template.spec.containers[] | select(.name == \"$1\") | $2"; }
  role_secret="$(doc lane.yaml ExternalSecret "${store}")"
  role_service="$(doc lane.yaml Service "${store}")"
  role_gateway="$(doc lane.yaml CiliumNetworkPolicy "${store}" ate-system)"
  [[ -n "${role_secret}" && -n "${role_service}" && -n "${role_gateway}" ]] ||
    fail "the ${role} store's credential, Service or gateway rule is not rendered"
  # The store requires its one credential: a bcrypt htpasswd entry from a password generated
  # in-cluster, mounted from the store's own Secret. ESO's htpasswd takes the hash as a third argument.
  [[ "$(q "${role_secret}" '.spec.target.template.data.htpasswd')" == '{{ htpasswd "lane" .password "bcrypt" }}' ]] ||
    fail "the ${role} store does not check a bcrypt htpasswd entry"
  grep -qx -- '--htpasswd=/etc/lane-store/htpasswd' <<<"$(role_container webdav '.args[]')" ||
    fail "the ${role} WebDAV listener does not require the credential"
  credential="$(role_container webdav '.volumeMounts[] | select(.mountPath == "/etc/lane-store") | .name')"
  [[ "$(q "${role_deployment}" ".spec.template.spec.volumes[] | select(.name == \"${credential}\") | .secret.secretName")" == "${store}" ]] ||
    fail "the ${role} WebDAV listener does not read the credential from its own Secret"
  [[ "$(q "${role_service}" '.spec.ports[0].targetPort')" == webdav ]] || fail "the ${role} store Service does not front the WebDAV listener"
  role_writer_port="$(role_container webdav '.ports[] | select(.name == "webdav") | .containerPort')"
  # Network: deny by default, no egress, and exactly two rules of one peer list and its ports each:
  # the egress gateway on the WebDAV port and the API server on the reader's port.
  [[ "$(q "${role_network}" '.spec.enableDefaultDeny.ingress')" == true && "$(q "${role_network}" '.spec.enableDefaultDeny.egress')" == true ]] ||
    fail "the ${role} store policy does not deny by default"
  [[ "$(q "${role_network}" '.spec.egress // [] | length')" == 0 ]] || fail "the ${role} store may make outbound calls"
  role_shapes="$(q "${role_network}" '[.spec.ingress[] | keys | sort | join("+")] | sort | join(",")')"
  [[ "${role_shapes}" == 'fromEndpoints+toPorts,fromEntities+toPorts' ]] || fail "a ${role} store ingress rule admits other peers: ${role_shapes}"
  [[ "$(q "${role_network}" '.spec.ingress[] | select(.fromEndpoints) | .fromEndpoints | length')" == 1 ]] ||
    fail "the ${role} WebDAV rule admits more than one peer selector"
  [[ "$(q "${role_network}" '.spec.ingress[] | select(.fromEndpoints) | .fromEndpoints[0].matchLabels | to_entries | map(.key + "=" + .value) | sort | join(",")')" == 'app=atenet-egress,k8s:io.kubernetes.pod.namespace=ate-system' ]] ||
    fail "the ${role} WebDAV port admits more than the egress gateway"
  [[ "$(q "${role_network}" '[.spec.ingress[] | select(.fromEndpoints) | .toPorts[].ports[] | (.port | tostring) + "/" + .protocol] | join(",")')" == "${role_writer_port}/TCP" ]] ||
    fail "the ${role} WebDAV rule admits other ports"
  # The egress gateway may reach the store's WebDAV port, through the store's own rule.
  [[ "$(q "${role_gateway}" '.spec.endpointSelector.matchLabels.app')" == atenet-egress ]] ||
    fail "the ${role} gateway rule does not select the egress gateway"
  [[ "$(q "${role_gateway}" ".spec.egress[] | select(.toEndpoints[0].matchLabels[\"app.kubernetes.io/name\"] == \"${store}\") | .toPorts[0].ports[0].port")" == "${role_writer_port}" ]] ||
    fail "the egress gateway may not reach the ${role} store's WebDAV port"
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
