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
    if [[ ${FIXTURE_MODE:-} == dead-read || (${FIXTURE_MODE:-} == flaky-read && ! -e "$RUNNER_TEMP/read-failed") ]]; then
      touch "$RUNNER_TEMP/read-failed"
      exit 28
    fi
    if [[ -e "$RUNNER_TEMP/cluster-deleted" ]]; then
      echo '{"networks":[]}'
      exit 0
    fi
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
  'networks?per_page=1')
    if [[ ${FIXTURE_MODE:-} == never-deleted ]]; then echo '{"networks":[{"id":10}]}'; else echo '{"networks":[]}'; fi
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
  "$*" == *'--force --delete-storage' &&
  "$*" == *'--kill-after=30s 210s ksail'* ]]
echo delete-cluster >>"$RUNNER_TEMP/calls"
case "${FIXTURE_MODE:-}" in
  never-deleted) exit 1 ;;
  slow-delete) if [[ $(grep -c '^delete-cluster$' "$RUNNER_TEMP/calls") == 1 ]]; then exit 124; fi ;;
esac
touch "$RUNNER_TEMP/cluster-deleted"
EOF
printf '#!/usr/bin/env bash\n' >"$scratch/bin/sleep"
chmod +x "$scratch/bin/curl" "$scratch/bin/timeout" "$scratch/bin/sleep"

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
rm -f -- "$scratch/cluster-deleted"
bash scripts/stop-stage-rehearsal-cluster.sh "$work" fresh
grep -q '^delete-cluster$' "$scratch/calls"
grep -q '^api images/42$' "$scratch/calls"
[[ ! -e "$work" ]]

# The rehearsal cannot be repeated, so its cleanup must survive one lost answer and one failed deletion.
stop_cluster() { # <fixture mode> <0 to pass, 1 to fail> <expected deletions>
  local status=0 deletions
  work=$(bash scripts/prepare-stage-rehearsal-cluster.sh fresh 203.0.113.1)
  rm -f -- "$scratch/cluster-deleted" "$scratch/read-failed"
  : >"$scratch/calls"
  FIXTURE_MODE=$1 bash scripts/stop-stage-rehearsal-cluster.sh "$work" fresh >"$scratch/stop.log" 2>&1 || status=1
  deletions=$(grep -c '^delete-cluster$' "$scratch/calls" || true)
  if [[ $status != "$2" || $deletions != "$3" ]]; then
    echo "$1: expected exit $2 after $3 deletions, got exit $status after $deletions." >&2
    cat "$scratch/stop.log" >&2
    exit 1
  fi
}
reads() { grep -c "^api networks?name=" "$scratch/calls"; }
stop_cluster flaky-read 0 1
stop_cluster dead-read 1 0
[[ $(reads) == 3 ]] || {
  echo 'A read that keeps failing must be tried exactly three times.' >&2
  exit 1
}
grep -q 'servers may still be running' "$scratch/stop.log"
stop_cluster slow-delete 0 2
[[ ! -e "$work" ]]
stop_cluster never-deleted 1 2
grep -q '^Stage teardown left infrastructure' "$scratch/stop.log"
stop_cluster foreign-network 1 0
[[ $(reads) == 1 ]] || {
  echo 'A network of another owner must be refused at once.' >&2
  exit 1
}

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

refuse_public() {
  if grep -qF -- "$1" "$scratch/public"; then
    echo "The public log must not say: $1" >&2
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
refuse_public 'Kind of failure:'
expect_public 'KSail did not fail by itself: the 30-minute limit of this script stopped it.'

# The likely failure of the 24 December run: a server that never joins (ksail#9105).
provisioning_failure 1 <<'LOG'
Waiting for cluster to be ready...
    etcd to be healthy: OK
    all nodes to finish boot sequence: OK
    all k8s nodes to report: can't find expected node with IPs ["198.51.100.8"]: connection refused
Error: cluster readiness check failed: cluster readiness checks failed: context deadline exceeded
LOG
expect_public 'Last step KSail reached: waiting for every server to join Kubernetes.'
expect_public 'Kind of failure: the cluster did not become ready.'

# A warning and a recovered try are not the reason, and neither is a failure from an earlier step.
provisioning_failure 1 <<'LOG'
Creating 3 control-plane node(s)...
  ⚠ Hetzner reports made-up-type as unavailable (server type not found); continuing, because server creation tries every configured location
  ⚠ Attempt 1/5 failed for made-up-server-1 in fsn1: slow down (rate_limit_exceeded). Retrying in 5s...
  connection refused
Successfully created Talos cluster made-up-name
Error: made-up component refused to start
LOG
expect_public 'Last step KSail reached: installing components on the running cluster.'
expect_public 'Kind of failure: not on the list of known failures.'

# Hetzner's own code says more than the error around it.
provisioning_failure 1 <<'LOG'
Creating 3 control-plane node(s)...
Error: server creation failed in all locations: made-up-server-1 (last error: permanent error creating server made-up-server-1: limit (resource_limit_exceeded))
LOG
expect_public 'Kind of failure: a Hetzner project limit was reached.'

# KSail leaves the code out when every try has failed.
provisioning_failure 1 <<'LOG'
Creating 3 control-plane node(s)...
  ⚠ Attempt 1/5 failed for made-up-server-1 in fsn1: error during placement (resource_unavailable). Retrying in 5s...
Error: server creation failed in all locations: made-up-server-1 (last error: all retry attempts failed in location fsn1)
LOG
expect_public 'Kind of failure: Hetzner had no free servers of this type.'

provisioning_failure 1 <<'LOG'
Fetching and saving kubeconfig...
Error: dial tcp 198.51.100.7:6443: i/o timeout
LOG
expect_public 'Kind of failure: a network timeout.'

# The code of an older try that recovered is not the reason of a later server.
provisioning_failure 1 <<'LOG'
Creating 1 control-plane node(s)...
  ⚠ Attempt 1/5 failed for made-up-server-1 in fsn1: slow down (rate_limit_exceeded). Retrying in 5s...
Creating 3 worker node(s)...
Error: server creation failed in all locations: made-up-server-2 (last error: all retry attempts failed in location fsn1)
LOG
expect_public 'Kind of failure: no location could create a server.'

provisioning_failure 1 <<'LOG'
Successfully created Talos cluster made-up-name
Error: failed to install CNI: cilium installation failed: failed to install Cilium: context deadline exceeded
LOG
expect_public 'Kind of failure: the network plugin could not be installed.'

provisioning_failure 137 <<'LOG'
Bootstrapping etcd cluster...
LOG
expect_public 'Last step KSail reached: starting etcd.'
expect_public 'KSail was killed: it ignored the 30-minute limit, or the runner ended it.'
refuse_public 'Kind of failure:'

provisioning_failure 127 <<'LOG'
timeout: failed to run command 'made-up-ksail'
LOG
expect_public 'KSail did not run: the command could not be started.'
refuse_public 'Kind of failure:'

provisioning_failure 1 </dev/null
expect_public 'Last step KSail reached: none that this check recognises.'

echo 'PASS: protected Stage dispatch, explained creation failures and verified, run-scoped teardown'
