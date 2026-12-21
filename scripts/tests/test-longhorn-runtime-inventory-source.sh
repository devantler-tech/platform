#!/usr/bin/env bash
# Exercise source selection with two reviewed revisions in a disposable Git repository.
set -euo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
fixture="$(mktemp -d)"
trap 'rm -rf "$fixture"' EXIT
mkdir -p "$fixture/bin"
upstream="$fixture/upstream"
export GITHUB_WORKSPACE="$fixture/checkout"

git init -q -b main "$upstream"
git -C "$upstream" config user.name Fixture
git -C "$upstream" config user.email fixture@example.invalid
git -C "$upstream" config commit.gpgsign false
mkdir -p "$upstream/internal/runtime" "$upstream/.github/workflows"
printf 'original library\n' >"$upstream/internal/runtime/input.txt"
printf 'original workflow\n' >"$upstream/.github/workflows/prepare-longhorn-v2-node.yaml"
printf 'workerCapacity: 10\n' >"$upstream/ksail.prod.yaml"
git -C "$upstream" add -- internal/runtime/input.txt .github/workflows/prepare-longhorn-v2-node.yaml ksail.prod.yaml
git -C "$upstream" commit -qm baseline
original="$(git -C "$upstream" rev-parse HEAD)"
git clone -q --depth=1 "file://$upstream" "$GITHUB_WORKSPACE"
git -C "$GITHUB_WORKSPACE" remote set-url origin https://github.com/devantler-tech/platform.git
git -C "$GITHUB_WORKSPACE" config "url.$upstream.insteadOf" https://github.com/devantler-tech/platform.git
git -C "$GITHUB_WORKSPACE" switch -q --detach "$original"

cat >"$fixture/bin/gh" <<'GH'
#!/usr/bin/env bash
set -euo pipefail
main="$(git -C "$FIXTURE_UPSTREAM" rev-parse refs/heads/main)"
case "${!#}" in
  repos/devantler-tech/platform/git/ref/heads/main)
    printf '{"ref":"refs/heads/main","object":{"type":"commit","sha":"%s"}}\n' "$main"
    ;;
  "repos/devantler-tech/platform/commits/$main")
    printf '{"sha":"%s","commit":{"verification":{"verified":%s}}}\n' "$main" "${FIXTURE_VERIFIED:-true}"
    ;;
  *) exit 42 ;;
esac
GH
chmod +x "$fixture/bin/gh"
export PATH="$fixture/bin:$PATH" FIXTURE_UPSTREAM="$upstream"
export GITHUB_ACTIONS=true GITHUB_EVENT_NAME=workflow_dispatch GITHUB_REF=refs/heads/main
export GITHUB_REPOSITORY=devantler-tech/platform GITHUB_RUN_ATTEMPT=1 GITHUB_SHA="$original"
export LONGHORN_V2_OPERATION=inventory-v1-runtime LONGHORN_V2_CONFIRM=inventory-v1-runtime
export GH_TOKEN=fixture-token

select_source() {
  bash "$root/.github/scripts/select-longhorn-runtime-inventory-source.sh"
}

must_refuse() {
  local label="$1"
  if select_source >"$fixture/log" 2>&1; then
    printf 'FAIL: accepted %s\n' "$label" >&2
    exit 1
  fi
  [[ "$(git -C "$GITHUB_WORKSPACE" rev-parse HEAD)" == "$original" ]]
  printf 'PASS: refused %s without changing checkout\n' "$label"
}

[[ "$(select_source)" == "$original" ]]
printf 'Unrelated documentation\n' >"$upstream/README.md"
git -C "$upstream" add -- README.md
git -C "$upstream" commit -qm unrelated
current="$(git -C "$upstream" rev-parse HEAD)"
[[ "$(select_source)" == "$current" ]]
[[ "$(git -C "$GITHUB_WORKSPACE" rev-parse HEAD)" == "$current" ]]
printf 'PASS: current reviewed source selected when all inventory inputs match\n'
git -C "$GITHUB_WORKSPACE" switch -q --detach "$original"

