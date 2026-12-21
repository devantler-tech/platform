#!/usr/bin/env bash
set +x
set -euo pipefail

cd "$(dirname "${BASH_SOURCE[0]}")/.."
# shellcheck source=scripts/stage-rehearsal-workflow.shlib
source scripts/stage-rehearsal-workflow.shlib
scope=${4:-applications}
if [[ $# -lt 3 || $# -gt 4 || ! $2 =~ ^(upgrade|fresh)$ || ! -d $3/k8s ||
  ( $scope != applications && ( $2 != fresh || $scope != infrastructure ) ) ]] ||
  ! require_stage_rehearsal_workflow; then
  echo 'Usage: run-stage-rehearsal-graph.sh <workspace> <upgrade|fresh> <candidate checkout> [infrastructure]' >&2
  exit 1
fi

umask 077
work=$(cd -- "$1" && pwd -P)
candidate=$(cd -- "$3" && pwd -P)
phase=$2
candidate_revision=$(git -C "$candidate" rev-parse HEAD)
[[ $candidate_revision =~ ^[a-f0-9]{40}$ && $candidate_revision != "$GITHUB_SHA" ]]
resources="$work/graph-resources"
if [[ $scope == infrastructure && -e $resources ]]; then
  echo 'The infrastructure graph requires a fresh Stage workspace.' >&2
  exit 1
fi
mkdir -p "$resources"/{bootstrap,infrastructure-controllers,infrastructure,infrastructure-operations,apps}

cp "$work/bootstrap.yaml" "$resources/bootstrap/storage-priority.yaml"
cp k8s/bases/bootstrap/flux-instance/flux-instance.yaml "$resources/bootstrap/flux-instance.yaml"
cp "$work/controllers.yaml" "$resources/infrastructure-controllers/controllers.yaml"
# Match each native object to its rendered production owner. The projection
# includes only resources prepared for this run with synthetic credentials.
cp "$work/storage.yaml" "$resources/infrastructure/storage.yaml"

apply_graph() {
  local checkout="$1" revision="$2" name="$3" wait_seconds="${4:-600}"
  local artifact="$work/graph-$name"
  mkdir "$artifact"
  bash scripts/render-stage-rehearsal-graph.sh "$checkout" "$resources" "$artifact" >"$work/projection-$name.json"
  bash scripts/publish-stage-rehearsal-graph.sh "$work" "$phase" "$artifact" "$revision" >"$work/artifact-$name.json"
  bash scripts/verify-stage-rehearsal-graph.sh "$work" "$phase" \
    "$work/projection-$name.json" "$work/artifact-$name.json" "$wait_seconds" >"$work/convergence-$name.json"
}

if [[ $scope == infrastructure ]]; then
  # Install the infrastructure through the candidate graph before introducing
  # any application fixture or archive credentials.
  apply_graph "$candidate" "$candidate_revision" infrastructure 1050
  echo 'The candidate Flux graph installed the fresh Stage infrastructure.'
  exit 0
fi

data_phase=seed
if [[ $phase == fresh ]]; then data_phase=restore; fi
bash scripts/render-stage-rehearsal-umami.sh "$data_phase" >"$resources/infrastructure/umami.yaml"
bash scripts/render-stage-rehearsal-mail.sh "$data_phase" >"$resources/apps/mail.yaml"
cat >"$resources/apps/mail-namespace.yaml" <<'YAML'
apiVersion: v1
kind: Namespace
metadata:
  name: private-mail
---
apiVersion: v1
kind: Namespace
metadata:
  name: umami
YAML

# Give the operations owner a real reconcile and object identity to hand over.
# This CronJob never contacts the production heartbeat endpoint.
cat >"$resources/infrastructure-operations/heartbeat.yaml" <<'YAML'
apiVersion: v1
kind: Namespace
metadata:
  name: healthchecks
---
apiVersion: batch/v1
kind: CronJob
metadata:
  name: alert-publisher-heartbeat
  namespace: healthchecks
spec:
  schedule: '*/5 * * * *'
  suspend: true
  jobTemplate:
    spec:
      template:
        spec:
          automountServiceAccountToken: false
          restartPolicy: Never
          containers:
            - name: idle
              image: registry.k8s.io/pause:3.10
YAML

if [[ $phase == upgrade ]]; then
  apply_graph "$PWD" "$GITHUB_SHA" before
  apply_graph "$candidate" "$candidate_revision" after
  jq -es -f scripts/verify-stage-graph-handoff.jq \
    "$work/convergence-before.json" "$work/convergence-after.json" >"$work/graph-upgrade.json"
  echo 'The Stage upgrade preserved the serving mail identities and the suspended heartbeat.'
else
  apply_graph "$candidate" "$candidate_revision" fresh
  jq -es -f scripts/verify-stage-graph-fresh.jq \
    "$work/convergence-infrastructure.json" "$work/convergence-fresh.json" >"$work/graph-fresh.json"
  echo 'The candidate Flux graph converged on the freshly recovered Stage cluster.'
fi
