#!/usr/bin/env bash
set -euo pipefail

root_dir=$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)
readback="$root_dir/scripts/verify-talos-schematic-readback.sh"
deploy_action="$root_dir/.github/actions/deploy-prod/action.yml"
ci_workflow="$root_dir/.github/workflows/ci.yaml"

[[ -x "$readback" ]] || {
  printf 'production Talos schematic readback is missing or not executable\n' >&2
  exit 1
}

if ! grep -Fq 'scripts/verify-talos-schematic-readback.sh' "$deploy_action" ||
  ! grep -Fq "'scripts/tests/test-talos-schematic-readback.sh'" "$ci_workflow" ||
  ! grep -Fq 'bash scripts/tests/test-talos-schematic-readback.sh' "$ci_workflow"; then
  printf 'CI and deployment must execute the Talos schematic readback contract\n' >&2
  exit 1
fi

filters=$(yq -r '.jobs.changes.steps[] | select(.id == "filter") | .with.filters' "$ci_workflow")
if ! printf '%s\n' "$filters" | yq -e '.talos[] | select(. == ".github/actions/deploy-prod/**")' - >/dev/null; then
  printf 'changes to the production deploy action must run the Talos readback test in PR CI\n' >&2
  exit 1
fi

update_line=$(grep -nF './scripts/run-ksail-prod.sh cluster update' "$deploy_action" | cut -d: -f1)
stability_line=$(grep -nF './scripts/wait-for-prod-api-stability.sh' "$deploy_action" | cut -d: -f1)
readback_line=$(grep -nF './scripts/verify-talos-schematic-readback.sh' "$deploy_action" | cut -d: -f1)
if [[ -z "$update_line" || -z "$stability_line" || -z "$readback_line" ]] ||
  ((update_line >= stability_line || stability_line >= readback_line)); then
  printf 'schematic readback must follow cluster update and API stability\n' >&2
  exit 1
fi

tmp_dir=$(mktemp -d)
trap 'rm -rf "$tmp_dir"' EXIT
mock_kubectl="$tmp_dir/kubectl"
cat >"$mock_kubectl" <<'MOCK'
#!/usr/bin/env bash
set -euo pipefail
if [[ "$*" == "--context admin@prod --request-timeout=15s get configmap ${MOCK_JOURNAL_NAME:-longhorn-v2-prepare-prod-worker-1} --namespace=longhorn-system -o json" ]]; then
  [[ -n "${MOCK_JOURNAL_FILE:-}" ]] || exit 1
  cat "$MOCK_JOURNAL_FILE"
  exit 0
fi
[[ "$*" == "${MOCK_EXPECTED_ARGS:---context admin@prod --request-timeout=15s get nodes -o json}" ]] || exit 64
if [[ -n "${MOCK_FIRST_NODES_FILE:-}" && ! -f "$MOCK_FIRST_USED_MARKER" ]]; then
  : >"$MOCK_FIRST_USED_MARKER"
  cat "$MOCK_FIRST_NODES_FILE"
  exit 0
fi
cat "$MOCK_NODES_FILE"
MOCK
chmod +x "$mock_kubectl"

# Production no longer has the two old storage pools. The checks for them are proven on a copy
# that still declares them.
with_pools="$tmp_dir/with-pools"
mkdir -p "$with_pools/scripts" "$with_pools/talos"
cp "$readback" "$with_pools/scripts/"
cp "$root_dir/talos/factory-schematic.yaml" "$with_pools/talos/"
yq '.spec.cluster.autoscaler.node.pools += [
  {"name": "autoscale-longhorn-v1", "serverType": "cpx42", "min": 2, "max": 2,
   "labels": {"storage.platform.devantler.tech/migration-pool": "v1"}},
  {"name": "autoscale-longhorn-v2", "serverType": "cpx42", "min": 1, "max": 1,
   "labels": {"storage.platform.devantler.tech/migration-pool": "v2"}}]' \
  "$root_dir/ksail.prod.yaml" >"$with_pools/ksail.prod.yaml"