export LONGHORN_V2_OPERATION=observe-absent-provider-metadata
for target in spire openbao; do
  export LONGHORN_V2_CONFIRM=observe-absent-provider-metadata:$target
  [[ "$(select_source)" == "$current" ]]
  [[ "$(git -C "$GITHUB_WORKSPACE" rev-parse HEAD)" == "$current" ]]
  git -C "$GITHUB_WORKSPACE" switch -q --detach "$original"
done
printf 'PASS: both absent-provider reads follow unrelated reviewed changes\n'
export LONGHORN_V2_CONFIRM=observe-absent-provider-metadata:other
must_refuse "an absent-provider observation outside both reviewed scopes"
export LONGHORN_V2_CONFIRM=observe-absent-provider-metadata:spire
mkdir -p "$upstream/k8s/bases/infrastructure/openbao"
printf 'changed archive placement\n' >"$upstream/k8s/bases/infrastructure/openbao/storage.yaml"
git -C "$upstream" add -- k8s/bases/infrastructure/openbao/storage.yaml
git -C "$upstream" commit -qm change-archive-placement
must_refuse "an absent-provider observation after a storage manifest change"
git -C "$upstream" rm -q -- k8s/bases/infrastructure/openbao/storage.yaml
git -C "$upstream" commit -qm restore-archive-placement
current="$(git -C "$upstream" rev-parse HEAD)"
export LONGHORN_V2_OPERATION=retire-absent-provider-metadata
retirement_digest=$(printf 'a%.0s' {1..64})
export LONGHORN_V2_CONFIRM=retire-absent-provider-metadata:openbao:$retirement_digest
must_refuse "an absent-provider retirement following a successor"

export LONGHORN_V2_OPERATION=observe-fleetdm-mysql-v2 LONGHORN_V2_CONFIRM=observe-fleetdm-mysql-v2
[[ "$(select_source)" == "$current" ]]
[[ "$(git -C "$GITHUB_WORKSPACE" rev-parse HEAD)" == "$current" ]]
printf 'PASS: FleetDM can observe the current main after an unrelated queued change\n'
git -C "$GITHUB_WORKSPACE" switch -q --detach "$original"

export LONGHORN_V2_OPERATION=observe-rustfs-v2 LONGHORN_V2_CONFIRM=observe-rustfs-v2
[[ "$(select_source)" == "$current" ]]
[[ "$(git -C "$GITHUB_WORKSPACE" rev-parse HEAD)" == "$current" ]]
printf 'PASS: RustFS observation follows an unrelated signed change\n'
git -C "$GITHUB_WORKSPACE" switch -q --detach "$original"
export LONGHORN_V2_CONFIRM=stage-rustfs-v2
must_refuse "RustFS observation with an unrelated confirmation"

rustfs_digest=$(printf 'b%.0s' {1..64})
export LONGHORN_V2_OPERATION=stage-rustfs-v2 LONGHORN_V2_CONFIRM=stage-rustfs-v2:$rustfs_digest
[[ "$(select_source)" == "$current" ]]
[[ "$(git -C "$GITHUB_WORKSPACE" rev-parse HEAD)" == "$current" ]]
printf 'PASS: RustFS staging follows an unrelated signed change\n'
git -C "$GITHUB_WORKSPACE" switch -q --detach "$original"
export LONGHORN_V2_CONFIRM=stage-rustfs-v2:invalid
must_refuse "RustFS staging without a verified observation digest"
export LONGHORN_V2_CONFIRM=stage-rustfs-v2:$rustfs_digest
mkdir -p "$upstream/k8s/bases/infrastructure/substrate"
printf 'changed RustFS placement\n' >"$upstream/k8s/bases/infrastructure/substrate/storage.yaml"
git -C "$upstream" add -- k8s/bases/infrastructure/substrate/storage.yaml
git -C "$upstream" commit -qm change-rustfs-placement
must_refuse "changed RustFS production inputs"
export LONGHORN_V2_OPERATION=observe-rustfs-v2 LONGHORN_V2_CONFIRM=observe-rustfs-v2
must_refuse "RustFS observation after a changed production input"
git -C "$upstream" rm -q -- k8s/bases/infrastructure/substrate/storage.yaml
git -C "$upstream" commit -qm restore-rustfs-placement
current="$(git -C "$upstream" rev-parse HEAD)"

