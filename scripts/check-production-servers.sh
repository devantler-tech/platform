#!/usr/bin/env bash
#
# Stops a production deploy while a permanent server is not ready, is closed for new
# programs (cordoned) or is missing (#8689). Autoscaled servers come and go, so they
# do not count: they have the label ksail.io/autoscaled, or only the name KSail gives them,
# because a server can predate the label. The declared numbers in ksail.prod.yaml say how
# many permanent servers there must be.
#
#   check-production-servers.sh before-production      nothing has been changed yet
#   check-production-servers.sh before-cluster-update  the manifests are already live
#
# SERVER_CHECK_MODE says what the caller is:
#
#   deploy   Stops at both checks. Before production it also writes `stopped=true` to
#            $GITHUB_OUTPUT, which tells the heal that there is nothing to restore.
#   restore  A heal. It carries on at the first check and stops at the second. Its
#            manifests replace a failed change that is live already, and publishing them
#            changes no server, so leaving the failed change in place is the worse risk.
#            `ksail cluster update` does change servers and can wait until all are back.
#
# One reviewed change can pass while a server is closed: a merge-queue change that adds
# a line to docs/deploys-during-server-maintenance.md. The line counts only for the
# change that adds it. A state that cannot be read always stops, whoever asks.
#
# PUBLIC LOG: print numbers only, never a server's name or kubectl's own error text.

set -euo pipefail

readonly allowance='docs/deploys-during-server-maintenance.md'
readonly attempts=3

phase="${1:-}"
mode="${SERVER_CHECK_MODE:-}"
stop() {
  if [[ "${phase}" == before-production ]]; then
    printf 'stopped=true\n' >>"${GITHUB_OUTPUT:-/dev/null}"
    local result='Production was not touched.'
    [[ "${mode}" == deploy ]] || result='This heal changed nothing, so the failed change can still be live.'
    printf '::error title=Deploy stopped::%s %s %s\n' "$1" "${result}" "$2"
  else
    printf '::error title=Cluster update stopped::%s The manifests of this run are live, but no server was changed. %s\n' "$1" "$2"
  fi
  exit 1
}
[[ "${phase}" == before-production || "${phase}" == before-cluster-update ]] || {
  echo '::error::check-production-servers.sh needs before-production or before-cluster-update'
  exit 2
}
[[ "${mode}" == deploy || "${mode}" == restore ]] || {
  echo '::error::SERVER_CHECK_MODE must be deploy or restore'
  exit 2
}

declared() {
  awk -v key="$1:" '$1 == key && $2 ~ /^[1-9][0-9]*$/ { value = $2; found++ } END { if (found != 1) exit 1; print value }' ksail.prod.yaml
}
if ! control_planes="$(declared controlPlanes)" || ! workers="$(declared workers)"; then
  stop 'ksail.prod.yaml does not say how many permanent servers there are.' 'Restore controlPlanes and workers there.'
fi

# Prints "<usable control planes> <usable workers> <unusable servers>".
read_servers() {
  local nodes
  nodes="$(kubectl --context admin@prod get nodes --output=json --request-timeout=30s 2>/dev/null)" || return 1
  jq --slurp --exit-status --raw-output '
    select(length == 1) | .[0]
    | select((.items | type) == "array" and (.items | length) > 0)
    | select(all(.items[]; (.metadata.name | type) == "string"))
    | [.items[]
        | select(((.metadata.labels // {}) | has("ksail.io/autoscaled") | not) and (.metadata.name | startswith("autoscale-") | not))
        | {
            control: ((.metadata.labels // {}) | has("node-role.kubernetes.io/control-plane")),
            usable: (.spec.unschedulable != true and .metadata.deletionTimestamp == null
              and any(.status.conditions[]?; .type == "Ready" and .status == "True"))
          }]
    | "\([.[] | select(.usable and .control)] | length) \([.[] | select(.usable and (.control | not))] | length) \([.[] | select(.usable | not)] | length)"
  ' <<<"${nodes}" 2>/dev/null
}

# A short interruption must not send a change out of the merge queue, so look again
# before giving up.
problem=''
for ((attempt = 1; attempt <= attempts; attempt++)); do
  if state="$(read_servers)"; then
    read -r usable_control_planes usable_workers unusable <<<"${state}"
    if ((unusable == 0 && usable_control_planes >= control_planes && usable_workers >= workers)); then
      echo 'Every permanent server is ready and open.'
      exit 0
    fi
    problem="Ready and open: ${usable_control_planes} of ${control_planes} control planes and ${usable_workers} of ${workers} permanent workers. Not ready or closed: ${unusable}."
  else
    problem=''
  fi
  ((attempt == attempts)) || sleep "${SERVER_CHECK_RETRY_SECONDS:-10}"
done

readonly lost='If a server does not come back, follow Scenario 1 in docs/dr/runbook.md.'
next_step='queue the change again'
[[ "${mode}" == deploy ]] || next_step='dispatch CD on main'
[[ -n "${problem}" ]] ||
  stop 'The state of the permanent servers could not be read.' "Check that the Kubernetes API answers, then ${next_step}."

if [[ "${mode}" == restore ]]; then
  if [[ "${phase}" == before-production ]]; then
    printf '::warning title=Restoring main without every server::%s Publishing main changes no server, so the restore goes on.\n' "${problem}"
    exit 0
  fi
  stop "${problem}" "Finish the maintenance, then ${next_step}. ${lost}"
fi

# The queue deploys one squashed commit, so its own change is the difference from its parent.
# A line whose number the change also removes was only corrected or moved.
if [[ "${GITHUB_EVENT_NAME:-}" == merge_group ]] &&
  change="$(git diff --unified=0 'HEAD^' HEAD -- "${allowance}" 2>/dev/null)" &&
  awk '
    /^\+- #[1-9][0-9]*: [^ ]/ { added[$2] }
    /^-- #[1-9][0-9]*:/ { removed[$2] }
    END { for (number in added) if (!(number in removed)) exit 0; exit 1 }
  ' <<<"${change}"; then
  printf '::warning title=Deploying during server maintenance::%s This change is allowed to pass, because it adds a line to %s.\n' "${problem}" "${allowance}"
  exit 0
fi

stop "${problem}" "Finish the maintenance, then ${next_step}. ${lost}"