production_readback=$readback
readback="$with_pools/scripts/verify-talos-schematic-readback.sh"

if command -v sha256sum >/dev/null 2>&1; then
  desired_schematic=$(sha256sum "$root_dir/talos/factory-schematic.yaml" | awk '{print $1}')
else
  desired_schematic=$(shasum -a 256 "$root_dir/talos/factory-schematic.yaml" | awk '{print $1}')
fi
desired_version=$(yq eval '.spec.cluster.talos.version' "$root_dir/ksail.prod.yaml")
desired_workers=$(yq eval '.spec.cluster.workers' "$root_dir/ksail.prod.yaml")

jq -n --arg schematic "$desired_schematic" --arg version "$desired_version" --argjson workers "$desired_workers" '
  def node($name): {
    metadata: {name: $name, annotations: {"extensions.talos.dev/schematic": $schematic}},
    spec: {unschedulable: false},
    status: {nodeInfo: {osImage: ("Talos (" + $version + ")")},
             conditions: [{type: "Ready", status: "True"}]}
  };
  {items: ([
    node("prod-control-plane-2"), node("prod-control-plane-4"), node("prod-control-plane-5")
  ] + [range(1; $workers + 1) | node("prod-worker-" + tostring)] + [
    node("autoscale-cx43-example"),
    (node("autoscale-longhorn-v1-0123456789abcdef") | .metadata.labels = {
      "storage.platform.devantler.tech/migration-pool": "v1",
      "node.kubernetes.io/instance-type": "cpx42"
    }),
    (node("autoscale-longhorn-v1-fedcba9876543210") | .metadata.labels = {
      "storage.platform.devantler.tech/migration-pool": "v1",
      "node.kubernetes.io/instance-type": "cpx42"
    }),
    (node("autoscale-longhorn-v2-0123456789abcdef") | .metadata.labels = {
      "storage.platform.devantler.tech/migration-pool": "v2",
      "node.kubernetes.io/instance-type": "cpx42"
    })
  ])}
' >"$tmp_dir/nodes.json"

run_readback() {
  MOCK_NODES_FILE="$1" KUBECTL_BIN="$mock_kubectl" \
    TALOS_READBACK_ATTEMPTS=1 TALOS_READBACK_INTERVAL_SECONDS=0 bash "$readback"
}

run_readback "$tmp_dir/nodes.json"

# Production itself needs no storage pool, and goes on while the old servers are still there.
jq '.items |= map(select(.metadata.name | startswith("autoscale-longhorn-") | not))' \
  "$tmp_dir/nodes.json" >"$tmp_dir/without-pools.json"
for nodes in nodes without-pools; do
  readback=$production_readback run_readback "$tmp_dir/$nodes.json"
done
MOCK_NODES_FILE="$tmp_dir/nodes.json" \
  MOCK_EXPECTED_ARGS='--context oidc@prod --request-timeout=15s get nodes -o json' \
  KUBE_CONTEXT=oidc@prod KUBECTL_BIN="$mock_kubectl" \
  TALOS_READBACK_ATTEMPTS=1 TALOS_READBACK_INTERVAL_SECONDS=0 bash "$readback"

assert_rejected() {
  local description=$1
  if run_readback "$tmp_dir/changed.json" >/dev/null 2>&1; then
    printf 'readback accepted %s\n' "$description" >&2
    exit 1
  fi
}

jq '.items[4].metadata.annotations["extensions.talos.dev/schematic"] = "stale-extension-only"' \
  "$tmp_dir/nodes.json" >"$tmp_dir/changed.json"
assert_rejected 'a stale static-node schematic'

jq '(.items[] | select(.metadata.name == "autoscale-cx43-example") | .metadata.annotations["extensions.talos.dev/schematic"]) = "stale-extension-only"' \
  "$tmp_dir/nodes.json" >"$tmp_dir/changed.json"
assert_rejected 'a stale autoscaled-node schematic'

