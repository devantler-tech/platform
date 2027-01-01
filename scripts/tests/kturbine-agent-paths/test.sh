#!/usr/bin/env bash
# Shows in a throwaway cluster that KTurbine reaches its own agents in kagent and nothing else there, and that a
# check, which runs code a model has written, reaches the engine's file server and nothing else at all.
#
# It applies the network policies production uses, as rendered from this repository. The controller and the
# engine are stand-ins that answer every path, so each refusal comes from the policies. That kagent refuses
# another agent's task at an agent's own address is covered by kagent's own tests
# (go/core/internal/a2agateway, TestGatewayTaskRoutingAndAgentIsolation).
#
# Needs Docker, kubectl, yq and KSail. It makes the cluster and deletes it again.
set -euo pipefail
cd "$(dirname "${BASH_SOURCE[0]}")"
root="$(cd ../../.. && pwd)"
kubeconfig="${PWD}/cluster/kubeconfig"
work="$(mktemp -d)"
trap '(cd cluster && ksail cluster delete --force --kubeconfig "${kubeconfig}") || true; rm -rf "${work}"' EXIT

# With its own kubeconfig on every call, it can never touch another cluster.
k() { (cd cluster && ksail workload "$@" --kubeconfig "${kubeconfig}" --context kind-kturbine-paths); }

# Start a caller with a name, a namespace and a label, and keep its answers in a file of that name.
ask() {
  local state=''
  sed -e "s/NAME/$1/" -e "s/SPACE/$2/" -e "s|LABEL|$3|" caller.yaml >"${work}/$1.yaml"
  k apply -f "${work}/$1.yaml"
  for _ in $(seq 90); do
    state="$(k get pod "$1" -n "$2" -o 'jsonpath={.status.phase}')"
    case "${state}" in Succeeded | Failed) break ;; esac
    sleep 2
  done
  k logs "$1" -n "$2" | grep -E '^([0-9]{3} |end$)' >"${work}/$1"
  printf '== %s (%s)\n' "$1" "${state}"
  cat "${work}/$1"
  [[ "${state}" == Succeeded && "$(tail -n 1 "${work}/$1")" == end ]]
}

# The label of the engine's own Pods.
engine='app.kubernetes.io/name: kturbine'
# How many of its calls got an answer.
answered() { grep -vcE '^(000 |end$)' "${work}/$1" || true; }

kubectl kustomize "${root}/k8s/providers/hetzner/infrastructure" | yq '
  select((.kind == "CiliumNetworkPolicy" and
    ((.metadata.namespace == "kagent" and .metadata.name == "allow-kagent") or
     (.metadata.namespace == "kturbine" and .metadata.name == "allow-kturbine"))) or
    ((.kind == "CiliumNetworkPolicy" or .kind == "NetworkPolicy") and .metadata.namespace == "kturbine-checks"))' \
  >"${work}/policies.yaml"
# Production gives every namespace two more. One of them allows names, and the checks' own rule has to outrank it.
printf -- '---\n' >>"${work}/policies.yaml"
# test-namespace-defaults.sh proves that the policies generate exactly what this file holds.
yq 'select(.kind == "CiliumNetworkPolicy" and (.metadata.name == "default-deny" or .metadata.name == "allow-dns")) |
  .metadata = {"name": .metadata.name, "namespace": "kturbine-checks"}' \
  "${root}/scripts/tests/namespace-defaults/expected.yaml" >>"${work}/policies.yaml"
