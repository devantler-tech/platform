#!/usr/bin/env bash
# Prove that a kagent run reaches only what it needs of kagent's controller.
#
# Runs reach the controller through Substrate's egress gateway. This renders what production applies
# and compares its network policies with the reviewed controller paths. The shared memory service
# has a separate, controller-only identity lookup. Cilium adds policies together, so every other
# policy must exclude Substrate's namespace, the runs' namespace and unrestricted sources.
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
  "endpointSelector": {"matchExpressions": [{"key": "k8s:storage.platform.devantler.tech/stream-recovery-run", "operator": "DoesNotExist"}]},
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
      "fromEndpoints": [{"matchLabels": {"k8s:io.kubernetes.pod.namespace": "crossplane-system", "pkg.crossplane.io/provider": "devantler-tech-provider-kagent"}}],
      "toPorts": [{
        "ports": [{"port": "8083", "protocol": "TCP"}],
        "rules": {"http": [{
          "method": "^POST$",
          "path": "^/kagent[.]api[.]v1[.]ScheduledRunService/ListScheduledRuns$"
        }]}
      }]
    },
    {
      "fromEndpoints": [{"matchLabels": {"k8s:io.kubernetes.pod.namespace": "kturbine", "app.kubernetes.io/name": "kturbine"}}],
      "toPorts": [{
        "ports": [{"port": "8083", "protocol": "TCP"}],
        "rules": {"http": [
          {"method": "^POST$", "path": "^/agents/agentic-engineer/kturbine-claude-low$"},
          {"method": "^POST$", "path": "^/agents/agentic-engineer/kturbine-claude-medium$"},
          {"method": "^POST$", "path": "^/agents/agentic-engineer/kturbine-claude-closed-low$"},
          {"method": "^POST$", "path": "^/agents/agentic-engineer/kturbine-claude-closed-medium$"}
        ]}
      }]
    },
    {
      "fromEndpoints": [{"matchLabels": {"k8s:io.kubernetes.pod.namespace": "private-mail", "app": "mail-replies"}}],
      "toPorts": [{
        "ports": [{"port": "8083", "protocol": "TCP"}],
        "rules": {"http": [{"method": "^POST$", "path": "^/agents/agentic-engineer/mail-reader$"}]}
      }]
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

# Keep the memory admission path independent of the permissions given to runs.
cat >"${work}/expected-memory.json" <<'EXPECTED_MEMORY'
{
  "endpointSelector": {"matchLabels": {"app.kubernetes.io/component": "controller"}},
  "ingress": [{
    "fromEndpoints": [{"matchLabels": {
      "k8s:io.kubernetes.pod.namespace": "agentic-engineer",
      "k8s:io.cilium.k8s.policy.serviceaccount": "portfolio-memory",
      "app.kubernetes.io/name": "portfolio-memory",
      "app.kubernetes.io/component": "private-agent-endpoint"
    }}],
    "toPorts": [{
      "ports": [{"port": "8083", "protocol": "TCP"}],
      "rules": {"http": [{
        "method": "^POST$",
        "path": "^/kagent[.]api[.]v1[.]AgentIdentityService/ResolveAgentIdentity$"
      }]}
    }]
  }]
}
EXPECTED_MEMORY
jq -s '[.[] | select(.kind == "CiliumNetworkPolicy" and .metadata.namespace == "kagent" and .metadata.name == "allow-portfolio-memory-controller-identity")]' \
  "${work}/policies.json" >"${work}/memory.json"
jq -e --slurpfile expected "${work}/expected-memory.json" \
  'length == 1 and .[0].apiVersion == "cilium.io/v2" and (.[0] | has("specs") | not) and .[0].spec == $expected[0]' \
  "${work}/memory.json" >/dev/null || fail "the memory identity policy must admit only the reviewed controller lookup"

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
  map(select(.kind != "CiliumNetworkPolicy" or .metadata.namespace != "kagent"
    or (.metadata.name | IN("allow-kagent", "allow-portfolio-memory-controller-identity") | not)))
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
