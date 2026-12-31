#!/usr/bin/env bash
# Stop a production `cluster update` whose plan holds a server change nobody named.
#
# KSail asks for consent before it removes or replaces a server, but not before it
# upgrades Talos or Kubernetes or moves the servers to another boot image. This
# check reads KSail's own plan first. The update may go on only when everything in
# the plan is on this list:
#   - nothing at all;
#   - Talos settings that KSail applies in place (machine.config and the template
#     for new autoscaler servers);
#   - one more worker than now, which is how KSail puts back a lost one;
#   - a refreshed registry login, which follows a rotated token and touches no server;
#   - a Kubernetes upgrade or another setting named in
#     scripts/planned-server-changes.txt.
# Everything else stops it, and so does a plan that is missing, cannot be read or
# takes too long. A dry run changes nothing in the cluster.
#
# These can never be named, because they can replace, remove or restart servers:
#   - another Talos version or boot image, up or down. KSail restarts every server for
#     it, which takes hours and needs checks that a deploy does not make;
#   - fewer workers, or another number of control planes;
#   - a pool change that does more than add capacity;
#   - another network plugin, disk quota or disk encryption. The plan does not count
#     these, but its settings diff shows them. A diff that KSail cut off stops too.
# For the same reason every server must already run the pinned Talos version: KSail
# replaces a pool server that does not, also during another change, and never says so.
#
# KSail can count no changes while its messages announce an upgrade, so neither that
# count nor "No changes detected" is proof: every message must be known. When no
# version is pinned, KSail upgrades to the newest one, so a missing pin stops too.
#
# In a merge that also brings another KSail version, the list is shorter: an empty
# plan or changes named in that file, nothing else. A new version may do something
# in the real update that its plan does not show.
#
# KSail also brings its firewall rules, its token secret and the autoscaler's settings
# up to date without saying so. That restarts or replaces no server.
#
# KSAIL_PLANNED_RESIZE=<server type> is for the workflow that resizes the permanent
# servers: the replacement of the servers in KSAIL_PLANNED_RESIZE_ROLE (control-planes,
# the default, or workers) passes, and nothing else does. A worker joins before the old
# one leaves, so a resize that stopped halfway leaves one worker too many. Going on with
# it may remove that one.
#
# KSAIL_PLANNED_IMAGE=<image ID> is only for remove-iscsi-from-servers.yaml (#5781): the
# restart on the one image named below passes, with the settings that go with it. Every row
# that removes or replaces a server or erases a disk still stops it.

set -euo pipefail
set +x

readonly planned_file="scripts/planned-server-changes.txt"
readonly plan_seconds="${KSAIL_PLAN_SECONDS:-300}"
readonly longest_days=14
readonly resize="${KSAIL_PLANNED_RESIZE:-}"
readonly resize_role="${KSAIL_PLANNED_RESIZE_ROLE:-control-planes}"
readonly image="${KSAIL_PLANNED_IMAGE:-}"
# The image without iSCSI: the SHA-256 of talos/factory-schematic.yaml without that line.
readonly approved_image=cbe8b54248ecae548fdd6a6240d0cbd5ad1ce85d4f5d1c1e250a69d619c5d1c2
readonly image_workflow=devantler-tech/platform/.github/workflows/remove-iscsi-from-servers.yaml@refs/heads/main

# The KSail version a commit pins for the deploy.
pinned_ksail() { git show "$1:.github/actions/deploy-prod/action.yml" 2>/dev/null | sed -nE 's/^ +KSAIL_VERSION: "([0-9.]+)"$/\1/p'; }

stop() {
  echo "::error::Stopped before cluster update: $1" >&2
  echo "The update did not start, so every server stays as it is. See docs/ci-cd.md, 'The plan check before cluster update'." >&2
  exit 1
}

[[ "${plan_seconds}" =~ ^[1-9][0-9]*$ ]] || stop "KSAIL_PLAN_SECONDS is not a number of seconds."
case "${resize_role}" in
  control-planes) readonly resize_field=provider.hetzner.controlPlaneServerType ;;
  workers) readonly resize_field=provider.hetzner.workerServerType ;;
  *) stop "KSAIL_PLANNED_RESIZE_ROLE is not control-planes or workers." ;;
esac

