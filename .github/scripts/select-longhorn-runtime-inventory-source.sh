#!/usr/bin/env bash
# Bind an operation to current main when its reviewed inputs still match.
set -euo pipefail

refuse() {
  printf 'LONGHORN_RUNTIME_SOURCE=HOLD: %s\n' "$1" >&2
  exit 1
}

[[ "${GITHUB_ACTIONS:-}" == true && "${GITHUB_EVENT_NAME:-}" == workflow_dispatch &&
  "${GITHUB_REF:-}" == refs/heads/main && "${GITHUB_REPOSITORY:-}" == devantler-tech/platform &&
  "${GITHUB_RUN_ATTEMPT:-}" == 1 &&
  -n "${GH_TOKEN:-}" &&
  -n "${GITHUB_WORKSPACE:-}" && "${GITHUB_SHA:-}" =~ ^[0-9a-f]{40}$ ]] ||
  refuse 'the confirmed first-attempt main workflow is required'
[[ -z "${LONGHORN_V2_NODE:-}" || "${LONGHORN_V2_OPERATION:-}" == observe-retained-v2-capacity ||
  "${LONGHORN_V2_OPERATION:-}" == observe-attached-v2-capacity ]] ||
  refuse 'the operation does not accept a node selector'
case "${LONGHORN_V2_OPERATION:-}" in
  inventory-v1-runtime | observe-fleetdm-mysql-v2)
    [[ -z "${LONGHORN_V2_DATABASE:-}" && "${LONGHORN_V2_CONFIRM:-}" == "$LONGHORN_V2_OPERATION" ]] ||
      refuse 'the exact observation confirmation is required'
    observation_input=''
    [[ "$LONGHORN_V2_OPERATION" != observe-fleetdm-mysql-v2 ]] || observation_input=ksail.prod.yaml
    ;;
  observe-cnpg-proof-retirement)
    [[ "${LONGHORN_V2_DATABASE:-}" =~ ^(customer-identity-db|umami-db|wedding-db)$ &&
      "${LONGHORN_V2_CONFIRM:-}" == "$LONGHORN_V2_OPERATION:$LONGHORN_V2_DATABASE" ]] ||
      refuse 'the exact database proof observation is required'
    observation_input=scripts/resolve-prod-convergence
    ;;
  observe-absent-provider-metadata)
    [[ -z "${LONGHORN_V2_DATABASE:-}" &&
      "${LONGHORN_V2_CONFIRM:-}" =~ ^observe-absent-provider-metadata:(spire|openbao)$ ]] ||
      refuse 'the exact absent-provider observation is required'
    ;;
  observe-retained-v2-capacity)
    [[ "${LONGHORN_V2_NODE:-}" == temporary-v2-1 && -z "${LONGHORN_V2_DATABASE:-}" &&
      "${LONGHORN_V2_CONFIRM:-}" == observe-retained-v2-capacity:temporary-v2-1 ]] ||
      refuse 'the exact retained disk observation is required'
    ;;
  observe-attached-v2-capacity)
    [[ "${LONGHORN_V2_NODE:-}" =~ ^temporary-v1-[12]$ && -z "${LONGHORN_V2_DATABASE:-}" &&
      "${LONGHORN_V2_CONFIRM:-}" =~ ^observe-attached-v2-capacity:${LONGHORN_V2_NODE}:[1-9][0-9]{0,18}:[a-f0-9]{40}:[1-9][0-9]{1,4}$ ]] ||
      refuse 'the exact attached disk observation is required'
    ;;
  observe-v2-database-stream-recovery)
    [[ "${LONGHORN_V2_DATABASE:-}" =~ ^(substrate-db|kagent-db)$ &&
      "${LONGHORN_V2_CONFIRM:-}" == "$LONGHORN_V2_OPERATION:$LONGHORN_V2_DATABASE" ]] ||
      refuse 'the exact streaming recovery source observation is required'
    ;;
  backup-v2-database-stream)
    [[ "${LONGHORN_V2_DATABASE:-}" =~ ^(substrate-db|kagent-db)$ &&
      "${LONGHORN_V2_CONFIRM:-}" =~ ^backup-v2-database-stream:${LONGHORN_V2_DATABASE}:[0-9a-f]{64}:prod-worker-[123]$ ]] ||
      refuse 'the exact streaming recovery binding and worker are required'
    ;;
  retire-unstarted-v2-database-stream)
    uid_re='[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}'
    [[ "${LONGHORN_V2_DATABASE:-}" =~ ^(substrate-db|kagent-db)$ &&
      "${LONGHORN_V2_CONFIRM:-}" =~ ^retire-unstarted-v2-database-stream:${LONGHORN_V2_DATABASE}:[1-9][0-9]{0,18}:[a-f0-9]{40}:${uid_re}$ ]] ||
      refuse 'the exact unstarted streaming recovery journal is required'
    ;;
  observe-rustfs-v2)
    [[ -z "${LONGHORN_V2_NODE:-}" && -z "${LONGHORN_V2_DATABASE:-}" &&
      "${LONGHORN_V2_CONFIRM:-}" == observe-rustfs-v2 ]] ||
      refuse 'the exact RustFS observation confirmation is required'
    ;;
  stage-rustfs-v2)
    [[ -z "${LONGHORN_V2_NODE:-}" && -z "${LONGHORN_V2_DATABASE:-}" &&
      "${LONGHORN_V2_CONFIRM:-}" =~ ^stage-rustfs-v2:[0-9a-f]{64}$ ]] ||
      refuse 'the exact RustFS observation digest is required'
    ;;
  resume-coroot-clickhouse-v2)
    [[ -z "${LONGHORN_V2_DATABASE:-}" &&
      "${LONGHORN_V2_CONFIRM:-}" =~ ^resume-coroot-clickhouse-v2:[01]:[0-9a-f]{64}:[1-9][0-9]{0,18}$ ]] ||
      refuse 'the exact ClickHouse member, observation digest and interrupted run are required'
    ;;
  resume-fleetdm-mysql-v2)
    [[ -z "${LONGHORN_V2_DATABASE:-}" && "${LONGHORN_V2_CONFIRM:-}" =~ ^resume-fleetdm-mysql-v2:[1-9][0-9]{0,18}$ ]] ||
      refuse 'the exact FleetDM recovery run is required'
    ;;
  *) refuse 'the operation cannot follow current main after dispatch' ;;
