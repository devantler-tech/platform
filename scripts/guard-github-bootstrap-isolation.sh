#!/usr/bin/env bash
set -euo pipefail

manifest="${1:-}"
if [[ -z "${manifest}" ]]; then
  root_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
  manifest="$(mktemp)"
  trap 'rm -f "${manifest}"' EXIT
  if ! kubectl kustomize "${root_dir}/k8s/providers/hetzner/infrastructure/tenants" >"${manifest}"; then
    printf 'UNKNOWN: cannot render production infrastructure tenants\n' >&2
    exit 2
  fi
fi
if [[ ! -r "${manifest}" ]]; then
  printf 'UNKNOWN: cannot read GitHub bootstrap configuration\n' >&2
  exit 2
fi
if ! config="$(yq eval-all -o=json -I=0 '[select(.apiVersion == "kustomize.toolkit.fluxcd.io/v1" and .kind == "Kustomization" and .metadata.name == "github-config")]' "${manifest}")"; then
  printf 'UNKNOWN: cannot parse GitHub bootstrap configuration\n' >&2
  exit 2
fi
if ! jq -e 'length == 1' <<<"${config}" >/dev/null; then
  printf 'UNKNOWN: expected exactly one GitHub Kustomization\n' >&2
  exit 2
fi
if ! jq -e '.[0].spec | .wait == false and ((.healthChecks // []) | length) == 0' <<<"${config}" >/dev/null; then
  printf 'FAIL: pending GitHub resources must not gate application delivery; disable wait and omit explicit health checks\n' >&2
  exit 1
fi
printf 'PASS: GitHub resource readiness is isolated from application delivery\n'
