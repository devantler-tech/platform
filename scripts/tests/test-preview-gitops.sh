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
resources: [config-map.yaml, config-map-east.yaml]
YAML
cat >k8s/bases/shared/config-map.yaml <<'YAML'
apiVersion: v1
kind: ConfigMap
metadata: {name: settings, namespace: west}
data:
  common: first
  environment: ${environment}
YAML
sed -e 's/namespace: west/namespace: east/' -e 's/common: first/common: east-first/' \
  k8s/bases/shared/config-map.yaml >k8s/bases/shared/config-map-east.yaml
cat >k8s/providers/hetzner/apps/kustomization.yaml <<'YAML'
apiVersion: kustomize.config.k8s.io/v1beta1
kind: Kustomization
resources: [../../../bases/shared]
patches:
  - patch: |
      apiVersion: v1
      kind: ConfigMap
      metadata: {name: settings, namespace: west}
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
yq -o=json prod.yaml | jq -e '.stages["flux-system/apps"][] | select(.metadata.namespace == "west") | .data ==
  {common: "first", environment: "production", override: "production-value"}' >/dev/null
yq -o=json prod.yaml | jq -e '.stages["flux-system/health"][0].metadata.name == "probe"' >/dev/null
! grep -qE 'secret-before|annotation-secret' prod.yaml || exit 1

bash "$script_dir/preview-gitops.sh" local >local.yaml
yq -o=json local.yaml | jq -e '(.stages | keys) == ["flux-system/apps"] and
  .stages["flux-system/apps"][0].data.environment == "local"' >/dev/null

# Removing or adding a Flux stage passes an empty Kubernetes List to KSail
# for the missing side of the comparison. Assert the resource and redaction.
baseline="$(git rev-parse HEAD)"
sed 's/resources: \[apps.yaml, health.yaml\]/resources: [apps.yaml]/' \
  k8s/clusters/prod/kustomization.yaml >updated.yaml
mv updated.yaml k8s/clusters/prod/kustomization.yaml
git add -- k8s/clusters/prod/kustomization.yaml
git -c user.name=Fixture -c user.email=fixture@example.test -c commit.gpgSign=false \
  commit -qm remove-health-stage
no_health="$(git rev-parse HEAD)"
git switch --detach --quiet "$baseline"

status=0
bash "$script_dir/preview-gitops.sh" prod "$baseline" "$no_health" >removed-stage.diff || status=$?
test "$status" -eq 1
grep -qxF '## Secret system/probe (removed) [flux-system/health]' removed-stage.diff
status=0
bash "$script_dir/preview-gitops.sh" prod "$no_health" "$baseline" >added-stage.diff || status=$?
test "$status" -eq 1
grep -qxF '## Secret system/probe (added) [flux-system/health]' added-stage.diff
! grep -qE 'secret-before|annotation-secret' removed-stage.diff added-stage.diff || exit 1

sed 's/common: first/common: second/' k8s/bases/shared/config-map.yaml >updated.yaml
mv updated.yaml k8s/bases/shared/config-map.yaml
sed 's/common: east-first/common: east-second/' k8s/bases/shared/config-map-east.yaml >updated.yaml
mv updated.yaml k8s/bases/shared/config-map-east.yaml
sed 's/secret-before/secret-after/' k8s/providers/hetzner/health/secret.yaml >updated.yaml
mv updated.yaml k8s/providers/hetzner/health/secret.yaml
status=0
bash "$script_dir/preview-gitops.sh" prod HEAD >changes.diff || status=$?
test "$status" -eq 1
awk '/^## / { resource = $0 }
  /^\+.*"common": "second"/ { west = resource == "## ConfigMap west/settings (modified) [flux-system/apps]" }
  /^\+.*"common": "east-second"/ { east = resource == "## ConfigMap east/settings (modified) [flux-system/apps]" }
  /^Secret contents redacted\.$/ { secret = resource == "## Secret system/probe (modified) [flux-system/health]" }
  END { exit !(west && east && secret) }' changes.diff
