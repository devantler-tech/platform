#!/usr/bin/env bash
set -euo pipefail

root_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
readonly root_dir
scratch="$(mktemp -d)"
readonly scratch
trap 'rm -rf "${scratch}"' EXIT

for tool in kubectl yq; do
  command -v "${tool}" >/dev/null || {
    printf '%s is required\n' "${tool}" >&2
    exit 1
  }
done

# Inspect the delivered custom resource, not just the overlay's patch. The
# operator copies these annotations to the Pod templates of its server and
# ClickHouse StatefulSets.
kubectl kustomize "${root_dir}/k8s/providers/hetzner/infrastructure" >"${scratch}/infrastructure.yaml"
yq -e '
  select(.kind == "Coroot" and .metadata.name == "coroot") |
  .spec.podAnnotations."platform.devantler.tech/vpa-recommendation-rollout" == "2026-12-25-coroot-fixed-memory-limit" and
  .spec.podAnnotations."secret.reloader.stakater.com/reload" == "coroot-db-app,coroot-mcp-agent" and
  .spec.replicas == 2 and
  .spec.resources.requests.memory == "1Gi" and
  .spec.resources.limits.memory == "4608Mi" and
  .spec.resources.limits.cpu == "4" and
  (.spec.env[] | select(.name == "GOMEMLIMIT") | .value) == "4096MiB" and
  .spec.clickhouse.podAnnotations."platform.devantler.tech/vpa-recommendation-rollout" == "2026-12-25-clickhouse-fixed-memory-limit" and
  .spec.clickhouse.replicas == 2 and
  .spec.clickhouse.resources.requests.memory == "512Mi" and
  .spec.clickhouse.resources.limits.memory == "2560Mi" and
  (.spec.clickhouse.keeper.podAnnotations | has("platform.devantler.tech/vpa-recommendation-rollout") | not) and
  (.spec.prometheus.podAnnotations | has("platform.devantler.tech/vpa-recommendation-rollout") | not)
' "${scratch}/infrastructure.yaml" >/dev/null || {
  printf 'FAIL: refresh only the Coroot servers and ClickHouse with their fixed memory limits and credential reloads\n' >&2
  exit 1
}

for budget in coroot-coroot coroot-clickhouse; do
  budget="${budget}" yq -e '
    select(.kind == "PodDisruptionBudget" and .metadata.name == strenv(budget)) |
    .spec.maxUnavailable == 1 and (.spec | has("minAvailable") | not)
  ' "${scratch}/infrastructure.yaml" >/dev/null || {
    printf 'FAIL: %s must allow only one replica down at a time\n' "${budget}" >&2
    exit 1
  }
done
# The StatefulSet VPA is admission-time only (Initial), so the refresh annotation
# above, not an eviction, is what applies a new recommendation.
yq -e '.spec.generate[0].expression' \
  "${root_dir}/k8s/bases/infrastructure/cluster-policies/best-practices/auto-vpa-statefulset.yaml" |
  grep -F '"updatePolicy": dyn({"updateMode": "Initial"})' >/dev/null || {
  printf 'FAIL: the generated StatefulSet VPA must apply recommendations only at admission\n' >&2
  exit 1
}

printf 'PASS: the Coroot servers and ClickHouse receive fixed memory limits through an HA-preserving rollout\n'