clickhouse_confirmation=resume-coroot-clickhouse-v2:1:$rustfs_digest:12345678901
export LONGHORN_V2_OPERATION=resume-coroot-clickhouse-v2 LONGHORN_V2_CONFIRM="$clickhouse_confirmation"
[[ "$(select_source)" == "$current" ]]
[[ "$(git -C "$GITHUB_WORKSPACE" rev-parse HEAD)" == "$current" ]]
printf 'PASS: ClickHouse recovery follows an unrelated signed change\n'
git -C "$GITHUB_WORKSPACE" switch -q --detach "$original"
export LONGHORN_V2_CONFIRM=resume-coroot-clickhouse-v2:2:$rustfs_digest:12345678901
must_refuse "ClickHouse recovery for an unknown ordinal"
export LONGHORN_V2_CONFIRM="$clickhouse_confirmation"
mkdir -p "$upstream/k8s/providers/hetzner/infrastructure/coroot"
printf 'changed ClickHouse placement\n' >"$upstream/k8s/providers/hetzner/infrastructure/coroot/storage.yaml"
git -C "$upstream" add -- k8s/providers/hetzner/infrastructure/coroot/storage.yaml
git -C "$upstream" commit -qm change-clickhouse-placement
must_refuse "changed ClickHouse production inputs"
git -C "$upstream" rm -q -- k8s/providers/hetzner/infrastructure/coroot/storage.yaml
git -C "$upstream" commit -qm restore-clickhouse-placement
current="$(git -C "$upstream" rev-parse HEAD)"

export LONGHORN_V2_OPERATION=retire-unstarted-v2-database-stream LONGHORN_V2_DATABASE=substrate-db
cleanup_prefix="retire-unstarted-v2-database-stream:substrate-db:12345678901:$original"
cleanup_confirmation="$cleanup_prefix:$retirement_digest"
export LONGHORN_V2_CONFIRM="$cleanup_confirmation"
[[ "$(select_source)" == "$current" ]]
[[ "$(git -C "$GITHUB_WORKSPACE" rev-parse HEAD)" == "$current" ]]
printf 'PASS: unstarted database cleanup follows an unrelated signed change\n'
git -C "$GITHUB_WORKSPACE" switch -q --detach "$original"
export LONGHORN_V2_CONFIRM="$cleanup_prefix:3a123456-1111-4444-8444-111111111111"
must_refuse "unstarted database cleanup with a raw journal identity"
export LONGHORN_V2_CONFIRM=retire-unstarted-v2-database-stream:substrate-db
must_refuse "unstarted database cleanup without the exact old run and journal identity"
export LONGHORN_V2_CONFIRM="$cleanup_confirmation"
mkdir -p "$upstream/k8s/providers/hetzner/infrastructure/controllers/longhorn"
printf 'changed storage placement\n' >"$upstream/k8s/providers/hetzner/infrastructure/controllers/longhorn/storage.yaml"
git -C "$upstream" add -- k8s/providers/hetzner/infrastructure/controllers/longhorn/storage.yaml
git -C "$upstream" commit -qm change-database-storage-input
must_refuse "unstarted cleanup after a Longhorn placement change"
git -C "$upstream" rm -q -- k8s/providers/hetzner/infrastructure/controllers/longhorn/storage.yaml
git -C "$upstream" commit -qm restore-database-storage-input
current="$(git -C "$upstream" rev-parse HEAD)"

export LONGHORN_V2_OPERATION=observe-v2-database-stream-recovery
export LONGHORN_V2_CONFIRM=observe-v2-database-stream-recovery:substrate-db
[[ "$(select_source)" == "$current" ]]
git -C "$GITHUB_WORKSPACE" switch -q --detach "$original"
mkdir -p "$upstream/k8s/bases/infrastructure/controllers/cloudnative-pg"
printf 'changed database controller\n' >"$upstream/k8s/bases/infrastructure/controllers/cloudnative-pg/helm-release.yaml"
git -C "$upstream" add -- k8s/bases/infrastructure/controllers/cloudnative-pg/helm-release.yaml
git -C "$upstream" commit -qm change-cnpg-controller
must_refuse "database observation after a CloudNativePG controller change"
git -C "$upstream" rm -q -- k8s/bases/infrastructure/controllers/cloudnative-pg/helm-release.yaml
git -C "$upstream" commit -qm restore-cnpg-controller
current="$(git -C "$upstream" rev-parse HEAD)"

