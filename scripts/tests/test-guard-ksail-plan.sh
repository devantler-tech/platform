#!/usr/bin/env bash
# The production cluster update runs only when KSail's plan holds nothing that was
# not named in advance. A fake KSail prints each plan; no cluster is used.
set -euo pipefail

repo_root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
tmp_dir="$(mktemp -d)"
trap 'rm -rf "${tmp_dir}"' EXIT
mkdir -p "${tmp_dir}/repo/scripts" "${tmp_dir}/bin"
cp "${repo_root}/scripts/run-ksail-prod.sh" "${repo_root}/scripts/guard-ksail-plan.sh" "${tmp_dir}/repo/scripts/"
planned="${tmp_dir}/repo/scripts/planned-server-changes.txt"

cat >"${tmp_dir}/bin/ksail" <<'FAKE'
#!/usr/bin/env bash
if [[ "$*" == '--version' ]]; then
  printf 'ksail version %s (Built on 2026-12-25T00:00:00Z from Git SHA 0)\n' "${FAKE_VERSION-7.1.0}"
  exit
fi
if [[ "$*" == '--config ksail.prod.yaml cluster update --dry-run --output json' ]]; then
  [[ -z "${FAKE_HANG:-}" ]] || exec sleep 60
  printf '%s' "${FAKE_PLAN}"
  printf '%b' "${FAKE_MESSAGES}" >&2
  exit "${FAKE_PLAN_EXIT:-0}"
fi
printf '%s\n' "$*" >>"${FAKE_UPDATES}"
FAKE
# The servers' Talos versions, one word each. "away" is an API that does not answer.
cat >"${tmp_dir}/bin/kubectl" <<'FAKE'
#!/usr/bin/env bash
[[ "$*" == '--context test-context --request-timeout=30s get nodes -o json' ]] || exit 91
[[ "${FAKE_SERVERS-v0.1.0 v0.1.0}" != away ]] || exit 1
jq -n --arg versions "${FAKE_SERVERS-v0.1.0 v0.1.0}" \
  '{items: [$versions | splits(" +") | select(. != "") | {status: {nodeInfo: {osImage: "Talos (\(.))"}}}]}'
FAKE
chmod +x "${tmp_dir}/bin/ksail" "${tmp_dir}/bin/kubectl"
export PATH="${tmp_dir}/bin:${PATH}" FAKE_UPDATES="${tmp_dir}/updates"
unset KSAIL_PROD_TRACES GITHUB_OUTPUT GITHUB_EVENT_PATH KSAIL_PLANNED_RESIZE KSAIL_PLANNED_RESIZE_ROLE \
  KSAIL_PLANNED_IMAGE GITHUB_WORKFLOW_REF GITHUB_EVENT_NAME

# Two commits: main pinned KSail 7.0.0 and then 7.1.0.
git_test() { git -C "${tmp_dir}/repo" -c user.name=t -c user.email=t@example.com -c commit.gpgsign=false "$@"; }
git_test init -q
mkdir -p "${tmp_dir}/repo/.github/actions/deploy-prod"
for version in 7.0.0 7.1.0; do
  printf '        KSAIL_VERSION: "%s"\n' "${version}" >"${tmp_dir}/repo/.github/actions/deploy-prod/action.yml"
  git_test add .github/actions/deploy-prod/action.yml
  git_test commit -qm "${version}"
done
# queue_event <base> [<head>]
queue_event() { printf '{"merge_group":{"base_sha":"%s","head_sha":"%s"}}' "$1" "${2-$(git_test rev-parse HEAD)}" >"${tmp_dir}/event"; }
pin() {
  cat >"${tmp_dir}/repo/ksail.prod.yaml" <<CONFIG
spec:
  cluster:
    connection:
      context: test-context
    kubernetesVersion: $1
    talos:
      version: $2
    autoscaler:
      node:
        pools:
          - name: ${3:-autoscale-longhorn-v1}
            talosPatches:
              - |
                ---
                kind: RawVolumeConfig
                name: ${4:-longhorn-attached}
CONFIG
}
pin v1.36.4 v0.1.0

fail() {
  printf 'FAIL: %s\n' "$1" >&2
  cat "${tmp_dir}/output" >&2
  exit 1
}

