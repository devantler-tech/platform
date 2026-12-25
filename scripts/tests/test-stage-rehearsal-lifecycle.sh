#!/usr/bin/env bash
set -euo pipefail

cd "$(dirname "${BASH_SOURCE[0]}")/../.."
scratch=$(mktemp -d)
trap 'rm -rf -- "$scratch"' EXIT

export GITHUB_ACTIONS=true GITHUB_EVENT_NAME=workflow_dispatch GITHUB_REPOSITORY=devantler-tech/platform
export GITHUB_REF=refs/heads/main GITHUB_REF_PROTECTED=true GITHUB_RUN_ATTEMPT=1 GITHUB_ACTOR_ID=26203420
export GITHUB_WORKFLOW_REF=devantler-tech/platform/.github/workflows/rehearse-stage-infrastructure.yaml@refs/heads/main
export RUNNER_ENVIRONMENT=github-hosted GITHUB_RUN_ID=12345678 RUNNER_TEMP="$scratch"
export GITHUB_OUTPUT="$scratch/outputs" HCLOUD_TOKEN=offline-test
export STAGE_NAME=stage-recovery-12345678-1-fresh
touch "$GITHUB_OUTPUT"
mkdir "$scratch/bin"
export PATH="$scratch/bin:$PATH"

cat >"$scratch/bin/curl" <<'EOF'
#!/usr/bin/env bash
set -euo pipefail
if [[ "$*" == *one.one.one.one* ]]; then echo ip=203.0.113.1; exit 0; fi
read -r header
[[ "$header" == 'Authorization: Bearer offline-test' ]]
resource=${*: -1}
resource=${resource#api.hetzner.cloud/v1/}
printf 'api %s\n' "$resource" >>"$RUNNER_TEMP/calls"
case "$resource" in
  'servers?per_page=1')
    if [[ ${FIXTURE_MODE:-} == occupied ]]; then
      echo '{"servers":[{"id":99}]}'
    else
      echo '{"servers":[]}'
    fi
    ;;
  "networks?name=$STAGE_NAME-network&per_page=2")
    owner=$STAGE_NAME
    if [[ ${FIXTURE_MODE:-} == foreign-network ]]; then owner=foreign; fi
    jq -n --arg name "$STAGE_NAME-network" --arg owner "$owner" '
      {networks:[{id:10,name:$name,labels:{"ksail.owned":"true","ksail.cluster.name":$owner}}]}'
    ;;
  'images?label_selector=ksail.io%2Fcluster%3D'*)
    if [[ ${FIXTURE_MODE:-} == foreign-builder ]]; then
      echo '{"images":[{"id":99,"type":"snapshot","labels":{"ksail.io/cluster":"foreign"}}]}'
    else
      jq -n --arg cluster "$STAGE_NAME" '
        {images:[{id:42,type:"snapshot",labels:{
          "ksail.io/cluster":$cluster,"apricote.de/created-by":"hcloud-upload-image"
        }}]}'
    fi
    ;;
  'images/42') [[ "$*" == *'--request DELETE'* ]]; echo '{}' ;;
  *'?'*) jq -n --arg key "${resource%%\?*}" '{($key): []}' ;;
  *) exit 5 ;;
esac
EOF

cat >"$scratch/bin/timeout" <<'EOF'
#!/usr/bin/env bash
set -euo pipefail
if [[ "$*" == *'cluster create'* ]]; then
  cat "$RUNNER_TEMP/ksail-output"
  exit "$FIXTURE_STATUS"
fi
[[ "$*" == *'cluster delete'* && "$*" == *"--name $STAGE_NAME --provider Hetzner"* &&
  "$*" == *'--force --delete-storage' ]]
echo delete-cluster >>"$RUNNER_TEMP/calls"
EOF
chmod +x "$scratch/bin/curl" "$scratch/bin/timeout"

