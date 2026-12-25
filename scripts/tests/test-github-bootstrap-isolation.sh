#!/usr/bin/env bash
set -euo pipefail

root_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
readonly root_dir
work="$(mktemp -d)"
readonly work
trap 'rm -rf "${work}"' EXIT
cd "${root_dir}"

guard_command=$(yq -er '.runs.steps[] | select(.name == "🧭 Validate GitHub bootstrap isolation") | .run' \
  .github/actions/deploy-prod/action.yml)
if [[ "${guard_command}" != 'bash scripts/guard-github-bootstrap-isolation.sh' ]]; then
  printf 'FAIL: production deploy must use the shared GitHub readiness guard\n' >&2
  exit 1
fi
bash scripts/guard-github-bootstrap-isolation.sh
# Both parent stages keep their readiness checks. GitHub API operations have
# their own reconciliation and can finish asynchronously.
kubectl kustomize k8s/clusters/prod >"${work}/cluster.yaml"
for stage in infrastructure-tenants apps; do
  STAGE="${stage}" yq -e 'select(.kind == "Kustomization" and .metadata.name == strenv(STAGE)) | .spec.wait == true' \
    "${work}/cluster.yaml" >/dev/null
done

cp k8s/bases/infrastructure/tenants/github-config/flux-kustomization.yaml "${work}/github.yaml"
for mutation in '.spec.wait = true' '.spec.healthChecks = [{"apiVersion": "repo.github.m.upbound.io/v1alpha1", "kind": "Repository", "name": "pending", "namespace": "github-config"}]'; do
  yq "${mutation}" "${work}/github.yaml" >"${work}/regression.yaml"
  if bash scripts/guard-github-bootstrap-isolation.sh "${work}/regression.yaml" >"${work}/result" 2>&1; then
    printf 'FAIL: a bootstrap-pending resource could gate delivery\n' >&2
    exit 1
  fi
  grep -q 'pending GitHub resources must not gate' "${work}/result"
done

for fixture in empty duplicate malformed; do
  case "${fixture}" in
    empty) printf 'kind: ConfigMap\n' >"${work}/unknown.yaml" ;;
    duplicate)
      cat "${work}/github.yaml" >"${work}/unknown.yaml"
      printf '\n---\n' >>"${work}/unknown.yaml"
      cat "${work}/github.yaml" >>"${work}/unknown.yaml"
      ;;
    malformed) printf 'kind: [\n' >"${work}/unknown.yaml" ;;
  esac
  status=0
  bash scripts/guard-github-bootstrap-isolation.sh "${work}/unknown.yaml" >"${work}/result" 2>&1 || status=$?
  if [[ "${status}" != 2 ]]; then
    printf 'FAIL: incomplete bootstrap census must be UNKNOWN\n' >&2
    exit 1
  fi
done
printf 'PASS: bootstrap regression and incomplete-census controls\n'