config="⏳ Load config...\n► loading ksail config\n► '/work/ksail.prod.yaml' found\n\033[32m✔ config loaded\033[0m\n"
# plan [<list> <field> <old> <new>]...
plan() {
  local out='{"inPlaceChanges":[],"rebootRequired":[],"recreateRequired":[],"rollingRecreate":[],"wipeRequired":[],"unknownBaseline":[]}'
  while (($#)); do
    out="$(jq -c --arg l "$1" --arg f "$2" --arg o "$3" --arg n "$4" \
      '.[$l] += [{field: $f, oldValue: $o, newValue: $n, category: $l, reason: "r"}]' <<<"${out}")"
    shift 4
  done
  jq -c '. + {totalChanges: ([.inPlaceChanges, .rebootRequired, .recreateRequired, .rollingRecreate, .wipeRequired] | map(length) | add), requiresConfirmation: false}' <<<"${out}"
}
day() { jq -nr --argjson d "$1" 'now + $d * 86400 | strftime("%Y-%m-%d")'; }
update() {
  : >"${FAKE_UPDATES}"
  code=0
  (cd "${tmp_dir}/repo" && ./scripts/run-ksail-prod.sh cluster update) >"${tmp_dir}/output" 2>&1 || code=$?
}
# goes|stops <what> <plan> [<messages>]
goes() {
  FAKE_PLAN="$2" FAKE_MESSAGES="${3-${config}}" update
  [[ "${code}" == 0 && "$(cat "${FAKE_UPDATES}")" == '--config ksail.prod.yaml cluster update' ]] || fail "stopped: $1"
}
stops() {
  FAKE_PLAN="$2" FAKE_MESSAGES="${3-${config}}" update
  [[ "${code}" != 0 && ! -s "${FAKE_UPDATES}" ]] || fail "went on: $1"
  grep -Fq '::error::Stopped before cluster update' "${tmp_dir}/output" || fail "stopped without saying why: $1"
}

diff_text="  Machine config drift (secrets redacted):\n--- a\n+++ b\n@@ -1,2 +1,3 @@\n name: rule\n ports:\n+    - 2112\n\n"
talos="ℹ distribution upgrade capped at pinned version v0.2.0 (current: v0.1.0)\nℹ Dry run complete. Would upgrade distribution to pinned version v0.2.0.\n"
kubernetes="ℹ Kubernetes upgrade capped at pinned version v1.37.0 (current: v1.36.4)\nℹ Dry run complete. Would upgrade Kubernetes to pinned version v1.37.0.\n"
image="ℹ Would reconcile distribution image at v0.1.0.\n"
none="$(plan)"

printf '# nothing planned\n' >"${planned}"
goes 'an empty plan' "${none}"
goes 'settings applied in place' "$(plan inPlaceChanges machine.config aa bb inPlaceChanges autoscalerWorkerTemplate cc dd)" "${config}${diff_text}${diff_text}"
# Recorded from KSail 7.225.12 on a local Talos cluster that had lost one of two workers.
lost_worker='{"totalChanges":1,"inPlaceChanges":[{"field":"cluster.workers","oldValue":"1","newValue":"2","category":"in-place","reason":"Talos supports adding/removing worker nodes via provider"}],"rebootRequired":[],"recreateRequired":[],"rollingRecreate":[],"wipeRequired":[],"unknownBaseline":[],"requiresConfirmation":false}'
goes 'a missing worker, as KSail reports it' "${lost_worker}"
goes 'a missing worker' "$(plan inPlaceChanges workers 2 3 inPlaceChanges cluster.workers 2 3)"
# A commit that does not declare the extra disk, or declares it for another pool. Any change
# makes KSail rewrite every server, so only an update that changes nothing may go on.
for declared in 'autoscale-longhorn-v1 longhorn' 'autoscale-longhorn-v2 longhorn-attached'; do
  read -r pool volume <<<"${declared}"
  pin v1.36.4 v0.1.0 "${pool}" "${volume}"
  goes "an empty plan with ${declared}" "${none}"
  for field in machine.config autoscalerWorkerTemplate cluster.localRegistry.credentials; do
    stops "${field} with ${declared}" "$(plan inPlaceChanges "${field}" aa bb)"
    grep -Fq 'does not declare the extra disk' "${tmp_dir}/output" || fail "the missing disk was not the reason: ${field}"
  done
done
printf 'spec:\n  cluster:\n    kubernetesVersion: v1.36.4\n    talos:\n      version: v0.1.0\n' >"${tmp_dir}/repo/ksail.prod.yaml"
stops 'a change without any pool' "$(plan inPlaceChanges machine.config aa bb)"
grep -Fq 'does not declare the extra disk' "${tmp_dir}/output" || fail 'the missing pool was not the reason'
pin v1.36.4 v0.1.0
stops 'a skipped downgrade' "${none}" "${config}ℹ cluster is at v0.2.0 which is newer than pinned version v0.1.0; skipping downgrade\n"
grep -Fq 'A deploy never changes the Talos version' "${tmp_dir}/output" || fail 'a newer Talos version was not explained'
stops 'a skipped Kubernetes downgrade' "${none}" "${config}ℹ cluster is at v1.37.0 which is newer than pinned version v1.36.4; skipping downgrade\n"
grep -Fq 'If a Kubernetes upgrade is interrupted' "${tmp_dir}/output" || fail 'a newer Kubernetes version was not explained'
if grep -Fq 'A deploy never changes the Talos version' "${tmp_dir}/output"; then fail 'a newer Kubernetes version was explained as Talos'; fi
retry='  Machine config fetch attempt 1/3 failed on 192.0.2.1 (retrying in 5s): failed to fetch: rpc error: code = Unavailable'
goes 'a read that worked on a second attempt' "${none}" "${config}${retry}\n"
goes 'a retried image check of a named server' "${none}" "${config}${retry/Machine config fetch attempt 1\/3 failed on 192.0.2.1/schematic check attempt 1/3 failed on worker-1}\n"
goes 'a retried read of a hidden address' "${none}" "${config}${retry/192.0.2.1/<address hidden>}\n"
goes 'a retried read after a settings diff' "$(plan inPlaceChanges machine.config aa bb)" "${config}${diff_text}${retry}\n"
stops 'a read whose last attempt is not known' "${none}" "${config}${retry}\n${retry/1\/3/2/3}\n"
stops 'the same read right after a settings diff' "$(plan inPlaceChanges machine.config aa bb)" "${config}${diff_text%\\n}${retry/1\/3/2/3}\n"
stops 'an indented message after a settings diff' "$(plan inPlaceChanges machine.config aa bb)" "${config}${diff_text}  Would replace server worker-1\n"

# KSail counts no changes here, but the real update upgraded the servers. The first
# output is from a trial on Hetzner, the second from Docker (ksail#8542).
stops 'a Talos upgrade that KSail does not count' "${none}" "${config}ℹ distribution upgrade path: v1.12.4 → v1.14.6 (28 step(s))\nℹ Dry run complete. No distribution upgrades applied.\nℹ No changes detected\n"
stops 'a Kubernetes upgrade that KSail does not count' "${none}" "${config}ℹ Kubernetes upgrade path: v1.36.0 → v1.36.8 (1 step(s))\nℹ No changes detected\n"
# A byte that is no valid text, and a reader that breaks: the lines after it still count.
utf8="$(locale -a 2>/dev/null | grep -iE '^(en_US|C)\.utf-?8$' | sed -n 1p || true)"
LC_ALL="${utf8:-C}" stops 'a message after a byte that is no text' "${none}" "${config}\xff\xfe\nWould replace server worker-1\n"
grep -Fq 'Would replace server worker-1' "${tmp_dir}/output" || fail 'the message after the byte was lost'
mkdir "${tmp_dir}/broken"
real_sed="$(command -v sed)"
# shellcheck disable=SC2016 # for the fake, not this shell
printf '#!/usr/bin/env bash\nif [[ "${*: -1}" == */messages ]]; then exit 1; fi\nexec "%s" "$@"\n' "${real_sed}" >"${tmp_dir}/broken/sed"
chmod +x "${tmp_dir}/broken/sed"
PATH="${tmp_dir}/broken:${PATH}" stops 'messages that cannot be read' "${none}"
grep -Fq "KSail's messages cannot be read" "${tmp_dir}/output" || fail 'the unreadable messages were not the reason'
stops 'only the line that announces an upgrade path' "${none}" "${config}ℹ distribution upgrade path: v1.12.4 → v1.14.6 (28 step(s))\n"
stops 'a search for newer versions' "${none}" "${config}► discovering available distribution versions from ghcr.io/siderolabs/installer\n"
stops 'the sentence that nothing changed' "${none}" "${config}ℹ No changes detected\n"

stops 'a new message right after a settings diff' "$(plan inPlaceChanges machine.config aa bb)" "${config}${diff_text%\\n}  Would replace server worker-1\n"
stops 'a sentence after the empty line that ends a diff' "$(plan inPlaceChanges machine.config aa bb)" "${config}${diff_text}- a server will be replaced\n"
stops 'a sentence that only holds the header of a diff' "$(plan inPlaceChanges machine.config aa bb)" "${config}a server will be replaced:  Machine config drift (secrets redacted):\n"
stops 'a sentence after the header of a diff' "$(plan inPlaceChanges machine.config aa bb)" "${config}  Machine config drift (secrets redacted): a server will be replaced\n"
for mark in ⚠ ✗ ℹ; do
  stops "a ${mark} between the lines of a diff" "$(plan inPlaceChanges machine.config aa bb)" "${config}${diff_text%\\n}- ${mark} something\n"
done
stops 'a long settings diff that KSail cut off' "$(plan inPlaceChanges machine.config aa bb)" "${config}${diff_text%\\n}... (12 more diff lines)\n"
grep -Fq 'Split the change' "${tmp_dir}/output" || fail 'the cut-off diff was not explained'

# Changed settings that restart or replace servers show only in the diff.
settings_diff="  Machine config drift (secrets redacted):\n--- a\n+++ b\n@@ -1,4 +1,4 @@\n cluster:\n     network:\n"
for change in '         cni:\n-            name: none\n+            name: flannel' '-        cni:\n-            name: none' \
  '-        diskQuotaSupport: true\n+        diskQuotaSupport: false' '+kind: K8sFlannelCNIConfig' \
  '+    systemDiskEncryption:' '-encryption:' '-        cni:' '+            name: none' '-    provider: luks2' '+          nodeID: {}'; do
  stops "a restart that only the diff shows: ${change}" "$(plan inPlaceChanges machine.config aa bb)" "${config}${settings_diff}${change}\n"
  grep -Fq 'a setting that restarts or replaces servers' "${tmp_dir}/output" || fail "the restart was not explained: ${change}"
done
goes 'the same settings beside another change' "$(plan inPlaceChanges machine.config aa bb)" "${config}${settings_diff}         cni:\n             name: none\n+        dnsDomain: example.org\n"

# KSail replaces a pool server on another Talos version, and does not say so.
for servers in 'v0.1.0 v0.0.9' 'v0.1.0 v0.2.0' 'v0.1.01' 'v0a1.0' '' away; do
  FAKE_SERVERS="${servers}" stops "servers that run: ${servers}" "${none}"
done
FAKE_SERVERS='v0.1.0 v0.0.9' stops 'one server on another version' "${none}"
grep -Fq 'Talos (v0.0.9) on 1 server(s)' "${tmp_dir}/output" || fail 'the other version was not shown'
stops 'a Talos upgrade' "${none}" "${config}${talos}"
stops 'a Kubernetes upgrade' "${none}" "${config}${kubernetes}"
stops 'a new boot image' "${none}" "${config}${image}"
stops 'an upgrade right after a settings diff' "$(plan inPlaceChanges machine.config aa bb)" "${config}${diff_text}${image}"
stops 'an unknown message' "${none}" "${config}something new\n"
stops 'a warning' "${none}" "${config}⚠ something\n"
stops 'a warning inside a settings diff' "$(plan inPlaceChanges machine.config aa bb)" "${config}${diff_text}  ⚠ Failed to detect machine config drift\n"
for list in rebootRequired recreateRequired rollingRecreate wipeRequired unknownBaseline; do
  stops "a change in ${list}" "$(plan "${list}" machine.config aa bb)"
done
stops 'two missing workers' "$(plan inPlaceChanges workers 1 3)"
grep -Fq 'More than one worker is missing, or the count was changed. Ask a maintainer.' "${tmp_dir}/output" || fail 'two missing workers did not lead to a maintainer'
if grep -Fq 'scenario 1' "${tmp_dir}/output"; then fail 'two missing workers led to the steps for one'; fi
if grep -Fq 'setting workers' "${tmp_dir}/output"; then fail 'the stop offered to name missing workers'; fi
stops 'one missing worker and a raised count' "$(plan inPlaceChanges workers 2 4)"
goes 'a refreshed registry login' "$(plan inPlaceChanges cluster.localRegistry.credentials old new)"
stops 'fewer workers' "$(plan inPlaceChanges workers 3 2)"
stops 'a worker count that is no number' "$(plan inPlaceChanges workers '' 3)"
stops 'one more control plane' "$(plan inPlaceChanges controlPlanes 3 4)"
stops 'another component' "$(plan inPlaceChanges cluster.cni Cilium None)"
stops 'one refused change among allowed ones' "$(plan inPlaceChanges machine.config aa bb inPlaceChanges cluster.csi a b)"

stops 'no output' '' ''
stops 'a plan that is not JSON' 'No changes detected'
stops 'two plans' "${none}${none}"
stops 'a plan without its lists' '{"totalChanges":0}'
stops 'a plan that lacks one list' "$(jq -c 'del(.recreateRequired)' <<<"${none}")"
stops 'a change without a name' "$(jq -c '.totalChanges = 1 | .inPlaceChanges = [{oldValue: "a", newValue: "b"}]' <<<"${none}")"
stops 'a plan that asks for confirmation' "$(jq -c '.requiresConfirmation = true' <<<"${none}")"
stops 'a plan that does not say whether it asks' "$(jq -c 'del(.requiresConfirmation)' <<<"${none}")"
stops 'a total that does not match' "$(jq -c '.totalChanges = 1' <<<"${none}")"
FAKE_PLAN_EXIT=3 stops 'a failed plan' "${none}"
grep -Fq 'does not respond, see docs/dr/runbook.md, scenario 1' "${tmp_dir}/output" || fail 'a failed plan did not lead to the runbook'
FAKE_HANG=1 KSAIL_PLAN_SECONDS=1 stops 'a plan that takes too long' "${none}"
grep -Fq 'does not respond, see docs/dr/runbook.md, scenario 1' "${tmp_dir}/output" || fail 'a slow plan did not lead to the runbook'
KSAIL_PLAN_SECONDS=never stops 'a time limit that is no number' "${none}"

# A stop prints the lines that would name the changes, and nothing for a removal.
stops 'new chart values and two upgrades' "$(plan inPlaceChanges cluster.csi.chartValues aa bb rollingRecreate cluster.cni a b)" "${config}${talos}${image}"
[[ "$(grep -E '^[0-9]{4}-' "${tmp_dir}/output")" == "$(day 7)  setting cluster.csi.chartValues" ]] || fail 'the stop did not print exactly the one line that may be named'
grep -Fq 'A deploy never changes the Talos version' "${tmp_dir}/output" || fail 'the stop did not say why a deploy makes no Talos change'
stops 'two Kubernetes messages' "${none}" "${config}${kubernetes}"
[[ "$(grep -Fxc "$(day 7)  kubernetes v1.37.0" "${tmp_dir}/output")" == 1 ]] || fail 'the stop did not print the Kubernetes line once'
stops 'one more control plane' "$(plan inPlaceChanges controlPlanes 2 3)"
if grep -Fq 'If these changes are planned' "${tmp_dir}/output"; then fail 'the stop offered to name a control plane'; fi

# Without a pin KSail upgrades to the newest version.
for pins in null:v0.1.0 latest:v0.1.0 v1.36.4: v1.36.4:latest; do
  pin "${pins%%:*}" "${pins#*:}"
  stops "a missing pin: ${pins}" "${none}"
  grep -Fq 'pins no version' "${tmp_dir}/output" || fail "the missing pin was not named: ${pins}"
done
pin v1.36.4 v0.1.0

# The printed lines work as they are, whatever KSail calls the setting.
pools="$(plan inPlaceChanges 'cluster.autoscaler.node.pools[autoscale-longhorn-v2].max' 1 2 \
  inPlaceChanges 'cluster.autoscaler.node.pools[autoscale-cx33]' '' Added inPlaceChanges cluster.autoscaler.node.maxNodesTotal 6 7 \
  inPlaceChanges cluster.autoscaler.node.chartValues aa bb inPlaceChanges cluster.csi.chartValues aa bb)"
stops 'more pool servers' "${pools}" "${config}${kubernetes}"
grep -E '^[0-9]{4}-[0-9]{2}-[0-9]{2}  ' "${tmp_dir}/output" >"${planned}"
[[ "$(wc -l <"${planned}")" -eq 6 ]] || fail 'the stop did not print one line for each change'
goes 'the changes that a stop printed' "${pools}" "${config}${kubernetes}"
stops 'the same change to another pool' "$(plan inPlaceChanges 'cluster.autoscaler.node.pools[autoscale-longhorn-v1].max' 1 2)"

# A pool change that does more than add capacity stops, even when it is named.
# <setting>|<old>|<new>
for change in 'pools[p-1]|Removed|' 'pools[p-1].max|2|1' 'pools[p-1].min|1|0' 'pools[p-1].max||2' 'pools[p-1].serverType|cx33|cx43' \
  'pools[p-1].location|fsn1|nbg1' 'pools[p-1].labels|a=b|a=c' 'pools[p-1].taints||a=b' 'maxNodesTotal|7|6' 'maxNodesTotal|0|6' \
  'enabled|true|false' 'scaleDownUnneededTime|10m|1m' 'skipNodesWithLocalStorage|true|false' 'chartValues|aa|bb'; do
  IFS='|' read -r setting old new <<<"${change}"
  setting="cluster.autoscaler.node.${setting}"
  printf '%s setting %s\n%s setting cluster.autoscaler.node.chartValues\n' "$(day 1)" "${setting}" "$(day 1)" >"${planned}"
  stops "a named pool change: ${change}" "$(plan inPlaceChanges "${setting}" "${old}" "${new}")"
  grep -Fq 'A pool change may only add capacity' "${tmp_dir}/output" || fail "the pool change was not explained: ${change}"
  if grep -Fq 'If these changes are planned' "${tmp_dir}/output"; then fail "the stop offered to name: ${change}"; fi
done

# An old storage pool whose servers KSail leaves alone may go, with the Helm values that name it.
# The pool with the extra disk is then no longer declared, only listed.
cp "${tmp_dir}/repo/ksail.prod.yaml" "${tmp_dir}/pins"
pools=cluster.autoscaler.node.pools
yq -i 'del(.spec.cluster.autoscaler.node.pools[0]) | .spec.provider.hetzner.autoscalerNodePoolNames = ["autoscale-cx43", "autoscale-longhorn-v1"]' "${tmp_dir}/repo/ksail.prod.yaml"
printf '%s setting %s\n' "$(day 1)" "${pools}[autoscale-longhorn-v1]" "$(day 1)" "${pools}[autoscale-longhorn-v2]" \
  "$(day 1)" "${pools}[autoscale-cx43]" "$(day 1)" cluster.autoscaler.node.chartValues >"${planned}"
removed="$(plan inPlaceChanges "${pools}[autoscale-longhorn-v1]" Removed '' inPlaceChanges cluster.autoscaler.node.chartValues aa bb)"
goes 'a removed storage pool whose servers stay' "${removed}"
goes 'new settings after that' "$(plan inPlaceChanges machine.config aa bb)"
stops 'a removed storage pool that is not listed' "$(plan inPlaceChanges "${pools}[autoscale-longhorn-v2]" Removed '')"
stops 'a removed pool of another kind, although it is listed' "$(plan inPlaceChanges "${pools}[autoscale-cx43]" Removed '')"
stops 'a lower limit of such a pool' "$(plan inPlaceChanges "${pools}[autoscale-longhorn-v1].max" 2 1)"
stops 'the Helm values alone' "$(plan inPlaceChanges cluster.autoscaler.node.chartValues aa bb)"
printf '# nothing planned\n' >"${planned}"
stops 'a removed storage pool that is not named' "${removed}"
yq -i '.spec.cluster.autoscaler.node.pools = [{"name": "autoscale-longhorn-v1"}]' "${tmp_dir}/repo/ksail.prod.yaml"
stops 'the pool declared without its disk, although it is listed' "$(plan inPlaceChanges machine.config aa bb)"
grep -Fq 'does not declare the extra disk' "${tmp_dir}/output" || fail 'the missing disk was not the reason'
mv "${tmp_dir}/pins" "${tmp_dir}/repo/ksail.prod.yaml"

# Named changes. Each name permits its own change at its own version only.
for line in 'talos v0.2.0' 'image v0.1.0'; do
  printf '%s %s\n' "$(day 1)" "${line}" >"${planned}"
  stops "a line that names: ${line}" "${none}"
done
printf '%s setting cluster.talos.version\n' "$(day 0)" >"${planned}"
stops 'a Talos upgrade named as a setting' "$(plan inPlaceChanges cluster.talos.version v0.1.0 v0.2.0)" "${config}${talos}"
stops 'the same without a message' "$(plan inPlaceChanges cluster.talos.version v0.1.0 v0.2.0)"
stops 'a lower Talos version named as a setting' "$(plan inPlaceChanges cluster.talos.version v0.2.0 v0.1.0)" "${config}ℹ cluster is at v0.2.0 which is newer than pinned version v0.1.0; skipping downgrade\n"
stops 'the same without the message' "$(plan inPlaceChanges cluster.talos.version v0.2.0 v0.1.0)"
stops 'an upgrade that recreates the cluster' "$(plan inPlaceChanges cluster.talos.version v0.1.0 v0.2.0)" "${config}ℹ This distribution upgrade deletes and recreates the cluster.\n${talos}"
printf '%s kubernetes v1.37.0' "$(day 14)" >"${planned}"
goes 'a named Kubernetes upgrade, on a last line without an end' "$(plan inPlaceChanges cluster.kubernetesVersion 1.36.4 1.37.0)" "${config}${kubernetes}"
stops 'a Kubernetes upgrade to another version' "${none}" "${config}${kubernetes//v1.37.0/v1.38.0}"
stops 'a Talos upgrade when Kubernetes is named' "${none}" "${config}${talos}${kubernetes}"
stops 'a replacement when an upgrade is named' "$(plan rollingRecreate cluster.kubernetesVersion 1.36.4 1.37.0)" "${config}${kubernetes}"
stops 'a lower Kubernetes version, even when named' "$(plan inPlaceChanges cluster.kubernetesVersion 1.38.0 1.37.0)"

printf '%s setting cluster.csi.chartValues\n%s setting controlPlanes\n' "$(day 1)" "$(day 1)" >"${planned}"
goes 'a named setting' "$(plan inPlaceChanges cluster.csi.chartValues aa bb)"
stops 'a setting that is not named' "$(plan inPlaceChanges cluster.cni.cilium.chartValues aa bb)"
stops 'a named setting that needs a replacement' "$(plan rollingRecreate cluster.csi.chartValues aa bb)"
printf '%s setting workers\n' "$(day 1)" >"${planned}"
goes 'a named increase by two workers' "$(plan inPlaceChanges workers 3 5)"
stops 'fewer workers, even when named' "$(plan inPlaceChanges workers 3 2)"
printf '%s setting controlPlanes\n' "$(day 1)" >"${planned}"
stops 'a control-plane count, even when named' "$(plan inPlaceChanges controlPlanes 3 2)"

printf '%s setting cluster.controlPlanes\n' "$(day 1)" >"${planned}"
stops 'fewer control planes, even when named in full' "$(plan inPlaceChanges cluster.controlPlanes 3 1)"
printf '%s kubernetes v1.99.1\n' "$(day 1)" >"${planned}"
stops 'a Kubernetes version other than the named one, without a message' "$(plan inPlaceChanges cluster.kubernetesVersion 1.98.0 1.99.2)"

printf '%s kubernetes v1.37.0\n' "$(day -1)" >"${planned}"
stops 'a name that has ended' "${none}" "${config}${kubernetes}"
goes 'an empty plan beside a name that has ended' "${none}"
printf '%s kubernetes v1.37.0\n' "$(day 16)" >"${planned}"
stops 'a name that ends too far ahead' "${none}" "${config}${kubernetes}"
printf '%s kubernetes everything\n' "$(day 1)" >"${planned}"
stops 'a line that cannot be read' "${none}"
for line in "$(day 1)x kubernetes v1.37.0" "$(day 1) kubernetes v1.37.0 v1.38.0"; do
  printf '%s\n' "${line}" >"${planned}"
  stops "a line that cannot be read: ${line}" "${none}"
done
rm "${planned}"
stops 'a missing list' "${none}"

# Another KSail version than main had: only an empty plan or named changes pass.
printf '# nothing planned\n' >"${planned}"
settings="$(plan inPlaceChanges machine.config aa bb)"
queue_event "$(git_test rev-parse HEAD^)"
export GITHUB_EVENT_PATH="${tmp_dir}/event"
goes 'an empty plan with a new KSail version' "${none}"
stops 'settings with a new KSail version' "${settings}" "${config}${diff_text}"
grep -Fq 'KSail is 7.1.0 and main had 7.0.0' "${tmp_dir}/output" || fail 'the version change was not explained'
stops 'a missing worker with a new KSail version' "$(plan inPlaceChanges workers 2 3)"
grep -Fq 'Replace it first: docs/dr/runbook.md, scenario 1' "${tmp_dir}/output" || fail 'the stop did not point to the runbook'
stops 'a skipped downgrade with a new KSail version' "${none}" "${config}ℹ cluster is at v0.2.0 which is newer than pinned version v0.1.0; skipping downgrade\n"
printf '%s setting machine.config\n' "$(day 1)" >"${planned}"
goes 'named settings with a new KSail version' "${settings}" "${config}${diff_text}"
stops 'a named setting that needs a replacement with a new KSail version' "$(plan rollingRecreate machine.config aa bb)"
printf '# nothing planned\n' >"${planned}"
queue_event 0000000000000000000000000000000000000000
stops 'settings when the queue base cannot be read' "${settings}"
FAKE_VERSION='' stops 'settings when neither KSail version can be read' "${settings}"
queue_event "$(git_test rev-parse HEAD)"
goes 'settings with the same KSail version' "${settings}" "${config}${diff_text}"
# The heal runs in the same event, but has checked out main.
queue_event "$(git_test rev-parse HEAD^)" 1111111111111111111111111111111111111111
goes 'settings in the heal after main moved to another KSail version' "${settings}" "${config}${diff_text}"
stops 'a skipped downgrade in the heal' "${none}" "${config}ℹ cluster is at v0.2.0 which is newer than pinned version v0.1.0; skipping downgrade\n"
queue_event "$(git_test rev-parse HEAD)"
FAKE_VERSION='' stops 'settings when the KSail version cannot be read' "${settings}"
unset GITHUB_EVENT_PATH
FAKE_VERSION=7.0.0 stops 'settings from an older KSail on a workstation' "${settings}"

# The workflow that resizes the control planes: its one replacement, and nothing else.
type=provider.hetzner.controlPlaneServerType
guard() {
  code=0
  (cd "${tmp_dir}/repo" && KSAIL_PLANNED_RESIZE=cx43 FAKE_PLAN="$1" FAKE_MESSAGES="${2-${config}}" ./scripts/guard-ksail-plan.sh) >"${tmp_dir}/output" 2>&1 || code=$?
}
guard "$(plan rollingRecreate "${type}" cx33 cx43)"
[[ "${code}" == 0 ]] || fail 'the planned resize was stopped'
guard "$(plan rollingRecreate "${type}" cx33 cx43 | jq -c '.requiresConfirmation = true')"
[[ "${code}" == 0 ]] || fail 'the planned resize was stopped, because it needs confirmation'
guard "${none}"
[[ "${code}" == 0 ]] || fail 'a finished resize was stopped'
printf '%s setting machine.config\n' "$(day 1)" >"${planned}"
for other in "rollingRecreate ${type} cx33 cx53" "rollingRecreate provider.hetzner.workerServerType cx33 cx43" "recreateRequired ${type} cx33 cx43" \
  'inPlaceChanges workers 3 2' 'inPlaceChanges workers 2 3' 'inPlaceChanges machine.config aa bb'; do
  # shellcheck disable=SC2086 # four words
  guard "$(plan rollingRecreate "${type}" cx33 cx43 ${other})"
  [[ "${code}" != 0 ]] || fail "the resize went on with: ${other}"
done
guard "$(plan rollingRecreate "${type}" cx33 cx43)" "${config}${talos}"
[[ "${code}" != 0 ]] || fail 'the resize went on with a waiting Talos upgrade'
stops 'the same resize in a deploy' "$(plan rollingRecreate "${type}" cx33 cx43)"

# The same for the workers. One worker too many is what a stopped run leaves behind.
export KSAIL_PLANNED_RESIZE_ROLE=workers
worker_type=provider.hetzner.workerServerType
guard "$(plan rollingRecreate "${worker_type}" cx33 cx43)"
[[ "${code}" == 0 ]] || fail 'the planned worker resize was stopped'
guard "$(plan rollingRecreate "${worker_type}" cx33 cx43 inPlaceChanges workers 4 3)"
[[ "${code}" == 0 ]] || fail 'the resize could not go on after it stopped with one worker too many'
guard "$(plan inPlaceChanges cluster.workers 4 3)"
[[ "${code}" == 0 ]] || fail 'the last old worker could not be removed'
for other in "rollingRecreate ${worker_type} cx33 cx53" "rollingRecreate ${type} cx33 cx43" "recreateRequired ${worker_type} cx33 cx43" \
  'inPlaceChanges workers 5 3' 'inPlaceChanges workers 2 3' 'inPlaceChanges controlPlanes 4 3' 'inPlaceChanges machine.config aa bb'; do
  # shellcheck disable=SC2086 # four words
  guard "$(plan rollingRecreate "${worker_type}" cx33 cx43 ${other})"
  [[ "${code}" != 0 ]] || fail "the worker resize went on with: ${other}"
done
stops 'the same worker resize in a deploy' "$(plan rollingRecreate "${worker_type}" cx33 cx43)"
stops 'fewer workers in a deploy' "$(plan inPlaceChanges workers 4 3)"
export KSAIL_PLANNED_RESIZE_ROLE=storage
guard "$(plan rollingRecreate "${worker_type}" cx33 cx43)"
[[ "${code}" != 0 ]] || fail 'a resize of an unknown kind of server went on'
unset KSAIL_PLANNED_RESIZE_ROLE

# The workflow that removes iSCSI: the restart on its one image, and nothing else.
new_image=cbe8b54248ecae548fdd6a6240d0cbd5ad1ce85d4f5d1c1e250a69d619c5d1c2
workflow_ref=devantler-tech/platform/.github/workflows/remove-iscsi-from-servers.yaml@refs/heads/main
mkdir -p "${tmp_dir}/repo/talos"
sed '/^ *- siderolabs\/iscsi-tools$/d' "${repo_root}/talos/factory-schematic.yaml" >"${tmp_dir}/repo/talos/factory-schematic.yaml"
guard() {
  code=0
  (cd "${tmp_dir}/repo" && KSAIL_PLANNED_IMAGE="${IMAGE-${new_image}}" GITHUB_WORKFLOW_REF="${REF-${workflow_ref}}" \
    GITHUB_EVENT_NAME="${EVENT-workflow_dispatch}" FAKE_PLAN="$1" FAKE_MESSAGES="${2-${config}${image}}" \
    ./scripts/guard-ksail-plan.sh) >"${tmp_dir}/output" 2>&1 || code=$?
}
refuses() {
  guard "$2" "${3-${config}${image}}"
  [[ "${code}" != 0 ]] || fail "the new image went on with $1"
}
restart=(rebootRequired distribution.image 'running boot image' 'configured boot image')
new_image_plan="$(plan "${restart[@]}" | jq -c '.requiresConfirmation = true')"
new_image_diff="  Machine config drift (secrets redacted):\n--- a\n+++ b\n-    image: factory.talos.dev/hcloud-installer/aa:v0.1.0\n+    image: factory.talos.dev/hcloud-installer/${new_image}:v0.1.0\n\n"
guard "${new_image_plan}"
[[ "${code}" == 0 ]] || fail 'the new image was stopped'
guard "$(plan "${restart[@]}" inPlaceChanges machine.config aa bb inPlaceChanges autoscalerWorkerTemplate cc dd)" "${config}${new_image_diff}${image}"
[[ "${code}" == 0 ]] || fail 'the new image was stopped with its own settings'
guard "${none}" "${config}"
[[ "${code}" == 0 ]] || fail 'a finished round was stopped'
printf '%s setting cluster.cni\n%s kubernetes v1.37.0\n' "$(day 1)" "$(day 1)" >"${planned}"
for other in 'recreateRequired distribution.image a b' 'rollingRecreate distribution.image a b' 'wipeRequired disk a b' 'unknownBaseline distribution.image a b' \
  "rollingRecreate ${type} cx33 cx43" "rollingRecreate ${worker_type} cx33 cx43" 'rebootRequired distribution.image a b' 'rebootRequired cluster.talos.version a b' \
  'inPlaceChanges workers 3 2' 'inPlaceChanges workers 2 3' 'inPlaceChanges controlPlanes 3 2' 'inPlaceChanges cluster.cni a b' \
  'inPlaceChanges cluster.kubernetesVersion 1.36.4 1.37.0' 'inPlaceChanges cluster.autoscaler.node.pools[a] Removed x'; do
  # shellcheck disable=SC2086 # four words
  refuses "${other}" "$(plan "${restart[@]}" ${other})"
done
printf '# nothing planned\n' >"${planned}"
refuses 'another Talos version' "${new_image_plan}" "${config}${image}${talos}"
refuses 'an image at another version' "${new_image_plan}" "${config}ℹ Would reconcile distribution image at v0.2.0.\n"
refuses 'another image in the settings' "${new_image_plan}" "${config}${new_image_diff//${new_image}/bb}${image}"
refuses 'disk encryption in the settings' "${new_image_plan}" "${config}${new_image_diff%\\n}+    encryption: {}\n\n${image}"
grep -Fq 'a setting that restarts or replaces servers: +    encryption: {}' "${tmp_dir}/output" || fail 'the encryption was not the reason'
IMAGE="${new_image/c/d}" refuses 'an ID that is not approved' "${new_image_plan}"
KSAIL_PLANNED_RESIZE=cx43 refuses 'a resize' "${new_image_plan}"
EVENT=merge_group refuses 'a merge queue event' "${new_image_plan}"
for ref in '' "${workflow_ref/remove-iscsi-from-servers/ci}" "${workflow_ref/main/other}"; do
  REF="${ref}" refuses "the workflow '${ref}'" "${new_image_plan}"
done
cp "${repo_root}/talos/factory-schematic.yaml" "${tmp_dir}/repo/talos/"
if grep -q iscsi "${tmp_dir}/repo/talos/factory-schematic.yaml"; then refuses 'files that still name iSCSI' "${new_image_plan}"; fi
rm -r "${tmp_dir}/repo/talos"
refuses 'no image file' "${new_image_plan}"
stops 'the same image in a deploy or a heal' "${new_image_plan}" "${config}${image}"
stops 'the same row alone in a deploy' "$(plan "${restart[@]}")"

resize_workflow="${repo_root}/.github/workflows/resize-permanent-servers.yaml"
# shellcheck disable=SC2016 # yq's variables, not the shell's
yq -e '[.jobs.resize.steps[].run // ""] as $runs
  | ($runs | to_entries | map(select(.value == "KSAIL_PLANNED_RESIZE=\"${SERVER_TYPE}\" KSAIL_PLANNED_RESIZE_ROLE=\"${ROLE}\" ./scripts/guard-ksail-plan.sh")) | .[0].key) as $guard
  | ($runs | to_entries | map(select(.value | contains("cluster update --yes"))) | .[0].key) as $update
  | $guard < $update' "${resize_workflow}" >/dev/null || fail 'the resize does not read the plan first'

# Workers are replaced only with a KSail that creates the new server first.
mkdir -p "${tmp_dir}/setup/.github/scripts"
printf '#!/bin/sh\necho installed\n' >"${tmp_dir}/setup/.github/scripts/setup-ksail.sh"
chmod +x "${tmp_dir}/setup/.github/scripts/setup-ksail.sh"
yq -r '.jobs.resize.steps[] | select(.env.KSAIL_VERSION) | .run' "${resize_workflow}" >"${tmp_dir}/setup/step.sh"
first_safe="$(yq -r '.jobs.resize.steps[] | select(.env.KSAIL_VERSION) | .env.FIRST_KSAIL_FOR_WORKERS' "${resize_workflow}")"
[[ -z "${first_safe}" || "${first_safe}" =~ ^[0-9]+\.[0-9]+\.[0-9]+$ ]] || fail "the first KSail release for workers is no version: ${first_safe}"
installs() { # role, first safe release, installed release
  local said
  said="$(cd "${tmp_dir}/setup" && ROLE="$1" FIRST_KSAIL_FOR_WORKERS="$2" KSAIL_VERSION="$3" bash -e step.sh 2>&1)" && [[ "${said}" == installed ]]
}
installs control-planes '' 7.225.12 || fail 'a resize of the control planes needs the release for workers'
! installs workers '' 99.0.0 || fail 'workers can be replaced before a safe KSail is named'
! installs workers 7.231.0 7.225.12 || fail 'workers can be replaced with a KSail that is too old'
! installs workers 7.231.0 7.99.0 || fail 'workers can be replaced with a KSail that is too old'
installs workers 7.231.0 7.231.0 || fail 'workers cannot be replaced with the first safe KSail'
installs workers 7.231.0 7.231.10 || fail 'workers cannot be replaced with a newer KSail'

# The list in the repository can be read as it is.
cp "${repo_root}/scripts/planned-server-changes.txt" "${planned}"
goes 'an empty plan with the list in the repository' "${none}"

# No other command reads a plan.
: >"${FAKE_UPDATES}"
(cd "${tmp_dir}/repo" && FAKE_PLAN='' FAKE_MESSAGES='' ./scripts/run-ksail-prod.sh workload reconcile) >"${tmp_dir}/output" 2>&1 || fail 'workload reconcile was stopped'
[[ "$(cat "${FAKE_UPDATES}")" == '--config ksail.prod.yaml workload reconcile' ]] || fail 'workload reconcile changed'

printf 'PASS: the cluster update runs only for a plan that is empty, harmless or named in advance\n'