if GITHUB_ACTOR_ID=10 bash scripts/start-stage-rehearsal-cluster.sh fresh ||
  [[ -e "$scratch/calls" ]]; then
  echo 'An unauthorized dispatch reached the cloud preflight.' >&2
  exit 1
fi
if FIXTURE_MODE=occupied bash scripts/start-stage-rehearsal-cluster.sh fresh ||
  [[ -s "$GITHUB_OUTPUT" ]]; then
  echo 'Stage provisioning started in an occupied project.' >&2
  exit 1
fi

work=$(bash scripts/prepare-stage-rehearsal-cluster.sh fresh 203.0.113.1)
if FIXTURE_MODE=foreign-network bash scripts/stop-stage-rehearsal-cluster.sh "$work" fresh ||
  grep -q '^delete-cluster$' "$scratch/calls"; then
  echo 'The cleanup tried to delete a cluster behind a foreign network.' >&2
  exit 1
fi
if FIXTURE_MODE=foreign-builder bash scripts/stop-stage-rehearsal-cluster.sh "$work" fresh ||
  grep -q '^api images/99$' "$scratch/calls"; then
  echo 'The cleanup accepted an unrelated snapshot.' >&2
  exit 1
fi
bash scripts/stop-stage-rehearsal-cluster.sh "$work" fresh
grep -q '^delete-cluster$' "$scratch/calls"
grep -q '^api images/42$' "$scratch/calls"
[[ ! -e "$work" ]]

# A failed creation names the step and the kind of failure, and never repeats KSail's output.
provisioning_failure() { # <exit status>, with KSail's output on stdin
  cat >"$scratch/ksail-output"
  : >"$GITHUB_OUTPUT"
  if FIXTURE_STATUS=$1 bash scripts/start-stage-rehearsal-cluster.sh fresh >"$scratch/public" 2>&1; then
    echo 'The start script accepted a failed cluster creation.' >&2
    exit 1
  fi
  sed -n 's/^directory=//p' "$GITHUB_OUTPUT" | while read -r made; do rm -rf -- "$made"; done
  if grep -qE 'made-up|198\.51\.100|BEGIN|panic' "$scratch/public"; then
    echo "The public log repeats KSail's output." >&2
    exit 1
  fi
}
expect_public() {
  if ! grep -qxF -- "$1" "$scratch/public"; then
    echo "Missing from the public log: $1" >&2
    cat "$scratch/public" >&2
    exit 1
  fi
}

provisioning_failure 1 <<'LOG'
Creating 3 control-plane node(s)...
  ✓ control-plane node made-up-server-1 created (IP: 198.51.100.7)
Bootstrapping etcd cluster...
  Waiting for Kubernetes to be ready...
Error: failed to bootstrap cluster: timeout waiting for Kubernetes to be ready: Get "https://198.51.100.7:6443": context deadline exceeded
token=made-up-token
-----BEGIN CERTIFICATE-----
LOG
expect_public 'Last step KSail reached: waiting for Kubernetes to answer.'
expect_public 'Kind of failure: a timeout while waiting for Kubernetes.'
expect_public 'KSail stopped with an error of its own, within the 30-minute limit.'

provisioning_failure 1 <<'LOG'
panic: made-up-server-1 at 198.51.100.7 refused made-up-token
LOG
expect_public 'Last step KSail reached: none that this check recognises.'
expect_public 'Kind of failure: not on the list of known failures.'

provisioning_failure 124 <<'LOG'
Waiting for Talos API on 4 nodes...
  Waiting for Talos API on made-up-server-1 (198.51.100.7:50000)...
LOG
expect_public 'Last step KSail reached: waiting for Talos to answer on the new servers.'
expect_public 'Kind of failure: not on the list of known failures.'
expect_public 'KSail did not fail by itself: the 30-minute limit of this script stopped it.'

provisioning_failure 1 </dev/null
expect_public 'Last step KSail reached: none that this check recognises.'

echo 'PASS: protected Stage dispatch, explained creation failures and verified, run-scoped teardown'