if [[ -n "${image}" ]]; then
  [[ "${image}" == "${approved_image}" ]] || stop "KSAIL_PLANNED_IMAGE is not the approved image."
  [[ -z "${resize}" ]] || stop "A resize and a new image cannot go together."
  [[ "${GITHUB_WORKFLOW_REF:-}" == "${image_workflow}" && "${GITHUB_EVENT_NAME:-}" == workflow_dispatch ]] ||
    stop "KSAIL_PLANNED_IMAGE is only for remove-iscsi-from-servers.yaml on main."
  written="$(openssl dgst -sha256 -r talos/factory-schematic.yaml 2>/dev/null | cut -d ' ' -f 1 || true)"
  [[ "${written}" == "${approved_image}" ]] || stop "talos/factory-schematic.yaml describes another image."
fi

readonly no_answer="If a server does not respond, see docs/dr/runbook.md, scenario 1."

work_dir="$(mktemp -d)"
plan_pid=""
cleanup() {
  [[ -z "${plan_pid}" ]] || kill -KILL "${plan_pid}" 2>/dev/null || true
  rm -rf "${work_dir}"
}
trap cleanup EXIT
readonly plan="${work_dir}/plan.json" messages="${work_dir}/messages"

for pin in talos.version kubernetesVersion; do
  version="$(yq -r ".spec.cluster.${pin}" ksail.prod.yaml 2>/dev/null || true)"
  [[ "${version}" =~ ^v?[0-9]+\.[0-9]+\.[0-9]+$ ]] ||
    stop "ksail.prod.yaml pins no version in spec.cluster.${pin}, so KSail could upgrade to the newest one."
  case "${pin}" in
    talos.version) talos="v${version#v}" ;;
    *) kubernetes="${version#v}" ;;
  esac
done

echo "Reading KSail's plan before the cluster update."
ksail --config ksail.prod.yaml cluster update --dry-run --output json >"${plan}" 2>"${messages}" &
plan_pid=$!
deadline=$((SECONDS + plan_seconds))
while kill -0 "${plan_pid}" 2>/dev/null; do
  ((SECONDS < deadline)) || stop "KSail did not finish its plan within ${plan_seconds} seconds. ${no_answer}"
  sleep 0.2
done
code=0
wait "${plan_pid}" || code=$?
plan_pid=""
if ((code != 0)); then
  cat "${messages}" >&2
  stop "KSail could not make a plan (exit code ${code}). ${no_answer}"
fi

# When the queued merge itself is deployed, the version main had before is the one at
# the queue's base. Every other run deploys main itself. That includes the heal, which
# runs in the same merge queue event but has checked out main.
base="$(jq -r --arg head "$(git rev-parse HEAD 2>/dev/null || true)" \
  '.merge_group | select(.head_sha == $head) | .base_sha // empty' "${GITHUB_EVENT_PATH:-/dev/null}" 2>/dev/null || true)"
before="$(pinned_ksail "${base:-HEAD}" || true)"
running="$(ksail --version 2>/dev/null | sed -nE 's/^ksail version v?([0-9.]+).*/\1/p' || true)"
strict=true
if [[ -n "${before}" && "${before}" == "${running}" ]]; then strict=false; fi
[[ "${strict}" == false || -n "${resize}${image}" ]] ||
  echo "KSail is ${running:-unknown} and main had ${before:-unknown}, so only an empty plan or named changes pass."

# KSail leaves the servers of a pool alone when autoscalerNodePoolNames still lists it. Only the
# two old storage pools may go that way: any other pool would leave servers that nobody removes.
kept_pools="$(yq -o=json -I=0 '.spec.provider.hetzner.autoscalerNodePoolNames // [] | map(select(test("^autoscale-longhorn-v[12]$")))' ksail.prod.yaml 2>/dev/null)" ||
  stop "ksail.prod.yaml cannot be read."