esac

checkout_git() {
  env -u GIT_DIR -u GIT_WORK_TREE -u GIT_COMMON_DIR \
    git --no-replace-objects -C "$GITHUB_WORKSPACE" "$@"
}

original="$(checkout_git rev-parse --verify 'HEAD^{commit}')" || refuse 'cannot identify the tested checkout'
checkout_status="$(checkout_git status --porcelain=v1 --untracked-files=all)" || refuse 'cannot inspect the tested checkout'
[[ "$original" == "$GITHUB_SHA" && -z "$checkout_status" ]] || refuse 'tested checkout changed'
origin="$(checkout_git config --local --get remote.origin.url)" || refuse 'cannot identify the workflow origin'
[[ "$origin" == https://github.com/devantler-tech/platform || "$origin" == https://github.com/devantler-tech/platform.git ]] ||
  refuse 'unexpected workflow origin'

response="$(timeout 30s gh api --hostname github.com --method GET repos/devantler-tech/platform/git/ref/heads/main)" ||
  refuse 'cannot read current main'
current="$(jq -ser '
  select(length == 1) | .[0] | select(.ref == "refs/heads/main" and .object.type == "commit")
  | .object.sha | select(type == "string" and test("^[0-9a-f]{40}$"))
' <<<"$response")" || refuse 'main ref is unverified'
if [[ "$original" == "$current" ]]; then
  printf '%s\n' "$current"
  exit 0
fi

response="$(timeout 30s gh api --hostname github.com --method GET "repos/devantler-tech/platform/commits/$current")" ||
  refuse 'cannot read the current commit verification'
jq -se --arg sha "$current" '
  length == 1 and .[0].sha == $sha and .[0].commit.verification.verified == true
' <<<"$response" >/dev/null || refuse 'current commit signature is unverified'

timeout 60s env -u GIT_DIR -u GIT_WORK_TREE -u GIT_COMMON_DIR \
  git --no-replace-objects -C "$GITHUB_WORKSPACE" fetch --quiet --depth=64 --no-tags --no-write-fetch-head \
  origin +refs/heads/main:refs/remotes/origin/main || refuse 'cannot fetch current main'
[[ "$(checkout_git rev-parse --verify 'refs/remotes/origin/main^{commit}')" == "$current" ]] ||
  refuse 'main moved during fetch'
checkout_git merge-base --is-ancestor "$original" "$current" ||
  refuse 'current main does not extend the tested revision'

if [[ "$LONGHORN_V2_OPERATION" == resume-fleetdm-mysql-v2 ]]; then
  # A writer follows only these unrelated app or documentation changes. The
  # live production digest, roots, and FleetDM source are requalified next.
  checkout_git diff --quiet --no-ext-diff "$original" "$current" -- . \
    ':(exclude)README.md' ':(exclude)docs' \
    ':(exclude)k8s/bases/apps/data-product-controller' \
    ':(exclude)k8s/bases/apps/umami' ':(exclude)k8s/providers/hetzner/apps/umami' \
    ':(exclude)scripts/tests/test-umami-provisioning-bootstrap.sh' ||
    refuse 'the tested FleetDM writer or production scope changed'
else
  storage_inputs=()
  case "$LONGHORN_V2_OPERATION" in
    observe-absent-provider-metadata)
      storage_inputs=(ksail.prod.yaml k8s talos scripts/resolve-prod-convergence
        .github/workflows/ci.yaml .github/workflows/validate-main.yaml .github/actions/deploy-prod)
      ;;
    observe-retained-v2-capacity | observe-attached-v2-capacity)
      storage_inputs=(scripts/resolve-prod-convergence ksail.prod.yaml talos
        k8s/clusters/base k8s/clusters/prod k8s/bases/infrastructure/cluster-policies
        k8s/bases/infrastructure/controllers/longhorn k8s/bases/components/longhorn-platform-runtime
        k8s/bases/components/longhorn-v2-only
        k8s/providers/hetzner/infrastructure)
      ;;
    stage-rustfs-v2 | observe-rustfs-v2)
      storage_inputs=(scripts/resolve-prod-convergence ksail.prod.yaml
        k8s/clusters/prod k8s/bases/infrastructure/substrate k8s/providers/hetzner/infrastructure)
      ;;
    resume-coroot-clickhouse-v2)
      storage_inputs=(scripts/resolve-prod-convergence ksail.prod.yaml
        k8s/clusters/base k8s/clusters/prod k8s/bases/infrastructure/cluster-policies
        k8s/bases/infrastructure/coroot k8s/bases/infrastructure/controllers/coroot
        k8s/bases/infrastructure/controllers/cilium k8s/bases/infrastructure/controllers/velero
        k8s/bases/infrastructure/velero k8s/providers/hetzner/infrastructure)
      ;;
    observe-v2-database-stream-recovery | backup-v2-database-stream | retire-unstarted-v2-database-stream)
      storage_inputs=(scripts/resolve-prod-convergence ksail.prod.yaml talos
        k8s/bases/components/longhorn-platform-runtime k8s/bases/components/longhorn-v2-only
        k8s/clusters/base k8s/clusters/prod k8s/bases/infrastructure/cluster-policies
        k8s/bases/infrastructure/substrate k8s/bases/infrastructure/kagent
        k8s/bases/infrastructure/controllers/cloudnative-pg k8s/bases/infrastructure/controllers/cilium
        k8s/bases/infrastructure/controllers/substrate k8s/bases/infrastructure/controllers/kagent
        k8s/providers/hetzner/infrastructure/kustomization.yaml
        k8s/providers/hetzner/infrastructure/controllers/kustomization.yaml
        k8s/providers/hetzner/infrastructure/controllers/cilium
        k8s/providers/hetzner/infrastructure/controllers/longhorn
        k8s/providers/hetzner/infrastructure/substrate k8s/providers/hetzner/infrastructure/kagent
        k8s/providers/hetzner/infrastructure/cluster-policies)
      ;;
  esac
  checkout_git diff --quiet --no-ext-diff "$original" "$current" -- \
    .github/workflows/prepare-longhorn-v2-node.yaml \
    .github/scripts/select-longhorn-runtime-inventory-source.sh .github/scripts/setup-talosctl.sh .github/scripts/release-asset-download.shlib \
    scripts/verify-prod-recovery-source.sh \
    scripts/use-prod-stable-api-endpoint.sh \
    scripts/migrate-longhorn-v2 internal vendor go.mod go.sum go.work go.work.sum ${observation_input:+"$observation_input"} \
    ${storage_inputs[@]+"${storage_inputs[@]}"} ||
    refuse 'the operation or its protected inputs differ from the tested revision'
fi
checkout_git switch --quiet --detach "$current" || refuse 'cannot bind the runner checkout to current main'
printf '%s\n' "$current"
