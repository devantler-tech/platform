#!/usr/bin/env bash
set +x
set -euo pipefail

scripts=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd -P)
# shellcheck source=scripts/stage-rehearsal-workflow.shlib
source "$scripts/stage-rehearsal-workflow.shlib"
if [[ $# != 1 || ! $1 =~ ^(upgrade|fresh)$ || ! -f ${GITHUB_OUTPUT:-} ]] ||
  ! require_stage_rehearsal_workflow; then
  echo 'Stage provisioning requires the protected rehearsal workflow.' >&2
  exit 1
fi

bash "$scripts/check-stage-rehearsal-project.sh"

# Query IPv4 from the same runner that will connect to Talos and Kubernetes.
# The config generator accepts only one IPv4 and gives it a /32 firewall rule.
runner_ip=$(
  curl --disable -4 --fail --no-progress-meter --proto '=https' --proto-default https \
    --connect-timeout 5 --max-time 12 https://one.one.one.one/cdn-cgi/trace |
    awk -F = '$1 == "ip" {print $2}'
)
work=$(bash "$scripts/prepare-stage-rehearsal-cluster.sh" "$1" "$runner_ip")
cluster_name="stage-recovery-$GITHUB_RUN_ID-$GITHUB_RUN_ATTEMPT-$1"
printf 'directory=%s\n' "$work" >>"$GITHUB_OUTPUT"

export KUBECONFIG="$work/kubeconfig.yaml" TALOSCONFIG="$work/talosconfig"
umask 077
status=0
(cd -- "$work" &&
  timeout --signal=TERM --kill-after=30s 30m ksail --config "$work/ksail.yaml" cluster create \
    --name "$cluster_name" --provider Hetzner --kubeconfig "$KUBECONFIG") >"$work/provision.log" 2>&1 || status=$?
if ((status != 0)); then
  echo 'Stage Talos provisioning did not complete.' >&2
  bash "$scripts/describe-stage-provisioning-failure.sh" "$work/provision.log" "$status" >&2
  exit 1
fi

for attempt in {1..15}; do
  if bash "$scripts/verify-stage-rehearsal-cluster.sh" "$work" "$1" >"$work/cluster.json" 2>"$work/ownership.log"; then
    echo 'Verified the ownership and readiness of all four Stage nodes.'
    exit 0
  fi
  if ((attempt < 15)); then sleep 10; fi
done
echo 'The Stage cluster did not pass its provider and Kubernetes identity checks.' >&2
exit 1