# One "<kind> <name>" line for each change that is named and still valid today.
[[ -f "${planned_file}" ]] || stop "${planned_file} is missing."
today="$(date -u +%Y-%m-%d)"
latest="$(jq -nr --argjson days "${longest_days}" 'now + $days * 86400 | strftime("%Y-%m-%d")')"
suggested_day="$(jq -nr 'now + 7 * 86400 | strftime("%Y-%m-%d")')"
named=""
while read -r last_day kind name rest || [[ -n "${last_day}" ]]; do
  [[ -n "${last_day}" && "${last_day}" != \#* ]] || continue
  if [[ ! "${last_day}" =~ ^[0-9]{4}-[0-9]{2}-[0-9]{2}$ || -n "${rest}" ||
    ! "${kind} ${name}" =~ ^(kubernetes\ v[0-9]+\.[0-9]+\.[0-9]+|setting\ [A-Za-z][A-Za-z.]*(\[[A-Za-z0-9.-]+\](\.[A-Za-z]+)?)?)$ ]]; then
    stop "${planned_file} has a line that cannot be read: ${last_day} ${kind} ${name} ${rest}"
  fi
  if [[ "${last_day}" < "${today}" ]]; then
    echo "::notice::${planned_file}: '${kind} ${name}' ended on ${last_day} and permits nothing. Remove it."
  elif [[ "${last_day}" > "${latest}" ]]; then
    stop "${planned_file}: ${last_day} is more than ${longest_days} days ahead."
  else
    named+="${kind} ${name}"$'\n'
  fi
done <"${planned_file}"
# A resize or a new image goes alone.
if [[ -n "${resize}${image}" ]]; then strict=true named=""; fi
is_named() { grep -Fxq -- "$1" <<<"${named}"; }

# The plan itself, on standard output. Print each row that is not allowed, after the
# line that would name it ("-" when it cannot be named).
jq -es 'length == 1 and (.[0] |
  ([.inPlaceChanges, .rebootRequired, .recreateRequired, .rollingRecreate, .wipeRequired, .unknownBaseline]
    | all(type == "array")) and
  .totalChanges == ([.inPlaceChanges, .rebootRequired, .recreateRequired, .rollingRecreate, .wipeRequired]
    | map(length) | add))' "${plan}" >/dev/null 2>&1 || stop "KSail's plan is empty or cannot be read."
# Two running pool servers have an extra storage disk (#5842). For any change at all KSail
# rebuilds the settings of every server from Git, also when the plan names another server.
# So a commit that does not declare the disk may only make an update that changes nothing.
# A commit without the whole pool is safe if it still lists the pool's name: KSail then leaves
# those servers alone.
# That matters most for a heal: it goes back to an older commit. Remove this together with
# scripts/guard-attached-disk-settings.sh.
readonly disk_pool=autoscale-longhorn-v1 disk=longhorn-attached
if ! jq -e '.totalChanges == 0' "${plan}" >/dev/null; then
  yq -o=json ksail.prod.yaml 2>/dev/null | jq -e --arg pool "${disk_pool}" --arg disk "name: ${disk}" '
    [.spec.cluster.autoscaler.node.pools[]? | select(.name == $pool)] as $declared
    | if $declared == [] then .spec.provider.hetzner.autoscalerNodePoolNames // [] | any(.[]?; . == $pool)
      else any($declared[].talosPatches[]? | split("\n")[]; . == $disk) end' >/dev/null 2>&1 ||
    stop "ksail.prod.yaml does not declare the extra disk of the pool ${disk_pool}, and this plan makes KSail rewrite every server's settings. That would remove the disk's setting while it holds live data. Bring back the commit that declares it."
fi

rows="$(jq -r --argjson kept "${kept_pools}" --arg named "${named}" --argjson strict "${strict}" --arg resize "${resize}" --arg image "${image}" \
  --arg resize_field "${resize_field}" '
  ($named | split("\n")) as $named
  | def version: "v" + ltrimstr("v");
  def numbers: ltrimstr("v") | split(".") | map(tonumber? // -1);
  def worker_count: .field | test("^(cluster[.])?workers$");
  # How much a count rises; 0 for a lower one or a value that is no number.
  def added: if [.oldValue, .newValue] | all(test("^[0-9]+$")) then (.newValue | tonumber) - (.oldValue | tonumber) else 0 end;
  # A new pool, or a higher limit. No limit at all in total is written as 0.
  def adds_capacity:
    (.field | if startswith("cluster.autoscaler.node.") then ltrimstr("cluster.autoscaler.node.") else "" end) as $setting
    | if $setting | test("^pools\\[[^]]+\\]$") then .oldValue == "" and .newValue == "Added"
      elif $setting | test("^pools\\[[^]]+\\][.](min|max)$") then added > 0
      elif $setting == "maxNodesTotal" then added > 0 and .oldValue != "0"
      else false end;
  def leaves_servers: .newValue == "" and .oldValue == "Removed" and
    (.field as $field | any($kept[]; $field == "cluster.autoscaler.node.pools[\(.)]"));
  any(.inPlaceChanges[]; adds_capacity or leaves_servers) as $pools_change
  # What a line in the file may permit at all.
  | def nameable:
    if .field | test("controlPlanes$") then false
    elif worker_count then added > 0
    elif .field | startswith("cluster.talos.") then false
    elif .field == "cluster.kubernetesVersion" then (.newValue | numbers) > (.oldValue | numbers)
    # The Helm values hold the pool sizes, so they change together with them.
    elif .field == "cluster.autoscaler.node.chartValues" then $pools_change
    elif .field | startswith("cluster.autoscaler.node.") then adds_capacity or leaves_servers
    else true end;
  def allowed:
    if nameable | not then false
    elif .field == "cluster.kubernetesVersion" then
      (.newValue | version) as $to | any($named[]; . == "kubernetes \($to)")
    elif .field as $field | any($named[]; . == "setting \($field)") then true
    elif $strict then false
    elif .field == "machine.config" or .field == "autoscalerWorkerTemplate" or
      .field == "cluster.localRegistry.credentials" then true
    elif .field == "workers" or .field == "cluster.workers" then added == 1
    else false end;
  def name:
    if worker_count or (nameable | not) then "-"
    elif .field == "cluster.kubernetesVersion" then "kubernetes \(.newValue | version)"
    else "setting \(.field)" end;
  def planned_resize: $resize != "" and .field == $resize_field and .newValue == $resize;
  def worker_too_many: $resize != "" and ($resize_field | endswith(".workerServerType")) and
    worker_count and added == -1;
  # KSail does not name the image in the plan. Its files were compared above.
  def planned_image: $image != "" and .field == "distribution.image" and
    .oldValue == "running boot image" and .newValue == "configured boot image";
  def goes_with_image: $image != "" and (.field | IN("machine.config", "autoscalerWorkerTemplate"));
  [.inPlaceChanges[] | select((allowed or worker_too_many or goes_with_image) | not) | . + {name: name}] +
    ([[.rebootRequired[] | select(planned_image | not)], .recreateRequired, [.rollingRecreate[] | select(planned_resize | not)], .wipeRequired, .unknownBaseline]
      | add | map(. + {name: "-"}))
  | .[] | "\(.name)\t\(.field): \(.oldValue) -> \(.newValue) (\(.category))"' "${plan}")" ||
  stop "KSail's plan cannot be read."

readonly talos_waits="A deploy never changes the Talos version or boot image, because that restarts every server. See docs/dr/runbook.md, scenario 2."
readonly pools_wait="A pool change may only add capacity, or remove an autoscale-longhorn pool that autoscalerNodePoolNames still lists, because KSail could replace or remove pool servers. Ask the maintainer: docs/node-autoscaling.md, 'Adding more pools'."
refused=""
missing_lines=""
refuse() {
  refused+="$2"$'\n'
  [[ "$1" == - || $'\n'"${missing_lines}" == *$'\n'"$1"$'\n'* ]] || missing_lines+="$1"$'\n'
}
while IFS=$'\t' read -r name row; do
  [[ -z "${row}" ]] || refuse "${name}" "${row}"
done <<<"${rows}"
# KSail's own mark for a dangerous plan. Each one it sets today is refused above too.
[[ -n "${resize}${image}" ]] || jq -e '.requiresConfirmation == false' "${plan}" >/dev/null ||
  refuse - "KSail asks for confirmation of this plan"

# Everything else KSail said, on standard error. Version and image changes appear
# only here. A settings diff is free text, so it is skipped, but only as long as its
# lines look like a diff and hold no warning sign. Every line of a diff starts with a
# character of its own, so an empty line ends it.
# A read that failed once and then worked may pass. When the attempt before the last
# one failed, KSail does not always say how the last one went, so that stops.
readonly retry='^  [A-Za-z][A-Za-z -]* attempt ([0-9]+)/([0-9]+) failed on (<address hidden>|[A-Za-z0-9.:-]+) \(retrying in [0-9a-z.]+\): '
readonly restarts='^[-+].*(cni:|name: none|[Ff]lannel|diskQuotaSupport|[Ee]ncryption|provider: luks|nodeID:)'
# A line of the diff has one character of its own before the YAML; a message has two spaces.
# One byte that is no valid text must not hide the lines after it.
LC_ALL=C sed $'s/\x1b\\[[0-9;]*m//g' "${messages}" >"${messages}.plain" || stop "KSail's messages cannot be read."
in_diff=false
while IFS= read -r line || [[ -n "${line}" ]]; do
  if [[ "${line}" == "  Machine config drift (secrets redacted):" ]]; then
    in_diff=true
    continue
  fi
  if [[ "${line}" =~ ${retry} ]] && ((10#${BASH_REMATCH[1]} + 1 < 10#${BASH_REMATCH[2]})); then
    continue
  fi
  [[ -n "${line}" ]] || in_diff=false
  [[ -n "${line//[[:space:]]/}" ]] || continue
  if [[ "${in_diff}" == true && "${line}" =~ ${restarts} ]]; then
    refuse - "a setting that restarts or replaces servers: ${line}"
    continue
  fi
  if [[ -n "${image}" && "${in_diff}" == true && "${line}" =~ ^\+.*factory\.talos\.dev/ && "${line}" != *"/${image}:${talos}"* ]]; then
    refuse - "another boot image: ${line}"
    continue
  fi
  if [[ "${in_diff}" == true && ! "${line}" =~ ^\ \ [^\ ] && "${line}" =~ ^([-+\ @]|\\\ No\ newline) &&
    "${line}" != *⚠* && "${line}" != *✗* && "${line}" != *ℹ* ]]; then
    continue
  fi
  in_diff=false
  if [[ "${line}" =~ ^(⏳\ Load\ config\.\.\.|►\ loading\ ksail\ config|►\ \'[^\']*\'\ found|✔\ config\ loaded)$ ]] ||
    [[ "${line}" == "  ✓ No stray floating IPs labelled for this cluster" ]]; then
    continue
  fi
  if [[ -n "${image}" && "${line}" == "ℹ Would reconcile distribution image at ${talos}." ]]; then continue; fi
  name=-
  if [[ "${line}" =~ ^ℹ\ Kubernetes\ upgrade\ capped\ at\ pinned\ version\ (v[0-9.]+)\ \(current:\ [^\ ]+\)$ ]] ||
    [[ "${line}" =~ ^ℹ\ Dry\ run\ complete\.\ Would\ upgrade\ Kubernetes\ to\ pinned\ version\ (v[0-9.]+)\.$ ]]; then
    name="kubernetes ${BASH_REMATCH[1]%.}"
  fi
  is_named "${name}" || refuse "${name}" "${line}"
done <"${messages}.plain"

if [[ -n "${refused}" ]]; then
  printf 'Not allowed:\n%s' "${refused}" >&2
  if [[ $'\n'"${refused}" =~ $'\n'(cluster\.)?workers:\ ([0-9]+)\ -\>\ ([0-9]+)\  ]] &&
    ((10#${BASH_REMATCH[3]} - 10#${BASH_REMATCH[2]} == 1)); then
    echo "A worker is missing. Replace it first: docs/dr/runbook.md, scenario 1." >&2
  elif [[ $'\n'"${refused}" =~ $'\n'(cluster\.)?workers: ]]; then
    echo "More than one worker is missing, or the count was changed. Ask a maintainer." >&2
  fi
  if [[ "${refused}" =~ cluster\.talos\.|distribution|"pinned version ${talos}; skipping downgrade" ]]; then echo "${talos_waits}" >&2; fi
  if [[ "${refused}" =~ pinned\ version\ v?"${kubernetes}"\;\ skipping\ downgrade ]]; then
    echo "The servers run a newer Kubernetes than main pins. See docs/dr/runbook.md, scenario 2, 'If a Kubernetes upgrade is interrupted'." >&2
  fi
  if [[ $'\n'"${refused}" == *$'\n'cluster.autoscaler.node.* && "${missing_lines}" != *cluster.autoscaler.node.* ]]; then
    echo "${pools_wait}" >&2
  fi
  if [[ "${refused}" == *"more diff lines)"* ]]; then
    echo "KSail cut the settings diff off, so a restart could be hidden in the rest. Split the change." >&2
  fi
  if [[ -n "${missing_lines}" ]]; then
    echo "If these changes are planned, add to ${planned_file} in the same pull request:" >&2
    sed "/./s/^/${suggested_day}  /" <<<"${missing_lines%$'\n'}" >&2
  fi
  stop "the plan holds a change that was not named in advance."
fi

# The versions the servers really run. A dead server still counts with its last one.
context="$(yq -r '.spec.cluster.connection.context' ksail.prod.yaml)"
versions=""
for attempt in 1 2 3; do
  if versions="$(kubectl --context "${context}" --request-timeout=30s get nodes -o json |
    jq -er '[.items[].status.nodeInfo.osImage] | select(length > 0) | group_by(.) | map("\(.[0]) on \(length) server(s)") | .[]')"; then
    break
  fi
  versions=""
  ((attempt == 3)) || sleep 2
done
[[ -n "${versions}" ]] || stop "the Talos versions of the servers could not be read."
if grep -Eqv "^Talos \(${talos//./\\.}\) on [0-9]+ server\(s\)$" <<<"${versions}"; then
  printf 'The servers run:\n%s\nksail.prod.yaml pins %s.\n%s\n' "${versions}" "${talos}" "${talos_waits}" >&2
  stop "a server does not run the pinned Talos version."
fi

# KSail shows settings as fingerprints and hides secrets, so this may be public.
jq -r '"The plan is clear to apply: \(.totalChanges) setting change(s).",
  (.inPlaceChanges[] | "  \(.field): \(.oldValue) -> \(.newValue)")' "${plan}"
[[ -z "${named}" ]] || printf 'Named server changes:\n%s' "${named}"
