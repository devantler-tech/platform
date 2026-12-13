#!/usr/bin/env bash
# Every configured cluster must be rendered with the enforcing policy.
set -euo pipefail

root=$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)
scratch=$(mktemp -d "${TMPDIR:-/tmp}/platform-workload-test.XXXXXXXX")
trap 'rm -rf -- "$scratch"' EXIT

cd "$scratch"
policy=k8s/bases/infrastructure/cluster-policies/best-practices/disallow-floating-image-tags.yaml
mkdir -p scripts "$(dirname "$policy")" k8s/clusters/{base,local,prod} k8s/apps/{local,prod}
cp "$root/scripts/validate-workload-overlays.sh" scripts/
cp "$root/$policy" "$policy"

real_ksail=$(command -v ksail)
export PLATFORM_TEST_KSAIL_BINARY="$real_ksail"
export PLATFORM_TEST_KSAIL_ARGUMENTS="$scratch/ksail-args.log"
mkdir bin
cat >bin/ksail <<'BASH'
#!/usr/bin/env bash
set -euo pipefail
printf '%s\n' "$@" >>"$PLATFORM_TEST_KSAIL_ARGUMENTS"
exec "$PLATFORM_TEST_KSAIL_BINARY" "$@"
BASH
chmod 700 bin/ksail
export PATH="$scratch/bin:$PATH"

cat >ksail.yaml <<'YAML'
apiVersion: ksail.io/v1alpha1
kind: Cluster
metadata:
  name: validation
spec:
  cluster:
    gitOpsEngine: Flux
    policyEngine: Kyverno
  workload:
    sourceDirectory: k8s
    kustomizationFile: clusters/local
YAML
# Exercise explicit offline policy selection with admission disabled in the production fixture.
yq '.spec.workload.kustomizationFile = "clusters/prod" | .spec.cluster.policyEngine = "None"' \
  ksail.yaml >ksail.prod.yaml
for overlay in local prod; do
  cat >"k8s/clusters/$overlay/kustomization.yaml" <<'YAML'
apiVersion: kustomize.config.k8s.io/v1beta1
kind: Kustomization
resources:
  - apps.yaml
YAML
  cat >"k8s/clusters/$overlay/apps.yaml" <<YAML
apiVersion: kustomize.toolkit.fluxcd.io/v1
kind: Kustomization
metadata:
  name: $overlay-apps
  namespace: flux-system
spec:
  interval: 1h
  path: ./apps/$overlay
  prune: true
  sourceRef:
    kind: OCIRepository
    name: flux-system
YAML
  cat >"k8s/apps/$overlay/kustomization.yaml" <<'YAML'
apiVersion: kustomize.config.k8s.io/v1beta1
kind: Kustomization
resources:
  - controller.yaml
YAML
  cat >"k8s/apps/$overlay/controller.yaml" <<'YAML'
apiVersion: v1
kind: ReplicationController
metadata:
  name: web
spec:
  selector:
    app: web
  template:
    metadata:
      labels:
        app: web
    spec:
      containers:
        - name: nginx
          image: nginx:1.27.0
YAML
done

if ! bash scripts/validate-workload-overlays.sh >pinned.log 2>&1; then
  cat pinned.log >&2
  exit 1
fi
if [[ $(grep -cFx -- '--kyverno-policies=true' "$PLATFORM_TEST_KSAIL_ARGUMENTS" || true) != 2 ]]; then
  echo 'CI must explicitly enable Kyverno for both overlays.' >&2
  exit 1
fi
cmp -s "$root/$policy" "$policy"
if compgen -G 'k8s/ci-image-policy.*' >/dev/null; then
  echo 'Temporary policy was retained after successful validation.' >&2
  exit 1
fi

mkdir k8s/clusters/new
touch k8s/clusters/new/Kustomization
if bash scripts/validate-workload-overlays.sh >uncovered.log 2>&1; then
  echo 'An overlay without a KSail configuration was accepted.' >&2
  exit 1
fi
grep -qF 'KSail configurations must cover every Flux overlay once.' uncovered.log
grep -qF 'clusters/new' uncovered.log
rm -r k8s/clusters/new

# Refuse a floating image introduced by Flux even though the authored image is pinned.
yq -i '.spec.images = [{"name":"nginx","newTag":"latest"}]' k8s/clusters/prod/apps.yaml
if bash scripts/validate-workload-overlays.sh >floating.log 2>&1; then
  echo 'A floating image introduced by the Flux overlay was accepted.' >&2
  exit 1
fi
if ! grep -F 'policy "ci-disallow-floating-image-tags" failed for ReplicationController/web' floating.log |
  grep -F 'nginx:latest' >/dev/null; then
  cat floating.log >&2
  exit 1
fi
yq -i '.resources = []' k8s/clusters/prod/kustomization.yaml
rm -r k8s/apps/prod
if bash scripts/validate-workload-overlays.sh >empty.log 2>&1; then
  echo 'An empty production Flux overlay was accepted.' >&2
  exit 1
fi
if ! grep -qF 'configured Flux overlay "clusters/prod" has no reachable workload images' empty.log; then
  cat empty.log >&2
  exit 1
fi
if compgen -G 'k8s/ci-image-policy.*' >/dev/null; then
  echo 'Temporary policy was retained after failed validation.' >&2
  exit 1
fi
echo 'Workload overlay validation tests passed.'
