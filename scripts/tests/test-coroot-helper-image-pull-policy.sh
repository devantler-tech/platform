#!/usr/bin/env bash

# Coroot helper Jobs use one immutable curl+jq image. A cached digest must not
# require a fresh Docker Hub token on every scheduled run.

set -euo pipefail

root_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
readonly root_dir
readonly ci_workflow="${root_dir}/.github/workflows/ci.yaml"
readonly image_name='docker.io/badouralix/curl-jq'
readonly digest_pattern='^docker[.]io/badouralix/curl-jq(:[^[:space:]@]+)?@sha256:[0-9a-f]{64}$'
export COROOT_HELPER_IMAGE_SELECTOR='^docker[.]io/badouralix/curl-jq([:@]|$)'
readonly cronjob_helpers='(
  .spec.jobTemplate.spec.template.spec | ((.containers // []) + (.initContainers // []))[] |
  select(.image | test(strenv(COROOT_HELPER_IMAGE_SELECTOR))) |
  .name + "|" + .image + "|" + (.imagePullPolicy // "")
)'
readonly production_overlay="${root_dir}/k8s/providers/hetzner/infrastructure"
readonly security_component="${root_dir}/k8s/bases/infrastructure/coroot/components/security-progress"
readonly security_consumer="${security_component}/cron-job.yaml"

fail() {
  printf 'FAIL: %s\n' "$1" >&2
  exit 1
}

for tool in kubectl grep find yq sort cmp mktemp; do
  command -v "${tool}" >/dev/null 2>&1 || fail "${tool} is required"
done

grep -Fq -- "'scripts/tests/test-coroot-helper-image-pull-policy.sh'" "${ci_workflow}" ||
  fail 'a test-only edit must trigger the Kubernetes CI path'
grep -Fq -- 'bash scripts/tests/test-coroot-helper-image-pull-policy.sh' "${ci_workflow}" ||
  fail 'CI must execute the Coroot helper image policy test'

# Keep the disposable overlay beside k8s so all Kustomize references are relative.
scratch_dir="$(mktemp -d "${root_dir}/.coroot-helper-policy.XXXXXX")"
readonly scratch_dir
trap 'rm -rf "${scratch_dir}"' EXIT
: >"${scratch_dir}/all-sources"
: >"${scratch_dir}/production-sources"

# The reusable base stays dormant. Production may explicitly opt in through its
# component list; this test must also remain valid after that reviewed change.
security_enabled=false
while IFS= read -r component; do
  resolved="$(cd "${production_overlay}/${component}" && pwd)" ||
    fail "could not resolve production component: ${component}"
  if [ "${resolved}" = "${security_component}" ]; then security_enabled=true; fi
done < <(yq eval -r '(.components // [])[]' "${production_overlay}/kustomization.yaml")

manifests=()
while IFS= read -r manifest; do
  manifests+=("${manifest}")
done < <(find "${root_dir}/k8s" -type f -name '*.yaml' -exec grep -lF -- "${image_name}" {} +)
[ "${#manifests[@]}" -ge 11 ] ||
  fail 'expected every existing Coroot curl+jq CronJob consumer to remain covered'

for manifest in "${manifests[@]}"; do
  # The render comparison covers CronJobs in the infrastructure stages.
  # Other consumers must still use the same pinned and cached image.
  kind="$(yq eval -r '.kind' "${manifest}")"
  case "${kind}:${manifest#"${root_dir}"/}" in
    *:k8s/bases/apps/* | *:k8s/providers/*/apps/* | *:k8s/providers/*/github-tokens/* | \
      Deployment:k8s/bases/infrastructure/github-credentials/runtime/tokens/refresher/deployment.yaml | \
      Job:k8s/bases/infrastructure/website-visits/job.yaml | \
      Job:k8s/providers/*/infrastructure/agents/* | Deployment:k8s/providers/*/infrastructure/agents/* | \
      Job:k8s/providers/*/infrastructure/services/agent-schedules/job-schedule-agents.yaml | \
      Job:k8s/providers/*/infrastructure/controllers/*)
      entries="$(yq eval -r '.. | select(has("image")) | select(.image | test(strenv(COROOT_HELPER_IMAGE_SELECTOR))) | .image + "|" + (.imagePullPolicy // "")' "${manifest}")"
      [ -n "${entries}" ] || fail "could not read the curl+jq containers of ${manifest}"
      while IFS='|' read -r image policy; do
        [[ "${image}" =~ ${digest_pattern} ]] ||
          fail "curl+jq image must retain an immutable digest: ${manifest}"
        [ "${policy}" = IfNotPresent ] ||
          fail "cached curl+jq digest must not reauthenticate on every run: ${manifest}"
      done <<<"${entries}"
      continue
      ;;
  esac
  [ "${kind}" = CronJob ] ||
    fail "curl+jq consumer is not a CronJob: ${manifest}"
  identity="$(yq eval -r '(.metadata.namespace // "") + "/" + .metadata.name' "${manifest}")"
  entries="$(yq eval -r "${cronjob_helpers}" "${manifest}")"
  [ -n "${entries}" ] || fail "could not read the curl+jq containers of ${manifest}"
  while IFS='|' read -r container image policy; do
    [[ "${image}" =~ ${digest_pattern} ]] ||
      fail "curl+jq image must retain an immutable digest: ${manifest}"
    [ "${policy}" = IfNotPresent ] ||
      fail "cached curl+jq digest must not reauthenticate on every run: ${manifest}"
    printf '%s|%s|%s|%s\n' "${identity}" "${container}" "${image}" "${policy}" >>"${scratch_dir}/all-sources"
    if [ "${manifest}" != "${security_consumer}" ] || "${security_enabled}"; then
      printf '%s|%s|%s|%s\n' "${identity}" "${container}" "${image}" "${policy}" >>"${scratch_dir}/production-sources"
    fi
  done <<<"${entries}"
done
[ -f "${security_consumer}" ] || fail 'the optional security dashboard consumer must remain covered'

render_helpers() {
  local overlay=$1 output=$2
  local query="select(.kind == \"CronJob\") | . as \$job | ${cronjob_helpers} |
    ((\$job.metadata.namespace // \"\") + \"/\" + \$job.metadata.name + \"|\" + .)"
  kubectl kustomize "${overlay}" | yq eval -N -r "${query}" - >"${output}" ||
    fail "could not render Coroot helper Jobs from ${overlay}"
  local identity container image policy
  while IFS='|' read -r identity container image policy; do
    [[ "${image}" =~ ${digest_pattern} ]] ||
      fail "rendered Coroot helper image must retain an immutable digest: ${identity}/${container} in ${overlay}"
    [ "${policy}" = IfNotPresent ] ||
      fail "rendered Coroot helper Job must reuse its cached digest: ${identity}/${container} in ${overlay}"
  done <"${output}"
}

same_consumers() {
  cmp -s <(LC_ALL=C sort "$1") <(LC_ALL=C sort "$2")
}

render_helpers "${root_dir}/k8s/bases/infrastructure/coroot" "${scratch_dir}/base"
! grep -Fq -- 'observability/coroot-security-dashboards|' "${scratch_dir}/base" ||
  fail 'the reusable Coroot base must not activate security dashboards'

# Each production layer is reconciled on its own, so each is rendered on its own.
# Services and operations can render without any helper Jobs.
for layer in infrastructure controllers services operations; do
  overlay="${production_overlay}"
  [ "${layer}" = infrastructure ] || overlay="${overlay}/${layer}"
  render_helpers "${overlay}" "${scratch_dir}/${layer}"
  case "${layer}" in
    infrastructure | controllers) [ -s "${scratch_dir}/${layer}" ] || fail "no Coroot helper Jobs rendered from ${overlay}" ;;
  esac
done
cat "${scratch_dir}/"{infrastructure,controllers,services,operations} >"${scratch_dir}/production"
same_consumers "${scratch_dir}/production-sources" "${scratch_dir}/production" ||
  fail 'every explicitly activated source consumer must render exactly once in production'

mkdir "${scratch_dir}/enabled"
printf 'apiVersion: kustomize.config.k8s.io/v1beta1\nkind: Kustomization\nresources:\n  - %s\n' \
  '../../k8s/providers/hetzner/infrastructure' >"${scratch_dir}/enabled/kustomization.yaml"
if ! "${security_enabled}"; then
  printf 'components:\n  - %s\n' '../../k8s/bases/infrastructure/coroot/components/security-progress' >>"${scratch_dir}/enabled/kustomization.yaml"
fi
render_helpers "${scratch_dir}/enabled" "${scratch_dir}/enabled-infrastructure"
cat "${scratch_dir}/"{enabled-infrastructure,controllers,services,operations} >"${scratch_dir}/enabled-all"
same_consumers "${scratch_dir}/all-sources" "${scratch_dir}/enabled-all" ||
  fail 'every authored source consumer must render exactly once when security dashboards are enabled'

# A removed consumer and a duplicated neighbor preserve the total count. The
# identity comparison must reject that case rather than letting them cancel out.
negative_records=()
while IFS= read -r record; do negative_records+=("${record}"); done <"${scratch_dir}/enabled-all"
negative_records[0]="${negative_records[1]}"
printf '%s\n' "${negative_records[@]}" >"${scratch_dir}/missing-and-duplicate"
if same_consumers "${scratch_dir}/all-sources" "${scratch_dir}/missing-and-duplicate"; then
  fail 'source/render comparison accepted a missing consumer masked by a duplicate'
fi

printf 'ok — %s curl+jq consumers use pinned, cached images; Coroot helpers render exactly once in production and enabled-component renders\n' "${#manifests[@]}"
