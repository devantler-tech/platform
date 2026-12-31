#!/usr/bin/env bash
# The deploy leaves the servers alone only while they run both approved images.
set -euo pipefail

repo_root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
tmp_dir="$(mktemp -d)"
trap 'rm -rf "${tmp_dir}"' EXIT
old=93f5f26de33d6534dcd3444c2b244d125f8e72eac7d6b9eddd17e11046cf50d1
new=cbe8b54248ecae548fdd6a6240d0cbd5ad1ce85d4f5d1c1e250a69d619c5d1c2

fail() {
  printf 'FAIL: %s\n' "$1" >&2
  cat "${tmp_dir}/log" >&2 2>/dev/null || true
  exit 1
}

mkdir -p "${tmp_dir}/bin" "${tmp_dir}/talos"
cat >"${tmp_dir}/bin/kubectl" <<'STUB'
#!/usr/bin/env bash
[[ "$*" == '--context admin@prod --request-timeout=30s get nodes --output=json' ]] || exit 95
cat "${NODES}"
STUB
chmod +x "${tmp_dir}/bin/kubectl"
export NODES="${tmp_dir}/nodes.json" PATH="${tmp_dir}/bin:${PATH}"
printf 'spec:\n  cluster:\n    controlPlanes: 3\n    workers: 3\n' >"${tmp_dir}/ksail.prod.yaml"
with_iscsi() {
  sed '/siderolabs\/iscsi-tools$/d' "${repo_root}/talos/factory-schematic.yaml" |
    awk '{ print } /officialExtensions:/ { print "            - siderolabs/iscsi-tools" }'
}
with_iscsi >"${tmp_dir}/talos/factory-schematic.yaml"
hash() { openssl dgst -sha256 -r "${tmp_dir}/talos/factory-schematic.yaml" | cut -d ' ' -f 1; }
[[ "$(hash)" == "${old}" ]] || fail 'the test does not build the image description with iSCSI'

nodes() { jq -n '{items: [$ARGS.positional | to_entries[] | {metadata: {name: "prod-\(.key)", annotations: {"extensions.talos.dev/schematic": .value}}}]}' --args "$@" >"${NODES}"; }
# expect <true|false> <name>
expect() {
  : >"${tmp_dir}/output"
  (cd "${tmp_dir}" && GITHUB_OUTPUT="${tmp_dir}/output" "${repo_root}/scripts/servers-change-image.sh") >"${tmp_dir}/log" 2>&1 || fail "$2: exit code"
  local got=false
  [[ "$(cat "${tmp_dir}/output")" != running=true ]] || got=true
  [[ "${got}" == "$1" ]] || fail "$2: ${got}"
  if grep -q 'prod-' "${tmp_dir}/log"; then fail "$2: the log names a server"; fi
}

nodes "${new}" "${old}" "${old}" "${old}" "${old}" "${old}"
expect true 'one server is finished'
jq '.items += [{metadata: {name: "autoscale-x", annotations: {"extensions.talos.dev/schematic": "other"}}}, {metadata: {name: "y", labels: {"ksail.io/autoscaled": "true"}}}]' "${NODES}" >"${NODES}.new" && mv "${NODES}.new" "${NODES}"
expect true 'autoscaled servers do not count'
nodes "${new}" "${new}" "${new}" "${new}" "${new}" "${old}"
expect true 'one server is left'
nodes "${old}" "${old}" "${old}" "${old}" "${old}" "${old}"
expect false 'not started'
nodes "${new}" "${new}" "${new}" "${new}" "${new}" "${new}"
expect false 'finished'
nodes "${new}" "${old}" "${old}" "${old}" "${old}" other
expect false 'a third image'
nodes "${new}" "${old}" "${old}" "${old}" "${old}"
expect false 'a server is missing'
nodes "${new}" "${old}" "${old}" "${old}" "${old}" "${old}" "${old}"
expect false 'a server too many'
jq 'del(.items[5].metadata.annotations)' <<<"$(
  nodes "${new}" "${old}" "${old}" "${old}" "${old}" "${old}"
  cat "${NODES}"
)" >"${NODES}.new" && mv "${NODES}.new" "${NODES}"
expect false 'an image that is not known'
echo 'no answer' >"${NODES}"
expect false 'an answer that cannot be read'
: >"${NODES}"
expect false 'an empty answer'
nodes "${new}" "${old}" "${old}" "${old}" "${old}" "${old}"
printf 'spec: {}\n' >"${tmp_dir}/ksail.prod.yaml"
expect false 'no declared number of servers'
printf 'spec:\n  cluster:\n    controlPlanes: 3\n    workers: 3\n' >"${tmp_dir}/ksail.prod.yaml"
sed -i.bak '/siderolabs\/iscsi-tools$/d' "${tmp_dir}/talos/factory-schematic.yaml"
[[ "$(hash)" == "${new}" ]] || fail 'the test does not build the image description without iSCSI'
expect false 'a change that takes iSCSI out itself'

# The deploy asks once the manifests are live, and the answer holds back the update and the
# server check directly before it, nothing else.
action="${repo_root}/.github/actions/deploy-prod/action.yml"
yq -o=json '.runs.steps' "${action}" | jq -e '
  (map(.id == "servers_change_image") | index(true)) as $asks
  | (map(.id == "wait_flux_revision") | index(true)) as $live
  | $live < $asks
    and .[$asks].run == "./scripts/servers-change-image.sh"
    and (.[$asks].if | contains("steps.wait_flux_revision.outcome == \u0027success\u0027"))
    and [to_entries[] | select(.value.if // "" | contains("steps.servers_change_image.outputs.running != \u0027true\u0027")) | .value.id]
      == ["servers_ready_for_update", "cluster_update"]
    and .[$asks + 1].id == "servers_ready_for_update"' >/dev/null || fail 'the deploy does not ask, or holds back something else'

echo 'PASS: only the two approved images on the declared servers hold back the cluster update'
