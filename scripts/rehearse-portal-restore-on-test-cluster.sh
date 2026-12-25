#!/usr/bin/env bash
# Run the paired portal restore against a throwaway cluster inside this runner,
# while busy programs compete for its processors. It uses the real program and
# images with fictional data, needs no secret and cannot reach production.
#
# It stops before the removal replay, which reads the protected journal.
set -euo pipefail
umask 077

[[ ${GITHUB_ACTIONS:-} == true && ${RUNNER_TEMP:-} == /* && ${GITHUB_RUN_ID:-} =~ ^[0-9]+$ ]] || {
  printf '%s\n' 'Run this only inside a GitHub Actions runner.' >&2
  exit 2
}

readonly cluster=portal-rehearsal
readonly controllers=k8s/bases/infrastructure/controllers
readonly work="$RUNNER_TEMP"
readonly verifier="$work/verify-paired-fixture"
# The program only ever sees the cluster created here.
export HOME="$work/home" DOCKER_CONFIG="$work/registry"
export KUBECONFIG="$HOME/.kube/config"
mkdir -p "$HOME/.kube" "$DOCKER_CONFIG"
export PORTAL_RESTORE_CONFIRM=verify-portal-db-restore
export PORTAL_PAIRED_POSTGRES_IMAGE=ghcr.io/cloudnative-pg/postgresql:18.7-system-trixie
# The program accepts only the protected workflow's invocation.
export GITHUB_EVENT_NAME=workflow_dispatch GITHUB_REF=refs/heads/main GITHUB_RUN_ATTEMPT=1

report() {
  local rc=$?
  if ((rc != 0)); then
    kubectl get pods -A -o wide || true
    kubectl get events -n "portal-recovery-$GITHUB_RUN_ID" --sort-by=.lastTimestamp | tail -60 || true
    kubectl get ciliumnetworkpolicies,networkpolicies -A || true
    kubectl get clusters.postgresql.cnpg.io -A -o wide || true
    kubectl -n cnpg-system logs deployment/cloudnative-pg --tail=8 | cut -c1-400 || true
  fi
  kind delete cluster --name "$cluster" >/dev/null 2>&1 || true
  exit "$rc"
}
trap report EXIT

step() {
  local name=$1 began=$SECONDS
  shift
  printf '==> %s\n' "$name"
  "$@"
  printf '    done in %ss\n' "$((SECONDS - began))"
}

# Install a controller from the chart version this repository deploys.
install_controller() {
  local name=$1 namespace=$2 url version
  shift 2
  url=$(yq '.spec.url' "$controllers/$name/helm-repository.yaml")
  version=$(yq '.spec.chart.spec.version' "$controllers/$name/helm-release.yaml")
  helm install "$name" "$name" --repo "$url" --version "$version" --namespace "$namespace" --create-namespace \
    --wait --timeout 6m "$@" >/dev/null
}

start_cluster() {
  kind create cluster --name "$cluster" --kubeconfig "$KUBECONFIG" --config - <<YAML
kind: Cluster
apiVersion: kind.x-k8s.io/v1alpha4
networking:
  disableDefaultCNI: true
  kubeProxyMode: none
nodes:
  - role: control-plane
    labels:
      platform.devantler.tech/baseline-worker: "true"
YAML
  # The program names its cluster "admin@prod". Only this file, inside this
  # runner, gives the throwaway cluster that name, and only on this machine.
  [[ $(kubectl config view --minify -o 'jsonpath={.clusters[0].cluster.server}') == https://127.0.0.1:* ]]
  kubectl config rename-context "kind-$cluster" admin@prod
  install_controller cilium kube-system \
    --set kubeProxyReplacement=true --set "k8sServiceHost=$cluster-control-plane" --set k8sServicePort=6443 \
    --set ipam.mode=kubernetes --set operator.replicas=1 --set hubble.enabled=true
  kubectl wait --for=condition=Ready node --all --timeout=3m
  # The restore uses this storage class; the runner's own disk stands in for it.
  kubectl -n local-path-storage set env deployment/local-path-provisioner PROVISIONER_NAME=csi.hetzner.cloud
  kubectl -n local-path-storage rollout status deployment/local-path-provisioner --timeout=3m
  kubectl create -f - <<YAML
apiVersion: storage.k8s.io/v1
kind: StorageClass
metadata:
  name: hcloud
provisioner: csi.hetzner.cloud
reclaimPolicy: Delete
volumeBindingMode: WaitForFirstConsumer
---
apiVersion: scheduling.k8s.io/v1
kind: PriorityClass
metadata:
  name: hcloud-volume-workload
value: 1000
YAML
  install_controller cloudnative-pg cnpg-system
  yq '.spec.values | {"admissionController": {"rbac": .admissionController.rbac}, "backgroundController": {"rbac": .backgroundController.rbac}}' \
    "$controllers/kyverno/helm-release.yaml" >"$work/kyverno.yaml"
  install_controller kyverno kyverno --values "$work/kyverno.yaml"
  # Every namespace gets the platform's own default network rules. The
  # controllers above bring no rules of their own here, so they are left out.
  yq '.spec.rules[].exclude.any[0].resources.names += ["cnpg-system", "kyverno", "local-path-storage", "default"]' \
    k8s/bases/infrastructure/cluster-policies/best-practices/add-default-deny.yaml | kubectl apply -f -
  kubectl wait --for=condition=Ready clusterpolicy/add-default-deny --timeout=2m
}

# Twice as many endless loops as processors, with twenty times the provider's
# reserved share: each restored service keeps little more than it reserves.
start_competition() {
  kubectl create deployment busy --image=docker.io/library/busybox:1.37.0 --replicas=1 -- \
    sh -c "i=0; while [ \$i -lt $((2 * $(nproc))) ]; do (while :; do :; done) & i=\$((i+1)); done; wait"
  kubectl set resources deployment/busy --requests=cpu=2
  kubectl rollout status deployment/busy --timeout=3m
}

prepare_source() {
  CGO_ENABLED=0 go build -o "$verifier" ./scripts/verify-portal-db-restore
  "$verifier" --verify-paired-publication >"$work/paired-publication.json"
  ./scripts/prepare-paired-portal-restore-source.sh
}

restore_databases() {
  PORTAL_PAIRED_NAMESPACE_MARKER=$(openssl rand -hex 32)
  export PORTAL_PAIRED_NAMESPACE_MARKER
  "$verifier" --create-paired-namespace >"$work/paired-namespace.json"
  PORTAL_PAIRED_NAMESPACE_UID=$(jq -er .namespaceUid "$work/paired-namespace.json")
  export PORTAL_PAIRED_NAMESPACE_UID
  "$verifier" --install-paired-hold >"$work/paired-hold.json"
  "$verifier" --create-paired-fixture-databases <"$work/paired-hold.json" >"$work/paired-authority.json"
}

import_archives() {
  "$verifier" --stage-paired-fixture-import <"$work/paired-authority.json" >"$work/import.json"
}
start_identity() { "$verifier" --start-paired-fixture-identity <"$work/import.json" >"$work/identity.json"; }
start_guard() {
  jq -n --slurpfile i "$work/import.json" --slurpfile d "$work/identity.json" \
    '{import: $i[0], identity: $d[0]}' >"$work/identity-input.json"
  "$verifier" --start-paired-fixture-guard <"$work/identity-input.json" >"$work/guard.json"
}
start_broker() { "$verifier" --start-paired-fixture-broker <"$work/identity-input.json" >"$work/broker.json"; }
start_portal() {
  jq -n --slurpfile i "$work/import.json" --slurpfile b "$work/broker.json" '{import: $i[0], broker: $b[0]}' |
    "$verifier" --start-paired-fixture-portal >"$work/portal.json"
}
start_gateway() {
  jq -n --slurpfile i "$work/import.json" --slurpfile p "$work/portal.json" '{import: $i[0], portal: $p[0]}' |
    "$verifier" --start-paired-fixture-gateway >"$work/gateway.json"
}
observe_denials() {
  jq -n --slurpfile imported "$work/import.json" --slurpfile identity "$work/identity.json" \
    --slurpfile broker "$work/broker.json" --slurpfile gateway "$work/gateway.json" \
    '{import: $imported[0], identity: $identity[0], broker: $broker[0], gateway: $gateway[0]}' |
    "$verifier" --verify-paired-fixture-entry-hold >"$work/entry-hold.json"
  jq -e ".fixtureIngressDenied == true" "$work/entry-hold.json" >/dev/null
}

# Three failed checks take a service out of use. Refused connections are normal
# while it starts, but three timeouts mean the check itself is too slow.
health_check_failures() {
  local failures
  failures=$(kubectl get events -n "portal-recovery-$GITHUB_RUN_ID" --field-selector reason=Unhealthy -o json |
    jq -r '.items[] | "\(.count // 1) \(.involvedObject.name): \(.message)"')
  printf '%s\n' "$failures"
  if awk 'tolower($0) ~ /timed out|timeout|deadline exceeded/ && $1 >= 3 { slow = 1 } END { exit !slow }' <<<"$failures"; then
    printf '%s\n' 'A health check is too slow for busy processors.' >&2
    return 1
  fi
}

step 'Prepare both fictional backups' prepare_source
step 'Start the throwaway cluster' start_cluster
step 'Restore both private databases' restore_databases
step 'Import both archives' import_archives
step 'Keep the processors busy' start_competition
step 'Start the sign-in provider' start_identity
step 'Start the customer grant guard' start_guard
step 'Start the sign-in broker' start_broker
step 'Start the portal' start_portal
step 'Start the gateway' start_gateway
step 'Observe denied connections' observe_denials
step 'Show every failed health check' health_check_failures
step 'Clean up as the rehearsal does' "$verifier" --cleanup-paired
printf '%s\n' 'PORTAL_RESTORE_TEST_CLUSTER=PASSED'
