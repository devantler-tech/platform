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
export PLATFORM_TEST_KSAIL_FAILURES="$scratch/ksail-failures.txt"
export PLATFORM_TEST_SLEEPS="$scratch/sleeps.log"
mkdir bin
cat >bin/ksail <<'BASH'
#!/usr/bin/env bash
set -euo pipefail
printf '%s\n' "$@" >>"$PLATFORM_TEST_KSAIL_ARGUMENTS"
# Each line left in this file makes one run fail with that message.
if [[ -s $PLATFORM_TEST_KSAIL_FAILURES ]]; then
  head -n 1 "$PLATFORM_TEST_KSAIL_FAILURES" >&2
  sed '1d' "$PLATFORM_TEST_KSAIL_FAILURES" >"$PLATFORM_TEST_KSAIL_FAILURES.next"
  mv "$PLATFORM_TEST_KSAIL_FAILURES.next" "$PLATFORM_TEST_KSAIL_FAILURES"
  exit 1
fi
# The retry cases must not depend on the network.
[[ -z ${PLATFORM_TEST_KSAIL_OFFLINE:-} ]] || exit 0
exec "$PLATFORM_TEST_KSAIL_BINARY" "$@"
BASH
mkdir no-wait
cat >no-wait/sleep <<'BASH'
#!/usr/bin/env bash
printf '%s\n' "$1" >>"$PLATFORM_TEST_SLEEPS"
BASH
chmod 700 bin/ksail no-wait/sleep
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
# A refused download may repeat a run here too, so compare the runs instead of expecting two.
runs=$(grep -cFx -- '--config' "$PLATFORM_TEST_KSAIL_ARGUMENTS" || true)
if [[ $(grep -cFx -- '--kyverno-policies=true' "$PLATFORM_TEST_KSAIL_ARGUMENTS" || true) != "$runs" ]] ||
  ! grep -qFx ksail.yaml "$PLATFORM_TEST_KSAIL_ARGUMENTS" ||
  ! grep -qFx ksail.prod.yaml "$PLATFORM_TEST_KSAIL_ARGUMENTS"; then
  echo 'CI must explicitly enable Kyverno for both overlays.' >&2
  exit 1
fi
cmp -s "$root/$policy" "$policy"
if compgen -G 'k8s/ci-image-policy.*' >/dev/null; then
  echo 'Temporary policy was retained after successful validation.' >&2
  exit 1
fi

# A schema download that failed after KSail's own attempts says nothing about the manifests, so
# the run is repeated. Any other failure, and one that lasts, must still fail with its own message.
schema=https://raw.githubusercontent.com/datreeio/CRDs-catalog/main/example.io/widget_v1.json
refused="validation failed: Widget/web: failed downloading schema at $schema: Get \"$schema\": GET $schema giving up after 3 attempt(s)"
expect_runs() {
  local name=$1 want_status=$2 want_runs=$3 want_sleeps=$4 status=0
  : >"$PLATFORM_TEST_KSAIL_ARGUMENTS"
  : >"$PLATFORM_TEST_SLEEPS"
  PLATFORM_TEST_KSAIL_OFFLINE=1 PATH="$scratch/no-wait:$PATH" \
    bash scripts/validate-workload-overlays.sh >"$name.log" 2>&1 || status=$?
  local runs sleeps
  runs=$(grep -cFx -- '--require-flux-workloads' "$PLATFORM_TEST_KSAIL_ARGUMENTS" || true)
  sleeps=$(paste -sd ' ' - <"$PLATFORM_TEST_SLEEPS")
  if [[ $status != "$want_status" || $runs != "$want_runs" || $sleeps != "$want_sleeps" ]]; then
    printf '%s: exit %s, %s runs, waits "%s"; want exit %s, %s runs, waits "%s".\n' \
      "$name" "$status" "$runs" "$sleeps" "$want_status" "$want_runs" "$want_sleeps" >&2
    cat "$name.log" >&2
    exit 1
  fi
  if compgen -G 'k8s/ci-image-policy.*' >/dev/null; then
    echo "$name: temporary policy was retained." >&2
    exit 1
  fi
}
printf '%s\n' "$refused" >"$PLATFORM_TEST_KSAIL_FAILURES"
expect_runs one-refused-download 0 3 '15'
printf '%s\n' "$refused" "$refused" "$refused" >"$PLATFORM_TEST_KSAIL_FAILURES"
expect_runs lasting-refused-download 1 3 '15 30'
grep -qF "$refused" lasting-refused-download.log
for permanent in 'validation failed: Widget/web: spec.size is required' \
  "validation failed: Widget/web: failed downloading schema at $schema: HTTP 403"; do
  printf '%s\n' "$permanent" >"$PLATFORM_TEST_KSAIL_FAILURES"
  expect_runs permanent-failure 1 1 ''
  grep -qF "$permanent" permanent-failure.log
done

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
