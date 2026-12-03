#!/usr/bin/env bash
# Check pruning protection before a Flux handoff, then verify the new
# Flux owners and compare their UIDs after reconciliation.
set -euo pipefail

if [[ ( $# != 2 && $# != 3 ) || ("$1" != before-publish && "$1" != after-reconcile) ]]; then
  printf 'Usage: %s <before-publish|after-reconcile> <snapshot-file> [agents|infrastructure-tenants]\n' "$0" >&2
  exit 2
fi

phase="$1"
snapshot="$2"
root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
work="$(mktemp -d)"
trap 'rm -rf "${work}"' EXIT
metadata='{{.metadata.uid}}|{{index .metadata.labels "kustomize.toolkit.fluxcd.io/namespace"}}|{{index .metadata.labels "kustomize.toolkit.fluxcd.io/name"}}|{{index .metadata.annotations "kustomize.toolkit.fluxcd.io/prune"}}'

if [[ "${phase}" == after-reconcile && ! "${PLATFORM_MANIFEST_DIGEST:-}" =~ ^sha256:[0-9a-f]{64}$ ]]; then
  printf 'The published production manifest digest is required\n' >&2
  exit 2
fi

case "${3:-agents}" in
  agents) cohorts=(kagent-crds substrate-crds agents) ;;
  infrastructure-tenants) cohorts=(infrastructure-tenants) ;;
  *) printf "Unknown Flux handoff group\n" >&2; exit 2 ;;
esac

for cohort in "${cohorts[@]}"; do
  case "${cohort}" in
    kagent-crds)
      source=k8s/bases/infrastructure/controllers/kagent
      stage=infrastructure-controllers
      previous_owner=infrastructure
      ;;
    substrate-crds)
      source=k8s/bases/infrastructure/controllers/substrate
      stage=infrastructure-controllers
      previous_owner=infrastructure
      ;;
    agents)
      source=k8s/providers/hetzner/infrastructure/agents
      stage=infrastructure
      previous_owner=apps
      ;;
    infrastructure-tenants)
      source=k8s/providers/hetzner/infrastructure/tenants
      stage=infrastructure-tenants
      previous_owner=apps
      ;;
  esac
  if [[ "${phase}" == after-reconcile && "${cohort}" != substrate-crds ]]; then
    kubectl --context admin@prod -n flux-system wait "kustomization/${stage}" \
      --for="jsonpath={.status.lastAppliedRevision}=latest@${PLATFORM_MANIFEST_DIGEST}" --timeout=5m
    kubectl --context admin@prod -n flux-system wait "kustomization/${stage}" --for=condition=Ready --timeout=5m
  fi
  kubectl kustomize "${root}/${source}" |
    yq -N -r '[.apiVersion, .kind, (.metadata.namespace // "-"), .metadata.name] | @tsv' >"${work}/objects"
  [[ -s "${work}/objects" ]] || {
    printf 'The %s bundle rendered no objects\n' "${cohort}" >&2
    exit 1
  }

  while IFS=$'\t' read -r version kind namespace name; do
    resource="$(printf '%s' "${kind}" | tr '[:upper:]' '[:lower:]')"
    if [[ "${version}" == */* ]]; then
      resource+=".${version%/*}"
    fi
    args=(get "${resource}" "${name}")
    if [[ "${namespace}" != "-" ]]; then
      args+=(--namespace "${namespace}")
    fi
    result="$(kubectl --context admin@prod --request-timeout=10s "${args[@]}" -o "go-template=${metadata}")"
    IFS='|' read -r uid owner_namespace owner protection <<<"${result}"
    if [[ -z "${uid}" || "${owner_namespace}" != flux-system || "${protection}" != disabled ]]; then
      printf 'Missing verified pruning protection for %s %s/%s\n' "${kind}" "${namespace}" "${name}" >&2
      exit 1
    fi
    if [[ "${owner}" != "${stage}" && ("${phase}" != before-publish || "${owner}" != "${previous_owner}") ]]; then
      printf 'Unexpected Flux owner for %s %s/%s during %s\n' "${kind}" "${namespace}" "${name}" "${phase}" >&2
      exit 1
    fi
    printf '%s\t%s\t%s\t%s\n' "${version}" "${kind}" "${namespace}/${name}" "${uid}" >>"${work}/uids"
  done <"${work}/objects"
done

sort -o "${work}/uids" "${work}/uids"
if [[ "${phase}" == before-publish ]]; then
  cp "${work}/uids" "${snapshot}"
else
  cmp -s "${snapshot}" "${work}/uids" || {
    printf 'A resource UID changed during the handoff\n' >&2
    exit 1
  }
fi
printf 'Flux handoff %s passed for %s objects.\n' "${phase}" "$(wc -l <"${work}/uids" | tr -d '[:space:]')"
