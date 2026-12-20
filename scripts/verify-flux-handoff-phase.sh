#!/usr/bin/env bash
# Each handoff reads a separate set of resources and owns a separate UID snapshot.
# A phase succeeds only after every selected handoff has finished successfully.
set -euo pipefail

if [[ $# != 1 || ( "$1" != before-publish && "$1" != after-reconcile ) ]]; then
  printf 'Usage: %s <before-publish|after-reconcile>\n' "$0" >&2
  exit 2
fi

phase="$1"
for enabled in "${VERIFY_AGENT_HANDOFF:-}" "${VERIFY_TENANT_HANDOFF:-}" "${VERIFY_TESTKUBE_HANDOFF:-}"; do
  if [[ "${enabled}" != true && "${enabled}" != false ]]; then
    printf 'Missing or invalid Flux handoff selection\n' >&2
    exit 2
  fi
done

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
work="$(mktemp -d)"
trap 'rm -rf "${work}"' EXIT
groups=()
pids=()

start_check() {
  local enabled="$1" group="$2" snapshot="$3"
  [[ "${enabled}" == true ]] || return 0
  (
    status=0
    started="${SECONDS}"
    bash "${root}/scripts/verify-flux-handoff.sh" "${phase}" "${RUNNER_TEMP}/${snapshot}" "${group}" || status=$?
    printf 'Flux handoff %s for %s finished in %ss (exit %s)\n' "${phase}" "${group}" "$((SECONDS - started))" "${status}"
    exit "${status}"
  ) >"${work}/${group}.log" 2>&1 &
  pids+=("$!")
  groups+=("${group}")
}

start_check "${VERIFY_AGENT_HANDOFF}" agents agent-handoff-uids
start_check "${VERIFY_TENANT_HANDOFF}" infrastructure-tenants infrastructure-tenant-uids
start_check "${VERIFY_TESTKUBE_HANDOFF}" testkube testkube-uids

status=0
for index in "${!pids[@]}"; do
  if ! wait "${pids[index]}"; then
    status=1
  fi
  cat "${work}/${groups[index]}.log"
done
exit "${status}"
