#!/usr/bin/env bash
set -Eeuo pipefail
trap 'echo "Native Coroot API integration failed at line ${LINENO}" >&2' ERR

root=$(cd "$(dirname "${BASH_SOURCE[0]}")/../../../../.." && pwd)
component="$root/k8s/bases/infrastructure/coroot/components/security-progress"
artifacts=${NATIVE_ARTIFACT_DIR:?NATIVE_ARTIFACT_DIR is required}
base=http://coroot-browser-fixture:18080
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
mkdir -p "$artifacts"
printf '%s\n' 'Synthetic Coroot dashboard evidence from an isolated fixture.' >"$artifacts/README.txt"
curl --silent --show-error --fail --max-time 10 --retry 3 --retry-connrefused \
  "$base/api/user" >"$artifacts/user.json"
jq -e '.anonymous == true and .role == "Admin" and (.projects | length) == 1 and .projects[0].name == "default"' \
  "$artifacts/user.json" >/dev/null
wait_native_panel() {
  local panel=$1 output=$2
  # prom/http.go truncates range endpoints to the refresh step. Instant-query
  # readiness can precede the first labeled sample at that truncated endpoint.
  # Wait for the actual Coroot chart, preserving the same strict assertion used
  # below, rather than assuming a fixed startup delay is sufficient.
  for ((attempt = 0; attempt < 30; attempt++)); do
    if curl --silent --fail --connect-timeout 2 --max-time 5 --get \
      --data-urlencode "query=${panel}" --data-urlencode 'from=now-5m' --data-urlencode 'to=now' \
      "${base}/api/project/${pid}/panel/data" >"${output}" &&
      jq -e '.chart.series | type == "array" and any(.[]?; ([.data[]? | select(type == "number")] | length) >= 2)' \
        "${output}" >/dev/null; then
      return
    fi
    sleep 1
  done
  echo 'Timed out waiting for actual Coroot range-query fixture series' >&2
  return 1
}
pid="$(jq -r '.projects[0].id | @uri' "${artifacts}/user.json")"
collection="${base}/api/project/${pid}/dashboards"
wait_native_panel "$(jq -c '.[0].config.groups[0].panels[0]' "${component}/dashboards.json")" \
  "${artifacts}/native-range-ready.json"

code="$(curl --silent --show-error --max-time 30 --output "${tmp}/unmanaged-id" --write-out '%{http_code}' \
  --header 'content-type: application/json' --data '{"action":"create","name":"Synthetic unmanaged dashboard","description":"Synthetic operator-owned state; must survive reconciliation."}' "${collection}")"
[ "${code}" = 201 ]
unmanaged_id="$(jq -sRr 'rtrimstr("\n") | @uri' "${tmp}/unmanaged-id")"
curl --silent --show-error --fail --max-time 30 --header 'content-type: application/json' \
  --data '{"name":"Synthetic unmanaged dashboard","config":{"groups":[]}}' "${collection}/${unmanaged_id}" >/dev/null
curl --silent --show-error --fail --max-time 30 "${collection}/${unmanaged_id}" >"${tmp}/unmanaged-before.json"

for pass in 1 2; do
  COROOT_URL="${base}" COROOT_PROJECT=default DASHBOARDS_FILE="${component}/dashboards.json" \
    sh "${component}/reconcile.sh" >"${artifacts}/reconcile-${pass}.log" 2>&1
  curl --silent --show-error --fail --max-time 30 "${collection}" >"${artifacts}/dashboards-${pass}.json"
  jq -e --slurpfile desired "${component}/dashboards.json" '
    .data as $live | ($live | length) == ($desired[0] | length) + 1 and all($desired[0][];
      . as $wanted | any($live[]; .name == $wanted.name and .description == $wanted.description))
  ' "${artifacts}/dashboards-${pass}.json" >/dev/null
done
jq -S '.data | sort_by(.id)' "${artifacts}/dashboards-1.json" >"${tmp}/first.json"
jq -S '.data | sort_by(.id)' "${artifacts}/dashboards-2.json" >"${tmp}/second.json"
cmp "${tmp}/first.json" "${tmp}/second.json"
curl --silent --show-error --fail --max-time 30 "${collection}/${unmanaged_id}" >"${tmp}/unmanaged-after.json"
jq -e --slurpfile before "${tmp}/unmanaged-before.json" '.data == $before[0].data' "${tmp}/unmanaged-after.json" >/dev/null

# Test every actual configured panel through Coroot, not direct PromQL alone.
# The two 1-day net-change panels legitimately have no history in this short
# fixture. All other panels must return real chart series, including unknowns.
dashboard_index=0
while IFS= read -r definition; do
  dashboard_index=$((dashboard_index + 1))
  name="$(jq -r '.name' <<<"${definition}")"
  id="$(jq -r --arg name "${name}" '.data[] | select(.name == $name) | .id | @uri' "${artifacts}/dashboards-2.json")"
  curl --silent --show-error --fail --max-time 30 "${collection}/${id}" >"${artifacts}/dashboard-${dashboard_index}.json"
  jq -e --argjson desired "${definition}" '.data.name == $desired.name and (.data.config | del(.. | .scope? | select(. == ""))) == $desired.config' \
    "${artifacts}/dashboard-${dashboard_index}.json" >/dev/null
  panel_index=0
  while IFS= read -r panel; do
    panel_index=$((panel_index + 1))
    printf 'Checking native dashboard %s panel %s: %s\n' \
      "${dashboard_index}" "${panel_index}" "$(jq -r '.name' <<<"${panel}")"
    output="${artifacts}/panel-${dashboard_index}-${panel_index}.json"
    curl --silent --show-error --fail --max-time 30 --get --data-urlencode "query=${panel}" \
      --data-urlencode 'from=now-5m' --data-urlencode 'to=now' \
      "${base}/api/project/${pid}/panel/data" >"${output}"
    if jq -e '.name | startswith("Daily net change")' <<<"${panel}" >/dev/null; then
      jq -e 'type == "object"' "${output}" >/dev/null
    else
      jq -e '.chart.series | type == "array" and length > 0' "${output}" >/dev/null
    fi
  done < <(jq -c '.config.groups[].panels[]' <<<"${definition}")
  printf 'Native API dashboard %s: %s; validated panels=%s\n' \
    "${dashboard_index}" "${name}" "${panel_index}" >>"${artifacts}/README.txt"
done < <(jq -c '.[]' "${component}/dashboards.json")

printf '%s\n' "$pid" >"$artifacts/project.txt"
dashboard_index=0
while IFS= read -r definition; do
  dashboard_index=$((dashboard_index + 1))
  name=$(jq -er '.name | select(test("^[^\\t\\r\\n]+$"))' <<<"$definition")
  id=$(jq -er --arg name "$name" '[.data[] | select(.name == $name) | .id | @uri] | select(length == 1) | .[0]' "$artifacts/dashboards-2.json")
  panel_count=$(jq '[.config.groups[].panels[]] | length' <<<"$definition")
  printf '%s\t%s\t%s\t%s\n' "$dashboard_index" "$id" "$panel_count" "$name"
done < <(jq -c '.[]' "$component/dashboards.json") >"$artifacts/browser-plan.tsv"