export LONGHORN_V2_OPERATION=backup-v2-database-stream
export LONGHORN_V2_CONFIRM="backup-v2-database-stream:substrate-db:$rustfs_digest:prod-worker-1"
[[ "$(select_source)" == "$current" ]]
git -C "$GITHUB_WORKSPACE" switch -q --detach "$original"

cilium_patch=k8s/providers/hetzner/infrastructure/controllers/cilium/patches/enforce-wireguard-strict-mode.yaml
mkdir -p "$upstream/${cilium_patch%/*}"
printf 'changed Cilium overlay\n' >"$upstream/$cilium_patch"
git -C "$upstream" add -- "$cilium_patch"
git -C "$upstream" commit -qm change-cilium-overlay
must_refuse "database backup after a production Cilium overlay change"
git -C "$upstream" rm -q -- "$cilium_patch"
git -C "$upstream" commit -qm restore-cilium-overlay

mkdir -p "$upstream/k8s/bases/components/longhorn-platform-runtime"
printf "changed component chart pin\\n" >"$upstream/k8s/bases/components/longhorn-platform-runtime/oci-repository.yaml"
git -C "$upstream" add -- k8s/bases/components/longhorn-platform-runtime/oci-repository.yaml
git -C "$upstream" commit -qm change-longhorn-runtime-component
must_refuse "database backup after a Longhorn runtime component change"
git -C "$upstream" rm -q -- k8s/bases/components/longhorn-platform-runtime/oci-repository.yaml
git -C "$upstream" commit -qm restore-longhorn-runtime-component
current="$(git -C "$upstream" rev-parse HEAD)"
export LONGHORN_V2_CONFIRM="backup-v2-database-stream:substrate-db:$rustfs_digest:prod-worker-4"
must_refuse "database backup on an unreviewed host"
unset LONGHORN_V2_DATABASE

export LONGHORN_V2_OPERATION=observe-retained-v2-capacity LONGHORN_V2_NODE=temporary-v2-1
export LONGHORN_V2_CONFIRM=observe-retained-v2-capacity:temporary-v2-1
[[ "$(select_source)" == "$current" ]]
[[ "$(git -C "$GITHUB_WORKSPACE" rev-parse HEAD)" == "$current" ]]
printf 'PASS: retained disk observation follows an unrelated signed change\n'
git -C "$GITHUB_WORKSPACE" switch -q --detach "$original"
export LONGHORN_V2_NODE=temporary-v2-2
must_refuse "retained disk observation for a different node binding"
export LONGHORN_V2_NODE=temporary-v2-1 LONGHORN_V2_DATABASE=kagent-db
must_refuse "retained disk observation with an unrelated database"
unset LONGHORN_V2_DATABASE
export LONGHORN_V2_CONFIRM=register-retained-v2-capacity:temporary-v2-1
must_refuse "retained disk observation with the registration confirmation"
export LONGHORN_V2_OPERATION=register-retained-v2-capacity
must_refuse "retained disk registration rebinding"
export LONGHORN_V2_OPERATION=inventory-v1-runtime LONGHORN_V2_CONFIRM=inventory-v1-runtime
must_refuse "a V1 inventory with a retained disk node selector"
export LONGHORN_V2_OPERATION=observe-retained-v2-capacity LONGHORN_V2_CONFIRM=observe-retained-v2-capacity:temporary-v2-1
mkdir -p "$upstream/talos/workers"
printf 'changed retained worker layout\n' >"$upstream/talos/workers/storage.yaml"
git -C "$upstream" add -- talos/workers/storage.yaml
git -C "$upstream" commit -qm change-retained-worker-layout
must_refuse "retained disk observation after a Talos worker layout change"
git -C "$upstream" rm -q -- talos/workers/storage.yaml
git -C "$upstream" commit -qm restore-retained-worker-layout
unset LONGHORN_V2_NODE
current="$(git -C "$upstream" rev-parse HEAD)"

