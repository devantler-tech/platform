#!/usr/bin/env bash
# Prove that a kagent run reaches only what it needs of kagent's controller.
#
# Runs reach the controller through Substrate's egress gateway. This renders what production applies
# and compares its network policies with the reviewed rules. The isolated canary can verify its Actor
# identity and read scheduled executions. Cilium adds policies together, so the remaining policies
# must not admit traffic from Substrate's or the runs' namespace, or from everywhere.
set -euo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
# Print one failure reason and stop.
fail() {
  printf 'FAIL: kagent gateway paths: %s\n' "$1" >&2
  exit 1
}
for tool in jq kubectl yq; do
  command -v "${tool}" >/dev/null || fail "${tool} is required"
done
work="$(mktemp -d)"
trap 'rm -rf "${work}"' EXIT
for layer in infrastructure apps; do
  kubectl kustomize "${root}/k8s/providers/hetzner/${layer}" >"${work}/${layer}.yaml"
  yq -o=json -I=0 'select(.kind == "CiliumNetworkPolicy" or .kind == "CiliumClusterwideNetworkPolicy" or .kind == "NetworkPolicy")' \
    "${work}/${layer}.yaml" >>"${work}/policies.json"
done

# The reviewed policy, whole. A run needs its start-up bundle and its task's state, and nothing else.
cat >"${work}/expected.json" <<'EXPECTED'
{
  "endpointSelector": {},
  "ingress": [
    {"fromEndpoints": [{"matchLabels": {"k8s:io.kubernetes.pod.namespace": "kagent"}}]},
    {
      "fromEndpoints": [{"matchLabels": {"k8s:io.kubernetes.pod.namespace": "ate-system", "app": "atenet-egress"}}],
      "toPorts": [{
        "ports": [{"port": "8083", "protocol": "TCP"}],
        "rules": {"http": [{
          "method": "^POST$",
          "path": "^/kagent[.]runtime[.]v1[.](BootstrapService|TaskStoreService)/[A-Za-z]+$"
        }]}
      }]
    },
    {
      "fromEndpoints": [{"matchLabels": {"k8s:io.kubernetes.pod.namespace": "agentic-engineer", "app": "agentic-engineer-schedule"}}],
      "toPorts": [{"ports": [{"port": "8083", "protocol": "TCP"}]}]
    },
    {
      "fromEndpoints": [{"matchLabels": {"k8s:io.kubernetes.pod.namespace": "cnpg-system"}}],
      "toPorts": [{"ports": [{"port": "8000", "protocol": "TCP"}, {"port": "5432", "protocol": "TCP"}]}]
    }
  ],
  "egress": [
    {"toEndpoints": [{"matchLabels": {"k8s:io.kubernetes.pod.namespace": "kagent"}}]},
    {"toEndpoints": [{"matchLabels": {"k8s:io.kubernetes.pod.namespace": "ate-system"}}]},
    {"toEntities": ["kube-apiserver"]},
    {
      "toEndpoints": [{"matchLabels": {"k8s:io.kubernetes.pod.namespace": "kube-system", "k8s-app": "kube-dns"}}],
      "toPorts": [{"ports": [{"port": "53", "protocol": "UDP"}, {"port": "53", "protocol": "TCP"}]}]
    }
  ]
}
EXPECTED
jq -s '[.[] | select(.kind == "CiliumNetworkPolicy" and .metadata.namespace == "kagent" and .metadata.name == "allow-kagent")] | map(del(.spec.description))' \
  "${work}/policies.json" >"${work}/actual.json"
jq -e --slurpfile expected "${work}/expected.json" 'length == 1 and (.[0] | has("specs") | not) and .[0].spec == $expected[0]' "${work}/actual.json" >/dev/null ||
  fail "the policy is not the reviewed one: $(jq -c . "${work}/actual.json")"

# The dedicated canary proxy gets two read RPCs on the controller. Check the whole policy before
# counting it as reviewed below so an extra selector, path, port or rule fails the same guard.
cat >"${work}/canary.json" <<'EXPECTED_CANARY'
{
  "endpointSelector": {"matchLabels": {"app.kubernetes.io/component": "controller"}},
  "ingress": [{
    "fromEndpoints": [{
      "matchLabels": {
        "k8s:io.kubernetes.pod.namespace": "agentic-engineer",
        "k8s:io.cilium.k8s.policy.serviceaccount": "claude-api-canary",
        "app.kubernetes.io/name": "claude-api-canary",
        "app.kubernetes.io/component": "private-agent-endpoint"
      }
    }],
    "toPorts": [{
      "ports": [{"port": "8083", "protocol": "TCP"}],
      "rules": {"http": [
        {"method": "^POST$", "path": "^/kagent[.]api[.]v1[.]AgentIdentityService/ResolveAgentIdentity$"},
        {"method": "^POST$", "path": "^/kagent[.]api[.]v1[.]ScheduledRunService/ListScheduledRunExecutions$"}
      ]}
    }]
  }]
}
EXPECTED_CANARY
jq -se --slurpfile expected "${work}/canary.json" '
  map(select(.kind == "CiliumNetworkPolicy" and .metadata.namespace == "kagent" and
    .metadata.name == "allow-claude-canary-controller-reads")) |
  length == 1 and (.[0] | has("specs") | not) and .[0].spec == $expected[0]
' "${work}/policies.json" >/dev/null || fail 'the canary policy differs from the two reviewed read RPCs'

# The others that can reach this namespace's pods: its own, and the clusterwide ones that do not select
# another namespace. Each rule must name where it admits from, and that must not be Substrate's
# namespace, the runs' namespace, nodes' workloads, or everywhere. One evaluation over all of them, so
# an error in it fails the test instead of skipping a policy.
jq -s '
  def specs: [.spec] + (.specs // []) | map(select(. != null));
  def namespace: .endpointSelector.matchLabels["k8s:io.kubernetes.pod.namespace"] // "kagent";
  def names_source:
    (keys - ["fromEndpoints", "toPorts", "icmps", "authentication"] | length == 0)
    and (.fromEndpoints // [] | length > 0)
    and all(.fromEndpoints[]; (.matchLabels["k8s:io.kubernetes.pod.namespace"] // "everywhere")
      | IN("everywhere", "ate-system", "agentic-engineer") | not);
  map(select(.kind != "CiliumNetworkPolicy" or .metadata.namespace != "kagent" or
    (.metadata.name | IN("allow-kagent", "allow-claude-canary-controller-reads") | not)))
  | map(select(.metadata.namespace == "kagent"
      or (.kind == "CiliumClusterwideNetworkPolicy" and (specs | any(.[]; (has("nodeSelector") | not) and namespace == "kagent")))))
  | {
      own: (map(select(.metadata.namespace == "kagent")) | length),
      clusterwide: (map(select(.kind == "CiliumClusterwideNetworkPolicy")) | length),
      wrong: (map(select(.kind == "NetworkPolicy" or (specs | any(.[];
        (.ingress // []) | any(.[]; names_source | not))))) | map(.metadata.name))
    }' "${work}/policies.json" >"${work}/others.json"
jq -e '.own >= 1 and .clusterwide >= 1' "${work}/others.json" >/dev/null || fail "no other policy was examined: $(jq -c . "${work}/others.json")"
jq -e '.wrong == []' "${work}/others.json" >/dev/null || fail "another policy admits more into the namespace: $(jq -c .wrong "${work}/others.json")"
printf 'PASS: kagent gateway paths\n'