jq '.items[0].status.nodeInfo.osImage = "Talos (v1.13.9)"' \
  "$tmp_dir/nodes.json" >"$tmp_dir/changed.json"
assert_rejected 'a stale Talos version'

jq '.items[0].status.conditions[0].status = "False"' \
  "$tmp_dir/nodes.json" >"$tmp_dir/changed.json"
assert_rejected 'a NotReady node'

MOCK_NODES_FILE="$tmp_dir/nodes.json" MOCK_FIRST_NODES_FILE="$tmp_dir/changed.json" \
  MOCK_FIRST_USED_MARKER="$tmp_dir/first-used" KUBECTL_BIN="$mock_kubectl" \
  TALOS_READBACK_ATTEMPTS=2 TALOS_READBACK_INTERVAL_SECONDS=0 bash "$readback"

jq '.items[0].spec.unschedulable = true' \
  "$tmp_dir/nodes.json" >"$tmp_dir/changed.json"
assert_rejected 'a cordoned node'

jq '.items |= map(select(.metadata.name != "prod-worker-1"))' "$tmp_dir/nodes.json" >"$tmp_dir/changed.json"
assert_rejected 'a missing static worker'

jq '.items |= map(select(.metadata.name != "autoscale-longhorn-v1-0123456789abcdef"))' \
  "$tmp_dir/nodes.json" >"$tmp_dir/changed.json"
assert_rejected 'a migration pool below its configured minimum'

jq '.items |= map(select(.metadata.name != "autoscale-longhorn-v2-0123456789abcdef"))' \
  "$tmp_dir/nodes.json" >"$tmp_dir/changed.json"
assert_rejected 'a missing V2 migration worker'

jq '(.items[] | select(.metadata.name == "autoscale-longhorn-v1-0123456789abcdef") | .metadata.labels["storage.platform.devantler.tech/migration-pool"]) = "wrong"' \
  "$tmp_dir/nodes.json" >"$tmp_dir/changed.json"
assert_rejected 'a migration node with the wrong role label'

jq '(.items[] | select(.metadata.name == "autoscale-longhorn-v1-0123456789abcdef") | .metadata.labels["node.kubernetes.io/instance-type"]) = "cx43"' \
  "$tmp_dir/nodes.json" >"$tmp_dir/changed.json"
assert_rejected 'a migration node with the wrong server type'

jq '(.items[] | select(.metadata.name == "autoscale-longhorn-v1-0123456789abcdef") | .status.conditions[0].status) = "False"' \
  "$tmp_dir/nodes.json" >"$tmp_dir/changed.json"
assert_rejected 'an unready migration node'

# The autoscaler names a node "<pool>-%x" of a random 63-bit number, which is not
# zero-padded, so about one node in eight has fewer than 16 hex digits.
jq '(.items[] | select(.metadata.name == "autoscale-longhorn-v1-0123456789abcdef") | .metadata.name) = "autoscale-longhorn-v1-123456789abcdef"' \
  "$tmp_dir/nodes.json" >"$tmp_dir/changed.json"
run_readback "$tmp_dir/changed.json" >/dev/null ||
  {
    printf 'readback rejected a migration node with a 15-digit suffix\n' >&2
    exit 1
  }

jq '(.items[] | select(.metadata.name == "autoscale-longhorn-v1-0123456789abcdef") | .metadata.name) = "autoscale-longhorn-v1-0123456789abcdef0"' \
  "$tmp_dir/nodes.json" >"$tmp_dir/changed.json"
assert_rejected 'a migration node with a 17-digit suffix'

jq '(.items[] | select(.metadata.name == "autoscale-longhorn-v1-0123456789abcdef") | .metadata.name) = "autoscale-longhorn-v1-"' \
  "$tmp_dir/nodes.json" >"$tmp_dir/changed.json"
assert_rejected 'a migration node with no suffix'