! grep -qE 'secret-before|secret-after|annotation-secret' changes.diff || exit 1

git show HEAD:k8s/bases/shared/config-map.yaml >k8s/bases/shared/config-map.yaml
git show HEAD:k8s/bases/shared/config-map-east.yaml >k8s/bases/shared/config-map-east.yaml
status=0
bash "$script_dir/preview-gitops.sh" prod HEAD >secret-only.diff || status=$?
test "$status" -eq 1
test "$(cat secret-only.diff)" = "$(printf '%s\n\n%s\n' '## Secret system/probe (modified) [flux-system/health]' 'Secret contents redacted.')"

bash "$script_dir/preview-gitops.sh" prod HEAD HEAD >unchanged.diff
test ! -s unchanged.diff

cat >k8s/bases/shared/namespace.yaml <<'YAML'
apiVersion: v1
kind: Namespace
metadata: {name: preview-namespace}
YAML
sed 's/config-map-east.yaml/namespace.yaml/' k8s/bases/shared/kustomization.yaml >updated.yaml
mv updated.yaml k8s/bases/shared/kustomization.yaml
git show HEAD:k8s/providers/hetzner/health/secret.yaml >k8s/providers/hetzner/health/secret.yaml
status=0
bash "$script_dir/preview-gitops.sh" prod HEAD >add-remove.diff || status=$?
test "$status" -eq 1
awk '/^## / { resource = $0 }
  /^-.*"common": "east-first"/ { removed = resource == "## ConfigMap east/settings (removed) [flux-system/apps]" }
  /^\+.*"name": "preview-namespace"/ { added = resource == "## Namespace <unset>/preview-namespace (added) [flux-system/apps]" }
  END { exit !(removed && added) }' add-remove.diff

cat >k8s/providers/hetzner/health/secret.yaml <<'YAML'
apiVersion: example.test/v1
kind: ManifestBundle
metadata: {name: probe, namespace: system}
spec:
  object:
    apiVersion: v1
    kind: SecretList
    items:
      - metadata: {name: nested-probe, namespace: system}
        stringData: {key: nested-secret-value}
YAML
bash "$script_dir/preview-gitops.sh" prod >nested.yaml
yq -o=json nested.yaml | jq -e '.stages["flux-system/health"][0].spec.object.items[0].metadata.name == "nested-probe"' >/dev/null
status=0
bash "$script_dir/preview-gitops.sh" prod HEAD >nested.diff || status=$?
test "$status" -eq 1
grep -qF '## ManifestBundle system/probe [example.test] (added) [flux-system/health]' nested.diff
! grep -qE 'secret-before|annotation-secret|nested-secret-value' nested.yaml nested.diff || exit 1

# Fail the comparison after an earlier stage has produced changes.
mkdir bin
export PREVIEW_TEST_KSAIL
PREVIEW_TEST_KSAIL="$(command -v ksail)"
cat >bin/ksail <<'BASH'
#!/usr/bin/env bash
set -euo pipefail
if jq -e '.items[] | select(.kind == "ManifestBundle")' "${!#}" >/dev/null; then
  echo 'unexpected nested-secret-value' >&2
  exit 1
fi
exec "$PREVIEW_TEST_KSAIL" "$@"
BASH
chmod +x bin/ksail
status=0
PATH="$scratch/bin:$PATH" bash "$script_dir/preview-gitops.sh" prod HEAD >failed.diff 2>failed.err || status=$?
test "$status" -eq 2
test ! -s failed.diff
grep -qF "KSail could not compare stage 'flux-system/health'" failed.err
! grep -qF 'nested-secret-value' failed.err || exit 1

rm k8s/providers/hetzner/health/secret.yaml
status=0
bash "$script_dir/preview-gitops.sh" prod >incomplete.yaml 2>/dev/null || status=$?
test "$status" -eq 2
test ! -s incomplete.yaml
