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
if [[ "${REQUIRE_BUILD_OVERLAP:-false}" == true ]]; then
  build_ready=publication-build.status
  if [[ "${HOLD_BUILD:-false}" == true ]]; then build_ready=publication-build.overlapped; fi
  for ((attempt = 0; attempt < 200; attempt++)); do
    [[ -f "${RUNNER_TEMP}/${build_ready}" ]] && break
    sleep 0.02
  done
  ((attempt < 200))
fi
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

mkdir "${work}/bin"
cat >"${work}/bin/go" <<'STUB'
#!/usr/bin/env bash
set -euo pipefail
[[ "$*" == 'build -p 2 -o /dev/null ./scripts/migrate-longhorn-v2' ]]
trap 'touch "${RUNNER_TEMP}/publication-build.stopped"; exit 143' TERM
trap 'printf "%s\n" "$?" >"${RUNNER_TEMP}/publication-build.status"' EXIT
touch "${RUNNER_TEMP}/publication-build.started"
for ((attempt = 0; attempt < 200; attempt++)); do
  [[ -f "${RUNNER_TEMP}/before-publish.agents.started" ]] && break
  sleep 0.02
done
((attempt < 200))
touch "${RUNNER_TEMP}/publication-build.overlapped"
if [[ "${HOLD_BUILD:-false}" == true ]]; then sleep 300; fi
exit 19
STUB
chmod +x "${work}/bin/go"
yq -r '.runs.steps[] | select(.id == "verify_flux_handoff_protection") | .run' \
  "${root}/.github/actions/deploy-prod/action.yml" >"${work}/deploy-handoff.sh"

deploy_handoff() (
  cd "${work}"
  export PATH="${work}/bin:${PATH}" GITHUB_OUTPUT="${work}/outputs"
  timeout 8s bash -euo pipefail ./deploy-handoff.sh
)

export VERIFY_TENANT_HANDOFF=false VERIFY_TESTKUBE_HANDOFF=false REQUIRE_OVERLAP=false
rm -f "${RUNNER_TEMP}"/before-publish.agents.{started,finished}
VERIFY_AGENT_HANDOFF=true REQUIRE_BUILD_OVERLAP=true deploy_handoff
test -f "${RUNNER_TEMP}/publication-build.overlapped"
grep -Fxq '19' "${RUNNER_TEMP}/publication-build.status"
grep -Fxq 'agents=true' "${work}/outputs"

rm -f "${RUNNER_TEMP}"/before-publish.agents.{started,finished} \
  "${RUNNER_TEMP}"/publication-build.{started,overlapped,stopped,status} "${work}/outputs"
if VERIFY_AGENT_HANDOFF=true REQUIRE_BUILD_OVERLAP=true HOLD_BUILD=true FAIL_GROUP=agents deploy_handoff; then
  printf 'The deploy step succeeded despite an ownership refusal\n' >&2
  exit 1
else
  [[ "$?" == 1 ]]
fi
test -f "${RUNNER_TEMP}/publication-build.stopped"
test ! -e "${work}/outputs"

rm -f "${RUNNER_TEMP}/publication-build.started"
VERIFY_AGENT_HANDOFF=false deploy_handoff
test ! -e "${RUNNER_TEMP}/publication-build.started"
printf 'Build warm-up overlaps the ownership check and keeps its failure behavior.\n'