export LONGHORN_V2_OPERATION=observe-attached-v2-capacity LONGHORN_V2_NODE=temporary-v1-1
export LONGHORN_V2_CONFIRM="observe-attached-v2-capacity:temporary-v1-1:123:$original:49"
[[ "$(select_source)" == "$current" ]]
[[ "$(git -C "$GITHUB_WORKSPACE" rev-parse HEAD)" == "$current" ]]
printf 'PASS: attached disk observation follows an unrelated signed change\n'
git -C "$GITHUB_WORKSPACE" switch -q --detach "$original"
export LONGHORN_V2_NODE=temporary-v1-2
must_refuse "attached disk observation with a mismatched worker"
export LONGHORN_V2_NODE=temporary-v1-1
mkdir -p "$upstream/talos/workers"
printf 'changed attached disk worker layout\n' >"$upstream/talos/workers/storage.yaml"
git -C "$upstream" add -- talos/workers/storage.yaml
git -C "$upstream" commit -qm change-attached-worker-layout
must_refuse "attached disk observation after a Talos worker layout change"
git -C "$upstream" rm -q -- talos/workers/storage.yaml
git -C "$upstream" commit -qm restore-attached-worker-layout
unset LONGHORN_V2_NODE
current="$(git -C "$upstream" rev-parse HEAD)"

export LONGHORN_V2_OPERATION=observe-cnpg-proof-retirement LONGHORN_V2_DATABASE=customer-identity-db
export LONGHORN_V2_CONFIRM=observe-cnpg-proof-retirement:customer-identity-db
[[ "$(select_source)" == "$current" ]]
[[ "$(git -C "$GITHUB_WORKSPACE" rev-parse HEAD)" == "$current" ]]
printf 'PASS: database proof observation follows an unrelated signed change\n'
git -C "$GITHUB_WORKSPACE" switch -q --detach "$original"
mkdir -p "$upstream/scripts/resolve-prod-convergence"
printf 'changed production artifact verifier\n' >"$upstream/scripts/resolve-prod-convergence/input.txt"
git -C "$upstream" add -- scripts/resolve-prod-convergence/input.txt
git -C "$upstream" commit -qm change-artifact-verifier
must_refuse "changed database proof production artifact verifier"
git -C "$upstream" rm -q -- scripts/resolve-prod-convergence/input.txt
git -C "$upstream" commit -qm restore-artifact-verifier
export LONGHORN_V2_CONFIRM=observe-cnpg-proof-retirement:umami-db
must_refuse "a database proof confirmation for a different database"
export LONGHORN_V2_DATABASE=substrate-db LONGHORN_V2_CONFIRM=observe-cnpg-proof-retirement:substrate-db
must_refuse "a database that has no isolated retirement proof"
export LONGHORN_V2_OPERATION=retire-cnpg-proof LONGHORN_V2_DATABASE=customer-identity-db
retirement_digest=$(printf 'a%.0s' {1..64})
export LONGHORN_V2_CONFIRM=retire-cnpg-proof:customer-identity-db:$retirement_digest
must_refuse "a database proof retirement writer"
unset LONGHORN_V2_DATABASE
export LONGHORN_V2_OPERATION=observe-fleetdm-mysql-v2 LONGHORN_V2_CONFIRM=observe-fleetdm-mysql-v2

printf 'workerCapacity: 20\n' >"$upstream/ksail.prod.yaml"
git -C "$upstream" add -- ksail.prod.yaml
git -C "$upstream" commit -qm capacity-change
must_refuse "changed FleetDM capacity configuration"
export LONGHORN_V2_OPERATION=inventory-v1-runtime LONGHORN_V2_CONFIRM=inventory-v1-runtime
capacity_revision="$(git -C "$upstream" rev-parse HEAD)"
[[ "$(select_source)" == "$capacity_revision" ]]
[[ "$(git -C "$GITHUB_WORKSPACE" rev-parse HEAD)" == "$capacity_revision" ]]
printf 'PASS: V1 inventory can observe a change to the FleetDM-only capacity configuration\n'
git -C "$GITHUB_WORKSPACE" switch -q --detach "$original"
git -C "$upstream" restore --source="$original" ksail.prod.yaml
git -C "$upstream" add -- ksail.prod.yaml
git -C "$upstream" commit -qm restore-capacity

