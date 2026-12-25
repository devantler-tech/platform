#!/usr/bin/env bash
# Run the production KSail commands the deploy and DR paths use.
#
# First-party GHCR packages are public (platform#6272), so no lifecycle
# command needs a pull credential: the root Flux source, tenants and nodes all
# pull anonymously. Only `workload push` writes to GHCR, so only push gets a
# credentialed registry, and only the Actions write token.

set -euo pipefail
set +x

usage() {
  echo "Usage: $0 {cluster create|cluster update|workload reconcile|workload push oci://ghcr.io/devantler-tech/platform/manifests:staging-<sha>-<run>-<attempt>}" >&2
  exit 64
}

case "${1:-} ${2:-}" in
  "cluster create" | "cluster update" | "workload reconcile")
    (($# == 2)) || usage
    ;;
  "workload push")
    (($# == 3)) || usage
    [[ "$3" =~ ^oci://ghcr\.io/devantler-tech/platform/manifests:staging-[0-9a-f]{40}-[0-9]+-[0-9]+$ ]] || usage
    ;;
  *) usage ;;
esac

if [[ "$1 $2" == "cluster create" && "${DR_RESTORE_DATA:-false}" == true ]]; then
  # The protected rebuild seeds Flux separately so recovery can reserve the
  # data destinations before Flux reconciles a signed Platform release.
  # shellcheck source=scripts/dr-rebuild-context.shlib
  source "$(dirname "${BASH_SOURCE[0]}")/dr-rebuild-context.shlib"
  dr_require_workflow
  exec ksail --config ksail.prod.yaml cluster create --gitops-engine None
fi

# Send the command's trace to our own Coroot. The deploy sets KSAIL_PROD_TRACES. Coroot
# has no public address for traces, so this opens a private connection for as long as
# the command runs. Tracing only observes: when any part fails, the command runs without it.
trace_to_coroot() {
  local address="" key
  forward_log="$(mktemp)" || return 1
  key="$(timeout 20 kubectl --context admin@prod --request-timeout=10s --namespace observability \
    get secret coroot-api-key --output go-template='{{.data.key | base64decode}}' 2>/dev/null)" || return 1
  [[ -n "${key}" ]] || return 1
  echo "::add-mask::${key}"
  kubectl --context admin@prod --namespace observability \
    port-forward service/coroot-coroot :8080 >"${forward_log}" 2>&1 &
  forward_pid=$!
  for _ in {1..20}; do
    address="$(sed -n 's/^Forwarding from \(127\.0\.0\.1:[0-9]*\) .*/\1/p' "${forward_log}")"
    [[ -z "${address}" ]] || break
    sleep 0.5
  done
  [[ -n "${address}" ]] || return 1
  export OTEL_EXPORTER_OTLP_TRACES_ENDPOINT="http://${address}/v1/traces"
  export OTEL_EXPORTER_OTLP_TRACES_HEADERS="x-api-key=${key}"
}

# True only when KSail printed its config lines and "No changes detected", and nothing else.
# A version upgrade can also end with that line, but it prints its own lines first, so any
# line not listed here counts as a change.
printed_no_change() {
  local plain
  plain="$(sed -e $'s/\x1b\\[[0-9;]*m//g' -e '/^[[:space:]]*$/d' "$1")" || return 1
  grep -Fxq 'ℹ No changes detected' <<<"${plain}" || return 1
  ! grep -Evq "^(⏳ Load config\.\.\.|► loading ksail config|► '[^']*' found|✔ config loaded|  ✓ No stray floating IPs labelled for this cluster|ℹ No changes detected)$" <<<"${plain}"
}

stop_trace() {
  [[ -z "${forward_pid}" ]] || kill "${forward_pid}" 2>/dev/null || true
  [[ -z "${forward_log}" ]] || rm -f "${forward_log}"
  [[ -z "${update_log}" ]] || rm -f "${update_log}"
}

if [[ "$1 $2" != "workload push" ]]; then
  command=("$1" "$2")
  # The root Kustomization removes this stage during its retirement deploy. KSail
  # would count its disappearance as a failure. check-platform-operations.sh
  # still requires the stage to be gone.
  if [[ "$1 $2" == "workload reconcile" ]]; then command+=(--exclude infrastructure-services); fi
  if [[ "${KSAIL_PROD_TRACES:-false}" != true ]]; then
    exec ksail --config ksail.prod.yaml "${command[@]}"
  fi
  forward_pid="" forward_log="" update_log=""
  trap stop_trace EXIT
  trace_to_coroot || echo "::notice::No trace of this command: Coroot or its key could not be read."
  if [[ "$1 $2" == "cluster update" && -n "${GITHUB_OUTPUT:-}" ]]; then
    update_log="$(mktemp)"
    ksail --config ksail.prod.yaml cluster update 2>&1 | tee "${update_log}"
    if printed_no_change "${update_log}"; then echo "unchanged=true" >>"${GITHUB_OUTPUT}"; fi
    exit
  fi
  ksail --config ksail.prod.yaml "${command[@]}"
  exit
fi

if [[ -z "${GHCR_TOKEN:-}" ]]; then
  echo "::error::The Actions GHCR publish token is required for workload push."
  exit 1
fi
# ksail.prod.yaml's localRegistry carries no credential. Viper applies this
# nested config override before KSail expands the child environment variable,
# so the token never enters argv; the template itself holds no credential.
# shellcheck disable=SC2016
KSAIL_SPEC_CLUSTER_LOCALREGISTRY_REGISTRY='devantler:${GHCR_TOKEN}@ghcr.io/devantler-tech/platform/manifests' \
  exec ksail --config ksail.prod.yaml "$1" "$2" "$3"
