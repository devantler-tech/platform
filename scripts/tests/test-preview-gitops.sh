#!/usr/bin/env bash
set -euo pipefail

script_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
scratch="$(mktemp -d)"
trap 'rm -rf "$scratch"' EXIT

cd "$scratch"
git init -q
mkdir -p k8s/{clusters/{prod,local},bases/shared,providers/hetzner/{apps,health}}

cat >k8s/clusters/prod/kustomization.yaml <<'YAML'
apiVersion: kustomize.config.k8s.io/v1beta1
kind: Kustomization
resources: [apps.yaml, health.yaml]
YAML
cat >k8s/clusters/prod/apps.yaml <<'YAML'
apiVersion: kustomize.toolkit.fluxcd.io/v1
kind: Kustomization
metadata: {name: apps, namespace: flux-system}
spec:
  path: providers/hetzner/apps
  postBuild:
    substitute: {environment: production}
YAML
sed 's/name: apps/name: health/; s@hetzner/apps@hetzner/health@' \
  k8s/clusters/prod/apps.yaml >k8s/clusters/prod/health.yaml
cat >k8s/clusters/local/kustomization.yaml <<'YAML'
apiVersion: kustomize.config.k8s.io/v1beta1
kind: Kustomization
resources: [apps.yaml]
YAML
sed 's@providers/hetzner/apps@bases/shared@; s/production/local/' \
  k8s/clusters/prod/apps.yaml >k8s/clusters/local/apps.yaml

cat >k8s/bases/shared/kustomization.yaml <<'YAML'
apiVersion: kustomize.config.k8s.io/v1beta1
kind: Kustomization
resources: [config-map.yaml]
YAML
cat >k8s/bases/shared/config-map.yaml <<'YAML'
apiVersion: v1
kind: ConfigMap
metadata: {name: settings}
data:
  common: first
  environment: ${environment}
YAML
cat >k8s/providers/hetzner/apps/kustomization.yaml <<'YAML'
apiVersion: kustomize.config.k8s.io/v1beta1
kind: Kustomization
resources: [../../../bases/shared]
patches:
  - patch: |
      apiVersion: v1
      kind: ConfigMap
      metadata: {name: settings}
      data:
        override: production-value
YAML
cat >k8s/providers/hetzner/health/kustomization.yaml <<'YAML'
apiVersion: kustomize.config.k8s.io/v1beta1
kind: Kustomization
resources: [secret.yaml]
YAML
cat >k8s/providers/hetzner/health/secret.yaml <<'YAML'
apiVersion: v1
kind: Secret
metadata:
  name: probe
  namespace: system
  annotations:
    kubectl.kubernetes.io/last-applied-configuration: 'annotation-secret'
stringData: {key: secret-before}
YAML

git add -- k8s
git -c user.name=Fixture -c user.email=fixture@example.test -c commit.gpgSign=false \
  commit -qm baseline

bash "$script_dir/preview-gitops.sh" prod >prod.yaml
yq -o=json prod.yaml | jq -e '.stages["flux-system/apps"][0].data ==
  {common: "first", environment: "production", override: "production-value"}' >/dev/null
yq -o=json prod.yaml | jq -e '.stages["flux-system/health"][0].metadata.name == "probe"' >/dev/null
! grep -qE 'secret-before|annotation-secret' prod.yaml || exit 1

bash "$script_dir/preview-gitops.sh" local >local.yaml
yq -o=json local.yaml | jq -e '(.stages | keys) == ["flux-system/apps"] and
  .stages["flux-system/apps"][0].data.environment == "local"' >/dev/null

sed 's/common: first/common: second/' k8s/bases/shared/config-map.yaml >updated.yaml
mv updated.yaml k8s/bases/shared/config-map.yaml
sed 's/secret-before/secret-after/' k8s/providers/hetzner/health/secret.yaml >updated.yaml
mv updated.yaml k8s/providers/hetzner/health/secret.yaml
status=0
bash "$script_dir/preview-gitops.sh" prod HEAD >changes.diff || status=$?
test "$status" -eq 1
grep -q '^+.*common: second' changes.diff
grep -q '^Secret content changed: flux-system/health/system/probe$' changes.diff
! grep -qE 'secret-before|secret-after|annotation-secret' changes.diff || exit 1

git show HEAD:k8s/bases/shared/config-map.yaml >k8s/bases/shared/config-map.yaml
status=0
bash "$script_dir/preview-gitops.sh" prod HEAD >secret-only.diff || status=$?
test "$status" -eq 1
test "$(cat secret-only.diff)" = 'Secret content changed: flux-system/health/system/probe'

bash "$script_dir/preview-gitops.sh" prod HEAD HEAD >unchanged.diff
test ! -s unchanged.diff

rm k8s/providers/hetzner/health/secret.yaml
status=0
bash "$script_dir/preview-gitops.sh" prod >incomplete.yaml 2>/dev/null || status=$?
test "$status" -eq 2
test ! -s incomplete.yaml