export LONGHORN_V2_OPERATION=observe-fleetdm-mysql-v2
export LONGHORN_V2_CONFIRM=inventory-v1-runtime
must_refuse "a FleetDM observation with the inventory confirmation"
export LONGHORN_V2_CONFIRM=observe-fleetdm-mysql-v2 LONGHORN_V2_DATABASE=substrate-db
must_refuse "a FleetDM observation with a different resource target"
unset LONGHORN_V2_DATABASE

export FIXTURE_VERIFIED=false
must_refuse "an unverified main commit"
unset FIXTURE_VERIFIED
export LONGHORN_V2_OPERATION=resume-fleetdm-mysql-v2 LONGHORN_V2_CONFIRM=resume-fleetdm-mysql-v2:12345678901
compatible="$(git -C "$upstream" rev-parse HEAD)"
[[ "$(select_source)" == "$compatible" ]]
[[ "$(git -C "$GITHUB_WORKSPACE" rev-parse HEAD)" == "$compatible" ]]
git -C "$GITHUB_WORKSPACE" switch -q --detach "$original"
printf 'PASS: FleetDM resume can bind an unrelated current release\n'
mkdir -p "$upstream/k8s/bases/infrastructure/fleetdm"
printf 'changed FleetDM\n' >"$upstream/k8s/bases/infrastructure/fleetdm/storage.yaml"
git -C "$upstream" add -- k8s/bases/infrastructure/fleetdm/storage.yaml
git -C "$upstream" commit -qm change-fleetdm
must_refuse "changed FleetDM production input"
git -C "$upstream" rm -q -- k8s/bases/infrastructure/fleetdm/storage.yaml
git -C "$upstream" commit -qm restore-fleetdm
export LONGHORN_V2_CONFIRM=resume-fleetdm-mysql-v2
must_refuse "FleetDM resume without an exact previous run"
export LONGHORN_V2_OPERATION=retain-provider-source LONGHORN_V2_CONFIRM=retain-provider-source
must_refuse "a storage mutation operation"
export LONGHORN_V2_OPERATION=inventory-v1-runtime LONGHORN_V2_CONFIRM=inventory-v1-runtime
printf 'Local state\n' >"$GITHUB_WORKSPACE/local.txt"
must_refuse "a dirty runner checkout"
rm "$GITHUB_WORKSPACE/local.txt"

printf 'changed library\n' >"$upstream/internal/runtime/input.txt"
git -C "$upstream" add -- internal/runtime/input.txt
git -C "$upstream" commit -qm library-change
must_refuse "changed inventory dependencies"
export LONGHORN_V2_OPERATION=observe-fleetdm-mysql-v2 LONGHORN_V2_CONFIRM=observe-fleetdm-mysql-v2
must_refuse "changed FleetDM observation dependencies"
export LONGHORN_V2_OPERATION=observe-cnpg-proof-retirement LONGHORN_V2_DATABASE=wedding-db
export LONGHORN_V2_CONFIRM=observe-cnpg-proof-retirement:wedding-db
must_refuse "changed database proof observation dependencies"
unset LONGHORN_V2_DATABASE
export LONGHORN_V2_OPERATION=inventory-v1-runtime LONGHORN_V2_CONFIRM=inventory-v1-runtime

git -C "$upstream" restore --source="$original" internal/runtime/input.txt
printf 'changed workflow\n' >"$upstream/.github/workflows/prepare-longhorn-v2-node.yaml"
git -C "$upstream" add -- internal/runtime/input.txt .github/workflows/prepare-longhorn-v2-node.yaml
git -C "$upstream" commit -qm workflow-change
must_refuse "a changed protected workflow"

same_tree_without_history="$(git -C "$upstream" commit-tree "$original^{tree}" -m unrelated-history)"
git -C "$upstream" update-ref refs/heads/main "$same_tree_without_history"
must_refuse "a main revision outside the tested history"