journal_for() {
  jq -n --arg phase "$1" --arg uid "$2" '{data: {record: ({schema: 1, target: "prod-worker-1", phase: $phase, nodeUID: $uid} | tojson)}}'
}
jq '(.items[] | select(.metadata.name == "prod-worker-1")) |= (.spec.unschedulable = true | .metadata.uid = "worker-1-uid" |
  .metadata.annotations["storage.platform.devantler.tech/longhorn-v2-preparation"] = "longhorn-v2-prepare-prod-worker-1")' \
  "$tmp_dir/nodes.json" >"$tmp_dir/changed.json"
assert_rejected 'a preparation cordon without its journal'
journal_for draining worker-1-uid >"$tmp_dir/journal.json"
MOCK_JOURNAL_FILE="$tmp_dir/journal.json" run_readback "$tmp_dir/changed.json" >"$tmp_dir/held.out"
grep -Fq 'HELD: prod-worker-1' "$tmp_dir/held.out" || {
  printf 'readback did not report the journal-held worker\n' >&2
  exit 1
}
export MOCK_JOURNAL_FILE="$tmp_dir/journal.json"
assert_rejected_with_journal() {
  journal_for "$2" "$3" >"$tmp_dir/journal.json"
  assert_rejected "$1"
}
assert_rejected_with_journal 'a journal bound to another node identity' draining other-uid
assert_rejected_with_journal 'a completed journal keeping a cordon' prepared worker-1-uid
journal_for draining worker-1-uid >"$tmp_dir/journal.json"
jq '(.items[] | select(.metadata.name == "prod-worker-2")).spec.unschedulable = true' "$tmp_dir/changed.json" >"$tmp_dir/two.json"
mv "$tmp_dir/two.json" "$tmp_dir/changed.json"
assert_rejected 'a second cordon beside a journal-held worker'
jq '(.items[] | select(.metadata.name == "prod-worker-1")) |= (.metadata.uid = "worker-1-uid" | .metadata.annotations["storage.platform.devantler.tech/longhorn-v2-preparation"] = "foreign")' \
  "$tmp_dir/nodes.json" >"$tmp_dir/changed.json"
jq '(.items[] | select(.metadata.name == "prod-worker-1")).spec.unschedulable = true' "$tmp_dir/changed.json" >"$tmp_dir/foreign.json"
mv "$tmp_dir/foreign.json" "$tmp_dir/changed.json"
assert_rejected 'a cordon owned by another operation'
jq '(.items[] | select(.metadata.name == "prod-control-plane-2")) |= (.spec.unschedulable = true |
  .metadata.annotations["storage.platform.devantler.tech/longhorn-v2-preparation"] = "longhorn-v2-prepare-prod-worker-1")' \
  "$tmp_dir/nodes.json" >"$tmp_dir/changed.json"
assert_rejected 'a cordoned non-worker carrying a preparation annotation'
unset MOCK_JOURNAL_FILE