# The comment above the first expected object would count as an empty object.
yq -i 'select(.kind != null)' "${work}/policies.yaml"
found="$(yq -r '.kind + " " + .metadata.namespace + "/" + .metadata.name' "${work}/policies.yaml" | grep -v '^---$' | sort)"
[[ "${found}" == 'CiliumNetworkPolicy kagent/allow-kagent
CiliumNetworkPolicy kturbine-checks/allow-check
CiliumNetworkPolicy kturbine-checks/allow-dns
CiliumNetworkPolicy kturbine-checks/allow-fetch
CiliumNetworkPolicy kturbine-checks/default-deny
CiliumNetworkPolicy kturbine/allow-kturbine
NetworkPolicy kturbine-checks/default-deny' ]]
calls="$(yq -r 'select(.kind == "ConfigMap") | .data.calls' pods.yaml | grep -c .)"

(cd cluster && ksail cluster create --kubeconfig "${kubeconfig}")
for namespace in kagent kturbine kturbine-checks; do
  printf 'apiVersion: v1\nkind: Namespace\nmetadata:\n  name: %s\n---\n' "${namespace}"
done >"${work}/namespaces.yaml"
k apply -f "${work}/namespaces.yaml"
k apply -f "${PWD}/pods.yaml"
k wait --for=condition=Ready pod/controller -n kagent --timeout=180s
k wait --for=condition=Ready pod/engine -n kturbine --timeout=180s

address() { k get "$@" | grep -oE '^[0-9.]+$'; }
files="$(address pod engine -n kturbine -o 'jsonpath={.status.podIP}')"
kagent="$(address service kagent -n kagent -o 'jsonpath={.spec.clusterIP}')"
kubernetes="$(address service kubernetes -n default -o 'jsonpath={.spec.clusterIP}')"
server="$(address node kturbine-paths-control-plane -o 'jsonpath={.status.addresses[?(@.type=="InternalIP")].address}')"
sed -e "s/FILES/${files}/" -e "s/KAGENT/${kagent}/" -e "s/KUBERNETES/${kubernetes}/" -e "s/SERVER/${server}/" \
  check-calls.yaml >"${work}/check-calls.yaml"
k apply -f "${work}/check-calls.yaml"

# First without the policies: a call that fails now would prove nothing when it fails later. The server
# answers the path that climbs out with a redirect, so that one arrives too. In a new cluster the address of
# a service can need a moment, so this one is asked again until every call arrives.
arrived=0
for try in $(seq 6); do
  ask "open-${try}" kturbine "${engine}"
  arrived="$(grep -cE '^(200|301) ' "${work}/open-${try}" || true)"
  [[ "${arrived}" == "${calls}" ]] && break
  sleep 10
done
[[ "${arrived}" == "${calls}" ]]
for try in $(seq 6); do
  ask "check-open-${try}" kturbine-checks 'kturbine/step: check'
  arrived="$(answered "check-open-${try}")"
  [[ "${arrived}" == 7 ]] && break
  sleep 10
done
[[ "${arrived}" == 7 ]]

k apply -f "${work}/policies.yaml"
# New rules need a moment to reach the node.
sleep 20
ask ruled kturbine "${engine}"
[[ "$(grep '^200 ' "${work}/ruled")" == '200 POST /agents/agentic-engineer/kturbine-claude-low
200 POST /agents/agentic-engineer/kturbine-claude-medium
200 POST /agents/agentic-engineer/kturbine-claude-closed-low
200 POST /agents/agentic-engineer/kturbine-claude-closed-medium' ]]
# Cilium answers a path with an encoded slash with a redirect to the plain one, which it judges again.
# So that call never arrives either.
[[ "$(grep '^307 ' "${work}/ruled")" == '307 POST /agents/agentic-engineer/kturbine-claude-low%2F
307 POST /agents/agentic-engineer%2Fkturbine-claude-low' ]]
[[ "$(grep -c '^403 ' "${work}/ruled")" == "$((calls - 6))" ]]

# Another Pod of the engine's namespace reaches nothing in kagent.
ask stranger kturbine 'app.kubernetes.io/name: nobody'
[[ "$(grep -c '^000 ' "${work}/stranger")" == "${calls}" ]]

# A check gets its files. It reaches no other port of the engine, no kagent, no Kubernetes API, no server, no
# internet, and gets no answer to a name.
ask check kturbine-checks 'kturbine/step: check'
[[ "$(cat "${work}/check")" == '200 files
000 code
000 kagent
000 kubernetes
000 server
000 internet
000 name
end' ]]
# A Pod beside it without that label doesn't even get the files. It does get names, so the check's own rule is what
# stops them there.
ask beside kturbine-checks 'kturbine/step: none'
[[ "$(cat "${work}/beside")" == '000 files
000 code
000 kagent
000 kubernetes
000 server
000 internet
200 name
end' ]]
echo 'PASS: KTurbine reaches its own agents only, and a check reaches only its files'
