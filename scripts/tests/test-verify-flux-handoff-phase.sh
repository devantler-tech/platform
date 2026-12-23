#!/usr/bin/env bash
set -euo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
work="$(mktemp -d)"
trap 'rm -rf "${work}"' EXIT
mkdir "${work}/scripts" "${work}/runner"
cp "${root}/scripts/verify-flux-handoff-phase.sh" "${work}/scripts/"
export RUNNER_TEMP="${work}/runner"
export PLATFORM_MANIFEST_DIGEST=sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa

cat >"${work}/scripts/verify-flux-handoff.sh" <<'STUB'
#!/usr/bin/env bash
set -euo pipefail
phase="$1"
snapshot="$2"
group="$3"
case "${group}" in
  agents) [[ "${snapshot}" == "${RUNNER_TEMP}/agent-handoff-uids" ]] ;;
  infrastructure-tenants) [[ "${snapshot}" == "${RUNNER_TEMP}/infrastructure-tenant-uids" ]] ;;
  testkube) [[ "${snapshot}" == "${RUNNER_TEMP}/testkube-uids" ]] ;;
  *) exit 2 ;;
esac
touch "${RUNNER_TEMP}/${phase}.${group}.started"
if [[ "${REQUIRE_OVERLAP}" == true ]]; then
  # A serial caller cannot start the other two checks before this one returns.
  for ((attempt = 0; attempt < 200; attempt++)); do
    [[ -f "${RUNNER_TEMP}/${phase}.agents.started" &&
      -f "${RUNNER_TEMP}/${phase}.infrastructure-tenants.started" &&
      -f "${RUNNER_TEMP}/${phase}.testkube.started" ]] && break
    sleep 0.02
  done
  ((attempt < 200))
fi
if [[ "${phase}" == before-publish ]]; then
  printf '%s\n' "${group}" >"${snapshot}"
else
  [[ "${PLATFORM_MANIFEST_DIGEST}" =~ ^sha256:a{64}$ && "$(cat "${snapshot}")" == "${group}" ]]
fi
touch "${RUNNER_TEMP}/${phase}.${group}.finished"
if [[ "${group}" == "${FAIL_GROUP:-}" ]]; then
  printf 'Injected ownership refusal for %s\n' "${group}" >&2
  exit 7
fi
STUB

verify() {
  bash "${work}/scripts/verify-flux-handoff-phase.sh" "$@"
}

export VERIFY_AGENT_HANDOFF=true VERIFY_TENANT_HANDOFF=true VERIFY_TESTKUBE_HANDOFF=true REQUIRE_OVERLAP=true
verify before-publish
verify after-reconcile

rm "${RUNNER_TEMP}"/after-reconcile.*.{started,finished}
if FAIL_GROUP=infrastructure-tenants verify after-reconcile >"${work}/failure.log" 2>&1; then
  printf 'The phase succeeded despite an ownership refusal\n' >&2
  exit 1
fi
grep -q 'Injected ownership refusal for infrastructure-tenants' "${work}/failure.log"
for group in agents infrastructure-tenants testkube; do
  test -f "${RUNNER_TEMP}/after-reconcile.${group}.finished"
done

rm "${RUNNER_TEMP}"/before-publish.*.{started,finished}
VERIFY_AGENT_HANDOFF=false VERIFY_TENANT_HANDOFF=false REQUIRE_OVERLAP=false verify before-publish
test -f "${RUNNER_TEMP}/before-publish.testkube.finished"
test ! -e "${RUNNER_TEMP}/before-publish.agents.started"
test ! -e "${RUNNER_TEMP}/before-publish.infrastructure-tenants.started"
rm "${RUNNER_TEMP}"/before-publish.testkube.{started,finished}
VERIFY_AGENT_HANDOFF=false VERIFY_TENANT_HANDOFF=false VERIFY_TESTKUBE_HANDOFF=false \
  REQUIRE_OVERLAP=false verify before-publish
test ! -e "${RUNNER_TEMP}/before-publish.testkube.started"
if VERIFY_TESTKUBE_HANDOFF=unknown REQUIRE_OVERLAP=false verify before-publish; then
  printf 'The phase accepted an invalid handoff selection\n' >&2
  exit 1
fi
test ! -e "${RUNNER_TEMP}/before-publish.agents.started"
printf 'Flux handoff phases overlap selected checks and wait for every result.\n'

# The deploy selects only the handoff that still moves resources, and passes a
# refusal on.
action="${root}/.github/actions/deploy-prod/action.yml"
step_run() { step="$1" yq -er '.runs.steps[] | select(.id == strenv(step) or .name == strenv(step)) | .run' "${action}"; }
step_run verify_flux_handoff_protection >"${work}/deploy-handoff.sh"
for selection in VERIFY_AGENT_HANDOFF VERIFY_TENANT_HANDOFF; do
  [[ "$(name="${selection}" yq -r '.runs.steps[] | select(.id == "verify_flux_handoff_protection") | .env[strenv(name)]' "${action}")" == false ]]
done

deploy_handoff() (
  cd "${work}"
  export VERIFY_AGENT_HANDOFF=false VERIFY_TENANT_HANDOFF=false VERIFY_TESTKUBE_HANDOFF=true
  export REQUIRE_OVERLAP=false GITHUB_OUTPUT="${work}/outputs"
  timeout 8s bash -euo pipefail ./deploy-handoff.sh
)

deploy_handoff
test -f "${RUNNER_TEMP}/before-publish.testkube.finished"
test ! -e "${RUNNER_TEMP}/before-publish.agents.started"
grep -Fxq 'testkube=true' "${work}/outputs"
rm "${work}/outputs"
if FAIL_GROUP=testkube deploy_handoff; then
  printf 'The deploy step succeeded despite an ownership refusal\n' >&2
  exit 1
fi
test ! -e "${work}/outputs"

# The compile runs beside later steps, and neither its failure nor its time can
# fail the deploy.
mkdir "${work}/bin"
cat >"${work}/bin/go" <<'STUB'
#!/usr/bin/env bash
set -euo pipefail
[[ "$*" == 'build -o /dev/null ./scripts/migrate-longhorn-v2' ]]
touch "${RUNNER_TEMP}/publication-build.started"
for ((attempt = 0; attempt < 200; attempt++)); do
  [[ -f "${RUNNER_TEMP}/publication-build.release" ]] && break
  sleep 0.02
done
touch "${RUNNER_TEMP}/publication-build.finished"
exit 19
STUB
chmod +x "${work}/bin/go"
step_run publication_build >"${work}/start-build.sh"
step_run '🔥 Wait for the publication check to compile' >"${work}/wait-build.sh"
(
  export PATH="${work}/bin:${PATH}" GITHUB_OUTPUT="${work}/outputs"
  cd "${work}"
  bash -euo pipefail ./start-build.sh
  test ! -e "${RUNNER_TEMP}/publication-build.finished"
  touch "${RUNNER_TEMP}/publication-build.release"
  PUBLICATION_BUILD_PID="$(sed -n 's/^pid=//p' "${work}/outputs")"
  [[ "${PUBLICATION_BUILD_PID}" =~ ^[0-9]+$ ]]
  export PUBLICATION_BUILD_PID
  bash -euo pipefail ./wait-build.sh
)
test -f "${RUNNER_TEMP}/publication-build.finished"
printf 'The publication check compiles beside the setup steps and cannot fail them.\n'
