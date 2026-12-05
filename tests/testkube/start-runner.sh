#!/usr/bin/env bash
set -euo pipefail

runner_dir=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)

ksail project init --distribution Vanilla --provider Docker --gitops-engine None \
  --name platform-testkube --context "$KUBE_CONTEXT" --kubeconfig "$KUBECONFIG" \
  --no-devcontainer --output "$(dirname "$KSAIL_CONFIG")"
ksail --config "$KSAIL_CONFIG" cluster create --context "$KUBE_CONTEXT" --kubeconfig "$KUBECONFIG"

helm upgrade --install testkube \
  oci://us-east1-docker.pkg.dev/testkube-cloud-372110/testkube/testkube@sha256:f514a88d4bdc157871912e36df300f080cd4587175d51382f111f6973acb7e7d \
  --kubeconfig "$KUBECONFIG" --kube-context "$KUBE_CONTEXT" \
  --namespace testkube --create-namespace --wait --timeout 5m \
  --values "$runner_dir/runner-values.yaml"
