#!/usr/bin/env bash
set -euo pipefail

dir=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
context=$1
case "$context" in
  kind-platform-testkube | kind-webapp-*) ;;
  *) exit 2 ;;
esac
test -s "${KUBECONFIG:-}"
test "$(kubectl --kubeconfig "$KUBECONFIG" config current-context)" = "$context"

release=(helm upgrade --install testkube
  oci://us-east1-docker.pkg.dev/testkube-cloud-372110/testkube/testkube@sha256:f514a88d4bdc157871912e36df300f080cd4587175d51382f111f6973acb7e7d
  --kubeconfig "$KUBECONFIG" --kube-context "$context"
  --namespace testkube --create-namespace --wait --timeout 5m
  --values "$dir/runner-values.yaml")

# Wait for the chart's authenticated PostgreSQL readiness probe before Testkube
# starts. The API only attempts its schema migrations once at startup.
"${release[@]}" --set testkube-api.replicaCount=0 --no-hooks
"${release[@]}"