# New maintenance profiles retain their own cordons if native recovery is held.
# Their exact annotations, journal scopes and physical identities must match.
for profile in host-v1 host-v2 temporary; do
  worker=prod-worker-1
  journal_name=longhorn-v2-host-memory-prod-worker-1
  host_version=1
  if [[ "$profile" == host-v2 ]]; then
    host_version=2
  fi
  if [[ "$profile" == temporary ]]; then
    worker=autoscale-longhorn-v1-0123456789abcdef
    journal_name=longhorn-v2-prepare-temporary-v1-1
  fi
  base_nodes=$(jq --arg worker "$worker" --arg journal "$journal_name" '
    (.items[] | select(.metadata.name == $worker)) |= (
      .spec.unschedulable = true | .metadata.uid = "held-worker-uid" |
      .spec.providerID = "hcloud://123" |
      .status.nodeInfo.systemUUID = "held-hardware-uuid" |
      .status.nodeInfo.bootID = "12345678-1234-4234-8234-000000000001" |
      .metadata.annotations["storage.platform.devantler.tech/longhorn-v2-preparation"] = $journal)
  ' "$tmp_dir/nodes.json")
  base_record=$(jq -n --arg worker "$worker" --arg journal "$journal_name" --arg profile "$profile" --argjson host_version "$host_version" '{
    metadata: {name: $journal, namespace: "longhorn-system", uid: "journal-uid", resourceVersion: "1"},
    data: {record: ({target: $worker, nodeUID: "held-worker-uid", providerID: "hcloud://123", machineUUID: "held-hardware-uuid",
      phase: "draining", source: ("a" * 40), ownerRun: "123", originalBootID: "12345678-1234-4234-8234-000000000001"} +
      if $profile != "temporary" then {version: $host_version, recoveredBootID: ""}
      else {schema: 2, temporarySelection: "temporary-v1-1", rawVolumeAbsent: true, nativeEmptyDigest: ("b" * 64), originalDisks: {}, ephemeralUUID: "original-ephemeral"} end | tojson)}
  }')
  printf '%s\n' "$base_nodes" >"$tmp_dir/changed.json"
  printf '%s\n' "$base_record" >"$tmp_dir/journal.json"
  export MOCK_JOURNAL_FILE="$tmp_dir/journal.json" MOCK_JOURNAL_NAME="$journal_name"
  if ! run_readback "$tmp_dir/changed.json" >"$tmp_dir/held.out"; then
    printf 'readback refused an identity-bound %s maintenance cordon\n' "$profile" >&2
    exit 1
  fi
  grep -Fq "HELD: $worker" "$tmp_dir/held.out"
  for phase in reboot-requested returning; do
    if [[ "$profile" == temporary ]]; then
      phase=reset-requested
    fi
    phase_nodes=$base_nodes
    phase_record=$(jq --arg phase "$phase" '.data.record |= (fromjson | .phase = $phase | tojson)' <<<"$base_record")
    if [[ "$phase" == returning || "$profile" == temporary ]]; then
      phase_nodes=$(jq --arg worker "$worker" '(.items[] | select(.metadata.name == $worker)).status.nodeInfo.bootID = "12345678-1234-4234-8234-000000000099"' <<<"$base_nodes")
    fi
    if [[ "$phase" == returning ]]; then
      phase_record=$(jq '.data.record |= (fromjson | .recoveredBootID = "12345678-1234-4234-8234-000000000099" | tojson)' <<<"$phase_record")
    fi
    printf '%s\n' "$phase_nodes" >"$tmp_dir/changed.json"
    printf '%s\n' "$phase_record" >"$tmp_dir/journal.json"
    run_readback "$tmp_dir/changed.json" >"$tmp_dir/held.out"
    [[ "$profile" != temporary ]] || break
  done
  printf '%s\n' "$base_nodes" >"$tmp_dir/changed.json"
  for mutation in \
    '.metadata.name = "foreign"' \
    '.metadata.namespace = "foreign"' \
    '.data.record |= (fromjson | .nodeUID = "replacement" | tojson)' \
    '.data.record |= (fromjson | .providerID = "hcloud://999" | tojson)' \
    '.data.record |= (fromjson | .machineUUID = "replacement" | tojson)' \
    '.data.record |= (fromjson | .source = "unverified" | tojson)' \
    '.data.record |= (fromjson | .ownerRun = "" | tojson)' \
    '.data.record |= (fromjson | .originalBootID = "12345678-1234-4234-8234-000000000099" | tojson)' \
    '.data.record |= (fromjson | .phase = "recovered" | tojson)'; do
    jq "$mutation" <<<"$base_record" >"$tmp_dir/journal.json"
    assert_rejected "a foreign or completed $profile journal: $mutation"
  done
  if [[ "$profile" == host-v2 ]]; then
    for mutation in 'del(.version)' '.version = 3' '.version = "2"' '.schema = 2'; do
      jq ".data.record |= (fromjson | $mutation | tojson)" <<<"$base_record" >"$tmp_dir/journal.json"
      assert_rejected "an unsupported host journal: $mutation"
    done
  fi
  if [[ "$profile" == temporary ]]; then
    for mutation in '.rawVolumeAbsent = false' '.temporarySelection = "temporary-v1-2"' '.schema = 1' '.nativeEmptyDigest = ""' '.phase = "prepared"'; do
      jq ".data.record |= (fromjson | $mutation | tojson)" <<<"$base_record" >"$tmp_dir/journal.json"
      assert_rejected "an invalid temporary preparation proof: $mutation"
    done
    second_worker=autoscale-longhorn-v1-fedcba9876543210
    second_journal=longhorn-v2-prepare-temporary-v1-2
    jq --arg first "$worker" --arg second "$second_worker" --arg journal "$second_journal" '
      (.items[].metadata.name) |= (if . == $first then $second elif . == $second then $first else . end) |
      (.items[] | select(.metadata.name == $second)).metadata.annotations["storage.platform.devantler.tech/longhorn-v2-preparation"] = $journal
    ' <<<"$base_nodes" >"$tmp_dir/changed.json"
    jq --arg worker "$second_worker" --arg journal "$second_journal" '
      .metadata.name = $journal | .data.record |= (fromjson | .target = $worker | .temporarySelection = "temporary-v1-2" | tojson)
    ' <<<"$base_record" >"$tmp_dir/journal.json"
    MOCK_JOURNAL_NAME="$second_journal" run_readback "$tmp_dir/changed.json" >"$tmp_dir/held.out"
    # A replacement for a lost member keeps the lost member's selection in its
    # own receipt name, whatever its name's sort order, and must supersede.
    replacement_worker=autoscale-longhorn-v1-ffff0000000000a
    replacement_journal=longhorn-v2-prepare-temporary-v1-1-ffff0000000000a
    jq --arg first "$worker" --arg replacement "$replacement_worker" --arg journal "$replacement_journal" '
      (.items[] | select(.metadata.name == $first)) |= (.metadata.name = $replacement |
        .metadata.annotations["storage.platform.devantler.tech/longhorn-v2-preparation"] = $journal)
    ' <<<"$base_nodes" >"$tmp_dir/changed.json"
    jq --arg worker "$replacement_worker" --arg journal "$replacement_journal" '
      .metadata.name = $journal |
      .data.record |= (fromjson | .target = $worker | .supersedes = "12345678-1234-4234-8234-000000000077" | tojson)
    ' <<<"$base_record" >"$tmp_dir/journal.json"
    export MOCK_JOURNAL_NAME="$replacement_journal"
    run_readback "$tmp_dir/changed.json" >"$tmp_dir/held.out"
    grep -Fq "HELD: $replacement_worker" "$tmp_dir/held.out"
    jq --arg worker "$replacement_worker" --arg journal "$replacement_journal" '
      .metadata.name = $journal | .data.record |= (fromjson | .target = $worker | tojson)
    ' <<<"$base_record" >"$tmp_dir/journal.json"
    assert_rejected 'a replacement receipt that supersedes nothing'
    jq --arg worker "$replacement_worker" --arg journal "$replacement_journal" '
      .metadata.name = $journal | .data.record |= (fromjson | .target = $worker | .supersedes = 1 | tojson)
    ' <<<"$base_record" >"$tmp_dir/journal.json"
    assert_rejected 'a replacement receipt whose supersedes value is not a UID'
    export MOCK_JOURNAL_NAME="$journal_name"
    jq '.data.record |= (fromjson | .supersedes = "12345678-1234-4234-8234-000000000077" | tojson)' <<<"$base_record" >"$tmp_dir/journal.json"
    printf '%s\n' "$base_nodes" >"$tmp_dir/changed.json"
    assert_rejected 'an original temporary receipt that claims to supersede another'
  fi
  printf '%s\n' "$base_record" >"$tmp_dir/journal.json"
  jq --arg worker "$worker" '(.items[] | select(.metadata.name == $worker)).status.conditions[0].status = "False"' \
    <<<"$base_nodes" >"$tmp_dir/changed.json"
  assert_rejected "an unready $profile worker even with an owned journal"
  unset MOCK_JOURNAL_FILE MOCK_JOURNAL_NAME
done

printf 'PASS: production Talos version, schematic, and node health are read back fail-closed\n'
