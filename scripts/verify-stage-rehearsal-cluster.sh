#!/usr/bin/env bash
set -euo pipefail

if [[ $# != 2 || ! ${GITHUB_RUN_ID:-} =~ ^[1-9][0-9]{0,14}$ ||
  ! ${GITHUB_RUN_ATTEMPT:-} =~ ^[1-9][0-9]{0,5}$ || ! $2 =~ ^(upgrade|fresh)$ ]]; then
  echo 'Usage: verify-stage-rehearsal-cluster.sh <work directory> <upgrade|fresh>' >&2
  exit 1
fi

cluster_name="stage-recovery-$GITHUB_RUN_ID-$GITHUB_RUN_ATTEMPT-$2"
context="admin@$cluster_name"
work_dir=$(cd -- "$1" && pwd -P)
runner_temp=$(cd -- "${RUNNER_TEMP:?RUNNER_TEMP must name the private runner temp directory}" && pwd -P)
if [[ $(dirname -- "$work_dir") != "$runner_temp" || ${work_dir##*/} != "$cluster_name".???????? ||
! -f "$work_dir/kubeconfig.yaml" || -L "$work_dir/kubeconfig.yaml" ]]; then
  echo 'The Stage kubeconfig is outside this rehearsal workspace or is missing.' >&2
  exit 1
fi

: "${HCLOUD_TOKEN:?The protected Stage cloud credential is required}"

# Use the Stage project to prove the expected server owns the Kubernetes endpoint
# before contacting that endpoint. The token stays out of argv and the cloud
# inventory stays out of logs.
servers=$(
  printf 'Authorization: Bearer %s\n' "$HCLOUD_TOKEN" |
    curl --disable --fail --no-progress-meter --proto '=https' --proto-default https \
      --connect-timeout 5 --max-time 12 --retry 2 --retry-max-time 30 --header @- \
      "api.hetzner.cloud/v1/servers?per_page=5&label_selector=ksail.owned%3Dtrue%2Cksail.cluster.name%3D$cluster_name" |
    jq -ce --arg cluster "$cluster_name" '
      .servers | arrays | select(length == 4 and (map(.id) | unique | length) == 4) |
      select(all(.[]; .status == "running"
        and (.id | type == "number" and . > 0 and floor == .)
        and .labels["ksail.owned"] == "true"
        and .labels["ksail.cluster.name"] == $cluster
        and (.labels["hcloud/node-group"] // "") == ""
        and .name == ($cluster + "-" + .labels["ksail.node.type"] + "-" + .labels["ksail.node.index"])
        and (.private_net | type == "array" and length == 1))) |
      select(([.[] | .labels["ksail.node.type"] + "/" + .labels["ksail.node.index"]] | sort) ==
        ["control-plane/1", "worker/1", "worker/2", "worker/3"]) |
      map({name, providerID: ("hcloud://" + (.id | tostring)),
        internalIP: .private_net[0].ip, role: .labels["ksail.node.type"],
        endpoint: (if .public_net.ipv4.blocked == false then .public_net.ipv4.ip else null end)})
    '
) || {
  echo 'Stage provider ownership is incomplete or ambiguous.' >&2
  exit 1
}
unset HCLOUD_TOKEN

endpoint=$(jq -er '.[] | select(.role == "control-plane") | .endpoint |
  strings | select(test("^[0-9]{1,3}(\\.[0-9]{1,3}){3}$")) | "https://\(.):6443"' <<<"$servers")

kube=(kubectl --kubeconfig "$work_dir/kubeconfig.yaml" --context "$context" --request-timeout=15s)
if ! "${kube[@]}" config view -o json | jq -e --arg context "$context" --arg server "$endpoint" '
  ."current-context" == $context and (.contexts | length == 1)
  and .contexts[0].name == $context and (.clusters | length == 1) and (.users | length == 1)
  and .contexts[0].context.cluster == .clusters[0].name and .contexts[0].context.user == .users[0].name
  and .clusters[0].cluster.server == $server and (.clusters[0].cluster | has("proxy-url") | not)
  and (.clusters[0].cluster["insecure-skip-tls-verify"] // false | not)
  and (.users[0].user | (has("exec") or has("auth-provider")) | not)
' >/dev/null; then
  echo 'The Kubernetes endpoint does not match the owned Stage control plane.' >&2
  exit 1
fi

nodes=$("${kube[@]}" get nodes -o json)
if ! jq -e --argjson servers "$servers" '
  (.items | arrays) as $nodes |
  ($nodes | length == 4 and (map(.metadata.uid) | unique | length) == 4) and
  all($servers[]; . as $server |
    [$nodes[] | select(
      .metadata.name == $server.name
      and (.metadata.uid | strings | length > 0)
      and .spec.providerID == $server.providerID
      and (.status.addresses | map(select(.type == "InternalIP").address)) == [$server.internalIP]
      and (.status.conditions | map(select(.type == "Ready").status)) == ["True"]
      and (.metadata.labels | has("node-role.kubernetes.io/control-plane")) == ($server.role == "control-plane")
    )] | length == 1
  )
' <<<"$nodes" >/dev/null; then
  echo 'Stage Kubernetes node identity is incomplete or ambiguous.' >&2
  exit 1
fi

cluster_uid=$("${kube[@]}" get namespace kube-system -o json | jq -er '
  .metadata.uid | strings | select(test("^[a-f0-9-]{36}$"))
')
jq -n --arg name "$cluster_name" --arg uid "$cluster_uid" '{name: $name, kubeSystemUID: $uid}'
