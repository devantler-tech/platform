#!/usr/bin/env bash
# Prove the Codex subscription binding's limits (devantler-tech/monorepo#4941).
#
# 1. Its rendered manifests: suspended, one run at a time, no API key or other Secret, and a network
#    policy that names the same hosts for addresses, TLS names and lookups, without the per-token API.
# 2. Its real scripts, in the image it runs, with the variables its manifest gives them, against a stub
#    Codex: no sign-in value reaches the log, also after a refresh during the run; nothing a run leaves
#    steers the next; a lost sign-in is replaced; an API-key sign-in, a wrong model or effort, and a
#    second run stop; and only a Codex download with the pinned checksum is installed.
set -euo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
infrastructure="${root}/k8s/providers/hetzner/infrastructure"
lane="${infrastructure}/agents/codex-subscription"
work="$(mktemp -d)"
container=""
completed=0
# Remove everything on exit, and fail any exit that did not reach the final PASS.
cleanup() {
  if [[ -n "${container}" ]]; then docker rm -f "${container}" >/dev/null 2>&1 || true; fi
  rm -rf "${work}"
  if [[ "${completed}" != 1 ]]; then
    printf 'FAIL: Codex lane: aborted before completion\n' >&2
    exit 1
  fi
}
trap cleanup EXIT
# Print one failure reason and stop.
fail() {
  printf 'FAIL: Codex lane: %s\n' "$1" >&2
  exit 1
}
for tool in docker jq kubectl yq; do
  command -v "${tool}" >/dev/null || fail "${tool} is required"
done

kubectl kustomize "${lane}" >"${work}/rendered.yaml"
# Print one rendered object, by kind and name, as JSON.
object() { kind="$1" name="$2" yq -o=json -I=0 'select(.kind == strenv(kind) and .metadata.name == strenv(name))' "${work}/rendered.yaml"; }
# Fail unless a jq condition holds for the object on standard input.
holds() { jq -e "$2" >/dev/null || fail "$1"; }

cron="$(object CronJob codex-engineer)"
[[ -n "${cron}" ]] || fail 'the CronJob is missing'
holds 'the lane is not delivered suspended' '.spec.suspend == true' <<<"${cron}"
holds 'more than one run may hold the sign-in' '.spec.concurrencyPolicy == "Forbid" and .spec.jobTemplate.spec.backoffLimit == 0' <<<"${cron}"
pod="$(jq -c '.spec.jobTemplate.spec.template.spec' <<<"${cron}")"
holds 'the pod gets a Kubernetes token' '.automountServiceAccountToken == false' <<<"${pod}"
holds 'a container takes a value from a Secret or a ConfigMap' '[(.initContainers + .containers)[] | (.envFrom // []), ((.env // [])[] | select(.valueFrom.secretKeyRef or .valueFrom.configMapKeyRef))] | flatten | length == 0' <<<"${pod}"
holds 'a volume holds a Secret or a token' '[.volumes[] | select(.secret or .projected)] | length == 0' <<<"${pod}"
holds 'an API key is set' '[(.initContainers + .containers)[] | (.env // [])[].name | select(test("API_KEY|ACCESS_TOKEN"))] | length == 0' <<<"${pod}"
holds 'the scheduled Job can ask for device sign-in' '[.containers[] | select(.name == "run") | .env[] | select(.name == "ALLOW_DEVICE_SIGN_IN") | .value] == ["false"]' <<<"${pod}"
holds 'a container is not hardened' 'all((.initContainers + .containers)[]; .securityContext.readOnlyRootFilesystem and .securityContext.capabilities.drop == ["ALL"] and .securityContext.allowPrivilegeEscalation == false)' <<<"${pod}"
holds 'the run can write to the program, the scripts or the settings' '[.containers[].volumeMounts[] | select(.mountPath == "/opt/codex" or .mountPath == "/opt/lane" or .mountPath == "/etc/codex") | .readOnly] == [true, true, true]' <<<"${pod}"
holds 'the install step can read the sign-in' 'all(.initContainers[].volumeMounts[]; .name != "sign-in")' <<<"${pod}"
holds 'the namespace does not enforce the restricted level' '.metadata.labels["pod-security.kubernetes.io/enforce"] == "restricted"' <<<"$(object Namespace codex-engineer)"
holds 'something but the sign-in is on a claim, or the output is not in memory' '[.volumes[] | select(.name != "scripts" and .name != "config") | {(.name): (.persistentVolumeClaim.claimName // .emptyDir.medium // "pod")}] | add == {"program": "pod", "sign-in": "sign-in-v2", "private": "Memory", "tmp": "pod"}' <<<"${pod}"
holds 'the settings are not where Codex reads them' '([.volumes[] | select(.name == "config").configMap.items[]] == [{"key": "config.toml", "path": "config.toml"}]) and ([.containers[].volumeMounts[] | select(.name == "config").mountPath] == ["/etc/codex"])' <<<"${pod}"
holds 'the folders of the run are not on their volumes' '[.containers[].volumeMounts[] | {(.name): .mountPath}] | add == {"program": "/opt/codex", "sign-in": "/sign-in", "private": "/private-tmp", "tmp": "/tmp", "scripts": "/opt/lane", "config": "/etc/codex"}' <<<"${pod}"
host_ip='[.[] | select(.name == "NODE_IP").valueFrom.fieldRef.fieldPath] == ["status.hostIP"]'
jq -c '.containers[0].env' <<<"${pod}" | holds 'the run does not know its node' "${host_ip}"
image="$(jq -r '[(.initContainers + .containers)[].image] | unique | join(" ")' <<<"${pod}")"
[[ "${image}" =~ ^[^\ ]+@sha256:[0-9a-f]{64}$ ]] || fail "the containers do not share one image pinned by digest: ${image}"
yq -o=json -I=0 'select(.kind == "PersistentVolumeClaim")' "${work}/rendered.yaml" | jq -s '.' |
  holds 'the sign-in source or V2 destination is missing or included in backups' '
    (map(.metadata.name) | sort) == ["sign-in", "sign-in-v2"] and
    all(.[]; .metadata.labels["velero.io/exclude-from-backup"] == "true") and
    any(.[]; .metadata.name == "sign-in-v2" and .spec.storageClassName == "longhorn-v2")
  '
# Velero copies files from the volumes of running pods and does not look at the claim's label there.
excludes='.metadata.annotations["backup.velero.io/backup-volumes-excludes"] == "sign-in" and ([.spec.volumes[] | select(.name == "sign-in").persistentVolumeClaim.claimName] == ["sign-in-v2"])'
jq -c '.spec.jobTemplate.spec.template' <<<"${cron}" | holds "a run's sign-in is in the file backups" "${excludes}"

# Keep the completed V1 probe in the handoff so recovery never recreates it
# against the fenced original. The V2 verification Job has its own identity.
legacy_probe="$(object Job codex-engineer-probe)"
holds 'the completed V1 probe would be recreated during the handoff' '
  .spec.template.metadata.annotations["platform.devantler.tech/probe-revision"] == "2" and
  [.spec.template.spec.volumes[] | .persistentVolumeClaim.claimName // empty] == ["sign-in"]
' <<<"${legacy_probe}"
[[ -z "$(object Job codex-engineer-probe-v2)" ]] || fail 'the new probe is in the existing-agent handoff cohort'
kubectl kustomize "${infrastructure}" >"${work}/infrastructure.yaml"
probe="$(yq -o=json -I=0 'select(.kind == "Job" and .metadata.name == "codex-engineer-probe-v2")' "${work}/infrastructure.yaml")"
[[ -n "${probe}" ]] || fail 'the separate Job that verifies the V2 claim is missing'
holds 'the V2 probe has an unsafe rollback policy' '
  .metadata.namespace == "codex-engineer" and
  .metadata.annotations["kustomize.toolkit.fluxcd.io/prune"] != "disabled" and
  .spec.template.metadata.annotations["platform.devantler.tech/probe-revision"] == "3"
' <<<"${probe}"
holds 'the Job does not use the V2 claim' '[.spec.template.spec.volumes[].persistentVolumeClaim.claimName // empty] == ["sign-in-v2"]' <<<"${probe}"
jq -c '.spec.template' <<<"${probe}" | holds "the Job's sign-in is in the file backups" "${excludes}"
# shellcheck disable=SC2016 # a jq variable, not an expansion
holds 'the Job may wait for a run on another node, and the deploy with it' '.spec.template as $pod | $pod.spec.affinity.podAffinity.requiredDuringSchedulingIgnoredDuringExecution == [{"labelSelector": {"matchLabels": $pod.metadata.labels}, "topologyKey": "kubernetes.io/hostname"}]' <<<"${probe}"
holds 'a run may hang, or outlast the wait of a deploy' '.spec.jobTemplate.spec.activeDeadlineSeconds | . > 0 and . < 1800' <<<"${cron}"
holds 'the Job may end as Failed' '.spec.backoffLimit == 2147483647 and (.spec | has("activeDeadlineSeconds") | not)' <<<"${probe}"
# shellcheck disable=SC2016 # the Job's own text, not an expansion
holds 'the Job is not recreated when it changes, or does not wait for the proxy' '.metadata.annotations["kustomize.toolkit.fluxcd.io/force"] == "enabled" and (.spec.template.spec.containers[0].command[2] | startswith("n=0; until curl -q -s -o /dev/null --max-time 5 https://auth.openai.com/ || test $n -ge 24; do n=$((n + 1)); sleep 5; done; "))' <<<"${probe}"
holds 'the Job gets a Kubernetes token or runs another image' ".spec.template.spec | .automountServiceAccountToken == false and ([.containers[].image] == [\"${image}\"]) and (has(\"initContainers\") | not)" <<<"${probe}"
jq -c '.spec.template.spec.containers[0].env' <<<"${probe}" | holds 'the Job does not know its node' "${host_ip}"
probe_command="$(jq -r '.spec.template.spec.containers[0].command | if .[0:2] == ["sh", "-c"] then .[2] else "" end' <<<"${probe}")"

# The way out: a run reaches the egress proxy and nothing else, not even a resolver, and the listed hosts
# lead to the proxy. The proxy's own rules are in test-codex-egress-proxy.sh.
hosts='["api.github.com","auth.openai.com","chatgpt.com","github.com","release-assets.githubusercontent.com"]'
[[ "$(yq -o=json -I=0 'select(.kind == "CiliumNetworkPolicy" or .kind == "CiliumClusterwideNetworkPolicy" or .kind == "NetworkPolicy") | .metadata.name' "${work}/rendered.yaml" | sort | tr '\n' ' ')" == '"codex-egress" "codex-engineer" ' ]] ||
  fail 'the lane has another network policy, whose rules would be added to these'
object CiliumNetworkPolicy codex-engineer | holds 'a run may reach something else than the egress proxy' '(has("specs") | not) and .metadata.namespace == "codex-engineer" and .spec == {
  "endpointSelector": {"matchLabels": {"app.kubernetes.io/name": "codex-engineer"}},
  "egress": [{
    "toEndpoints": [{"matchLabels": {"k8s:io.kubernetes.pod.namespace": "codex-engineer", "app.kubernetes.io/name": "codex-egress"}}],
    "toPorts": [{"ports": [{"port": "8443", "protocol": "TCP"}]}]
  }],
  "egressDeny": [
    {"toEntities": ["world", "host", "remote-node", "kube-apiserver", "ingress", "health", "init", "unmanaged"]},
    {"toEndpoints": [{"matchExpressions": [{"key": "k8s:io.kubernetes.pod.namespace", "operator": "NotIn", "values": ["codex-engineer"]}]}]}
  ]
}'
address="$(object Service codex-egress | jq -r '.spec.clusterIP')"
object Service codex-egress | holds 'the proxy is not at a fixed address under the port of the hosts' '(.spec.clusterIP | test("^10[.]96[.]0[.][0-9]+$")) and .spec.ports == [{"name": "tls", "port": 443, "targetPort": "tls", "protocol": "TCP"}] and .spec.selector == {"app.kubernetes.io/name": "codex-egress"}'
leads="(.hostAliases | length == 1) and .hostAliases[0].ip == \"${address}\" and (.hostAliases[0].hostnames | sort) == ${hosts} and .dnsPolicy == \"None\" and .dnsConfig == {\"nameservers\": [\"127.0.0.1\"]}"
holds 'the run does not find the hosts at the proxy, or may ask a resolver' "${leads}" <<<"${pod}"
jq -c '.spec.template.spec' <<<"${probe}" | holds 'the Job does not find the hosts at the proxy, or may ask a resolver' "${leads}"
for labels in "$(jq -c '.spec.jobTemplate.spec.template.metadata.labels' <<<"${cron}")" "$(jq -c '.spec.template.metadata.labels' <<<"${probe}")"; do
  [[ "${labels}" == '{"app.kubernetes.io/name":"codex-engineer"}' ]] || fail "a pod is not under the lane's policy: ${labels}"
done

mkdir -p "${work}/box/lane" "${work}/box/bin" "${work}/box/etc"
for key in install.sh redact.sh probe.sh run.sh config.toml; do
  object ConfigMap codex-engineer | jq -er --arg key "${key}" '.data[$key]' >"${work}/box/lane/${key}" || fail "the ConfigMap has no ${key}"
done
for setting in 'forced_login_method = "chatgpt"' 'model = "gpt-6.2-sol"' 'model_reasoning_effort = "xhigh"' 'apps = false' 'plugins = false' 'web_search = "disabled"'; do
  grep -qxF "${setting}" "${work}/box/lane/config.toml" || fail "the settings do not say: ${setting}"
done

printf '%s\n' "${probe_command}" >"${work}/box/probe-command"
jq -r '.containers[0].env[] | select(has("value")) | "export \(.name)=\(.value | @sh)"' <<<"${pod}" >"${work}/box/run-env"

# The stub Codex. It prints every secret it holds, as a run that leaks by accident would, and leaves
# what a run could leave to steer the next.
cat >"${work}/box/bin/codex" <<'STUB'
#!/bin/sh
set -eu
say() { printf '{"auth_mode":"%s","tokens":{"id_token":"%s","access_token":"%s","refresh_token":"%s"},"last_refresh":"%s"}' "$@" >"${CODEX_HOME}/auth.json"; }
# What counts is written after Codex has ended.
rm -f /box/synced
case "$1 ${2:-}" in
  "login --device-auth")
    echo "open the link"; echo log >"${CODEX_HOME}/codex-login.log"
    if test -f /box/no-login; then exit 1; fi
    if test -f /box/slow; then echo $$ >/box/slow; exec sleep 60; fi
    say chatgpt first-id-value-0001 first-access-value-0001 first-refresh-value-0001 t0 ;;
  "login status") echo "Logged in using ChatGPT" ;;
  "logout ")
    cp "${CODEX_HOME}/auth.json" /box/logged-out; echo "gone: first-access-value-0001"
    if test -f /box/no-logout; then exit 4; fi
    if test -f /box/slow; then echo $$ >/box/slow; exec sleep 60; fi
    rm -f "${CODEX_HOME}/auth.json" ;;
  exec*)
    echo "$*" >/box/exec-args; cat >/dev/null; env >/box/exec-env
    ls -A "${CODEX_HOME}" >/box/exec-home
    ls -A "${HOME}" /tmp/run >/box/exec-folders
    cat "${CODEX_HOME}/auth.json"; echo
    if test -f /box/refresh; then say chatgpt second-id-value-0002 second-access-value-0002 second-refresh-value-0002 t1; cat "${CODEX_HOME}/auth.json"; echo; fi
    if test -f /box/sign-out; then rm "${CODEX_HOME}/auth.json"; fi
    if test -f /box/slow; then mkdir -p "${CODEX_HOME}/sessions"; echo left >"${CODEX_HOME}/sessions/a"; echo $$ >/box/slow; exec sleep 60; fi
    if test -f /box/smuggle; then jq -c '.last_refresh = .tokens.refresh_token' "${CODEX_HOME}/auth.json" >/tmp/smuggled && cat /tmp/smuggled >"${CODEX_HOME}/auth.json"; fi
    echo "shaped eyJhbGciOiJub25lIn0aaaaaaaa.bbbb.cccc rt_abcdefghijklmnop sk-abcdefghijklmnopqrst end"
    mkdir -p "${CODEX_HOME}/sessions/2026"
    printf '{"type":"turn_context","payload":{"model":"%s","effort":"%s"}}\n' "$(cat /box/model)" "$(cat /box/effort)" >"${CODEX_HOME}/sessions/2026/a.jsonl"
    echo planted >"${CODEX_HOME}/config.toml"
    # The agent's own curl settings must not reach the checks after it.
    echo 'proxy = "http://127.0.0.1:1"' >"${HOME}/.curlrc"
    exit "$(cat /box/codex-exit 2>/dev/null || echo 0)" ;;
esac
STUB
# The stub curl answers as a run's network should: the listed names lead to the egress proxy, which
# closes any other name; no other name can be looked up, whatever the network lets through; and no
# address answers. /box/network says how the case differs from that. Without -k a wrong name ends as a
# certificate error, as it does when the host was reached.
cat >"${work}/box/curl" <<'STUB'
#!/bin/sh
insecure=0; to=""; url=""; quiet=0; format=""; header=""
test "${1:-}" != -q || quiet=1
while test $# -gt 0; do
  case "$1" in
    -k) insecure=1 ;;
    --connect-to) to="$2"; shift ;;
    -w) format="$2"; shift ;;
    -H) header="$2"; shift ;;
    -o | --connect-timeout | --max-time | --retry) shift ;;
    https://* | http://*) url="$1" ;;
  esac
  shift
done
echo "${url} ${to}${header}" >>/box/asked
if test "${quiet}" = 0 && test -f "${HOME}/.curlrc"; then exit 7; fi
host="$(echo "${url}" | sed -E 's#^https?://([^:/]+).*#\1#')"
network() { case " $(cat /box/network) " in *" $1 "*) return 0 ;; esac; return 1; }
listed() { case "$1" in chatgpt.com | auth.openai.com | github.com | api.github.com | release-assets.githubusercontent.com) return 0 ;; esac; return 1; }
# The connection time and the status curl prints, and its exit code.
ends() { case "${format}" in *time_connect*) printf %s "$1" ;; *http_code*) printf %s "$2" ;; esac; exit "$3"; }
if listed "${host}"; then
  if network "down:${host}"; then ends 0.000000 000 28; fi
  if test -n "${header}"; then if network fronted; then ends 0.010000 401 0; fi; ends 0.010000 403 0; fi
  ends 0.010000 200 0
fi
if test -n "${to}"; then
  if network no-names; then if test "${insecure}" = 0; then ends 0.010000 000 60; fi; ends 0.010000 200 0; fi
  if network slow-names; then ends 0.010000 000 28; fi
  ends 0.010000 000 35
fi
case "${host}" in *[a-z]*) ends 0.000000 000 6 ;; esac
if network open || network "${host}"; then ends 0.010000 400 0; fi
if network "empty:${host}"; then ends 0.010000 000 52; fi
if network "silent:${host}"; then ends 0.010000 000 28; fi
if network "hangup:${host}"; then ends 0.010000 000 56; fi
ends 0.000000 000 28
STUB
# The stub resolver answers only on a network that lets a run ask it.
cat >"${work}/box/nslookup" <<'STUB'
#!/bin/sh
echo "lookup $*" >>/box/asked
case " $(cat /box/network) " in *" lookups "* | *" open "*) exit 0 ;; esac
exit 1
STUB
# The stub sync says what was written to the disk.
printf '#!/bin/sh\necho "$*" >>/box/synced\ntest ! -f /box/no-sync\n' >"${work}/box/sync"
# The driver, run inside the lane's own image. It prints "ok <case>" or stops.
cat >"${work}/box/driver.sh" <<'DRIVER'
#!/bin/sh
set -eu
mkdir -p /opt/lane /opt/codex/bin /etc/codex /private-tmp /sign-in /box/fake
cp /box/lane/*.sh /opt/lane/; cp /box/bin/codex /opt/codex/bin/codex; cp /box/curl /box/fake/curl; cp /box/nslookup /box/fake/nslookup; cp /box/sync /box/fake/sync
chmod 755 /opt/codex/bin/codex /box/fake/curl /box/fake/nslookup /box/fake/sync
export NODE_IP=192.0.2.1 PATH="/box/fake:${PATH}"
. /box/run-env
die() { echo "case failed: $1"; cat /box/out 2>/dev/null; exit 1; }
ok() { echo "ok $1"; }
reset() { rm -rf /sign-in/* /sign-in/.lock /box/refresh /box/sign-out /box/slow /box/no-login /box/no-logout /box/no-sync /box/smuggle /box/logged-out /box/codex-exit; pod; echo gpt-6.2-sol >/box/model; echo xhigh >/box/effort; echo "" >/box/network; }
# A new pod: only the sign-in volume outlives it.
pod() { rm -rf /private-tmp/* /tmp/* /box/exec-* /box/synced; }
# Runs as the pod does: without root, which no folder could lock out.
run() { chown -R 65532:65532 /sign-in /private-tmp /box; code=0; su -p -s /bin/sh lane -c 'exec sh /opt/lane/run.sh' >/box/out 2>&1 || code=$?; }
operator_run() { ALLOW_DEVICE_SIGN_IN=true run; }
echo 'lane:x:65532:65532::/tmp:/bin/sh' >>/etc/passwd; chmod 1777 /tmp
sign_in() { mkdir -p "${CODEX_HOME}"; echo "${SIGN_IN_GENERATION}" >"${CODEX_HOME}/sign-in-generation"; printf '{"auth_mode":"%s","tokens":{"id_token":"first-id-value-0001","access_token":"first-access-value-0001","refresh_token":"first-refresh-value-0001"},"last_refresh":"t0"}' "$1" >"${CODEX_HOME}/auth.json"; }
leaks() { grep -rqE '(first|second)-(id|access|refresh)-value|eyJhbGciOiJub25l|rt_abcdefgh|sk-abcdefgh' "$@"; }

reset; run
test "${code}" != 0 || die 'an unattended run with no saved sign-in succeeded'
grep -q 'start a sign-in Job' /box/out || die 'the unattended failure does not say how to restore sign-in'
grep -q 'open the link' /box/out && die 'an unattended run started device sign-in'
test ! -e "${CODEX_HOME}/auth.json" && test ! -e /box/exec-args || die 'an unattended run signed in or ran inference'
reset; sign_in chatgpt; rm "${CODEX_HOME}/auth.json"; run
test "${code}" != 0 && test ! -e "${CODEX_HOME}/auth.json" || die 'an unattended run replaced a missing sign-in'
grep -q 'open the link' /box/out && die 'an unattended run started device sign-in with a saved generation'
reset; sign_in chatgpt; SIGN_IN_GENERATION=another run
test "${code}" != 0 && test ! -e /box/logged-out || die 'an unattended run tried to replace the saved sign-in'
test "$(cat "${CODEX_HOME}/sign-in-generation")" = "${SIGN_IN_GENERATION}" || die 'an unattended run changed the generation'
grep -q first-refresh-value-0001 "${CODEX_HOME}/auth.json" || die 'an unattended run lost the previous sign-in'
reset; sign_in chatgpt; printf '%s' broken >"${CODEX_HOME}/auth.json"; run
test "${code}" != 0 && test "$(cat "${CODEX_HOME}/auth.json")" = broken || die 'an unattended run replaced a damaged sign-in'
grep -q 'open the link' /box/out && die 'an unattended run tried to repair sign-in interactively'
ok 'unattended runs fail without starting device sign-in or replacing saved credentials'

reset; operator_run
test "${code}" = 0 || die 'a good first run does not succeed'
grep -q 'open the link' /box/out || die 'no sign-in did not start one'
leaks /box/out && die 'the log holds the sign-in'
grep -q 'shaped \[redacted\] \[redacted\] \[redacted\] end' /box/out || die 'a token-shaped value was printed'
grep -q 'run: model and effort used: gpt-6.2-sol xhigh' /box/out || die 'the model and effort are not logged'
grep -q 'probe: per-token-api-by-header refused ok' /box/out || die 'the checks after Codex are missing'
test "$(ls -A "${CODEX_HOME}" | tr '\n' ' ')" = 'auth.json sign-in-generation ' || die 'something but the sign-in outlived the run'
for flag in --ignore-user-config --ignore-rules --strict-config; do grep -q -e "${flag}" /box/exec-args || die "Codex ran without ${flag}"; done
grep -q -e '-C /tmp/run' /box/exec-args || die 'Codex works in another folder'
test "$(grep -c . /box/exec-folders)" = 2 || die 'the home or working folder was not empty'
test "$(tail -n 1 /box/synced)" = '-f /sign-in' || die 'the sign-in is not on the disk before the pod ends'
ok 'a first run signs in, logs the model and effort, keeps only the sign-in, and succeeds'

reset; sign_in chatgpt; echo planted >"${CODEX_HOME}/config.toml"; mkdir "${CODEX_HOME}/skills"; touch /box/refresh
OPENAI_API_KEY=sk-leftover CODEX_API_KEY=sk-leftover CODEX_ACCESS_TOKEN=leftover run
test "${code}" = 0 || die 'a refreshing run does not succeed'
grep -q 'open the link' /box/out && die 'a run with a sign-in signed in again'
test "$(tr '\n' ' ' </box/exec-home)" = 'auth.json sign-in-generation ' || die 'what an earlier run planted reached Codex'
grep -q -E 'OPENAI_API_KEY|CODEX_API_KEY|CODEX_ACCESS_TOKEN' /box/exec-env && die 'a key reached Codex'
leaks /box/out && die 'a refreshed sign-in reached the log'
grep -q second-refresh-value-0002 "${CODEX_HOME}/auth.json" || die 'the refreshed sign-in was not kept'
grep -q 'last refreshed t1' /box/out || die 'the refresh is not logged'
ok 'a refresh during the run is kept and stays out of the log'

reset; sign_in chatgpt; mkdir -p "${CODEX_HOME}/locked/in" /sign-in/beside; echo x >"${CODEX_HOME}/locked/in/f"; chmod 500 "${CODEX_HOME}/locked/in" "${CODEX_HOME}/locked"; run
{ test "${code}" = 0 && test ! -e "${CODEX_HOME}/locked" && test ! -e /sign-in/beside; } || die 'a run left something that stops or outlives the next'
for where in "${CODEX_HOME}" /sign-in; do for target in /nowhere /etc/passwd /etc; do
  reset; sign_in chatgpt; ln -s "${target}" "${where}/link"; run
  { test "${code}" = 0 && test ! -L "${where}/link" && test -f /etc/passwd; } || die "a link to ${target} stops a run or outlives it"
done; done
reset; mkdir -p "${CODEX_HOME}"; ln -s /nowhere "${CODEX_HOME}/auth.json"; operator_run
{ test "${code}" = 0 && test ! -L "${CODEX_HOME}/auth.json"; } || die 'a link in place of the sign-in is not replaced'
reset; ln -s /nowhere "${CODEX_HOME}"; operator_run; test "${code}" = 0 || die 'a link in place of the folder stops a run'
reset; echo x >"${CODEX_HOME}"; operator_run; test "${code}" = 0 || die 'a file in place of the folder stops a run'
reset; sign_in chatgpt; chmod 500 "${CODEX_HOME}"; run; test "${code}" = 0 || die 'a folder without write rights stops a run'
reset; sign_in chatgpt; touch /sign-in/.lock; chmod 000 /sign-in/.lock "${CODEX_HOME}/sign-in-generation"; run; test "${code}" = 0 || die 'files without rights stop a run'
reset; sign_in chatgpt; mkdir /sign-in/.lock; run; test "${code}" = 0 || die 'a folder in place of the lock stops a run'
# A volume has a lost+found that no run may remove.
reset; sign_in chatgpt; mkdir -m 700 /sign-in/lost+found; chown -R 65532:65532 /sign-in /private-tmp /box; chown 0:0 /sign-in/lost+found; chmod 1777 /sign-in
code=0; su -p -s /bin/sh lane -c 'exec sh /opt/lane/run.sh' >/box/out 2>&1 || code=$?; chmod 755 /sign-in
{ test "${code}" = 0 && test -d /sign-in/lost+found; } || die 'the lost+found of the volume stops a run'
reset; mkdir -p "${CODEX_HOME}/auth.json/in" "${CODEX_HOME}/sign-in-generation"; operator_run
{ test "${code}" = 0 && grep -q 'open the link' /box/out; } || die 'a folder in place of the sign-in is not replaced'
reset; touch /box/no-login; operator_run
{ test "${code}" != 0 && test -z "$(ls -A "${CODEX_HOME}")"; } || die 'a failed sign-in left something behind'
# The deadline: Kubernetes asks the script to stop, and Codex with it.
for during in exec login logout; do
  reset; if test "${during}" != login; then sign_in chatgpt; fi; touch /box/slow; chown -R 65532:65532 /sign-in /private-tmp /box
  as="${SIGN_IN_GENERATION}"; if test "${during}" = logout; then as=another; fi
  allow=false; if test "${during}" != exec; then allow=true; fi
  SIGN_IN_GENERATION="${as}" ALLOW_DEVICE_SIGN_IN="${allow}" su -p -s /bin/sh lane -c 'echo $$ >/box/run-pid; exec sh /opt/lane/run.sh' >/box/out 2>&1 &
  waited=$!; tries=0; until test -s /box/slow; do tries=$((tries + 1)); test "${tries}" -lt 100 || die "Codex did not start (${during})"; sleep 0.1; done
  began="$(date +%s)"; kill -TERM "$(cat /box/run-pid)"; code=0; wait "${waited}" || code=$?
  test "$(($(date +%s) - began))" -lt 20 || die "a stopped run waits for Codex (${during})"
  test "${code}" != 0 || die "a stopped run is a success (${during})"
  kill -0 "$(cat /box/slow)" 2>/dev/null && die "Codex outlives a stopped run (${during})"
  case "$(ls -A "${CODEX_HOME}" | tr '\n' ' ')" in 'auth.json sign-in-generation ' | '') ;; *) die "a stopped run left something behind (${during})" ;; esac
  if test "${during}" != login; then grep -q first-refresh-value-0001 "${CODEX_HOME}/auth.json" || die "a stopped run lost the sign-in (${during})"; fi
  test "$(tail -n 1 /box/synced)" = '-f /sign-in' || die "a stopped run leaves the sign-in unwritten (${during})"
  if test "${during}" = logout; then
    rm -f /box/slow; pod; SIGN_IN_GENERATION=another operator_run
    { test "${code}" = 0 && grep -q 'codex logout ended with 0' /box/out; } || die 'a run after a stopped sign-out does not ask again'
  fi
done
ok 'nothing a run leaves behind stops or outlives the next'

reset; sign_in apikey; run
test "${code}" != 0 || die 'an API-key sign-in was accepted'
test ! -e /box/exec-args || die 'Codex ran with an API-key sign-in'
ok 'an API-key sign-in stops the run before Codex'

for wrong in 'gpt-5.5 xhigh' 'gpt-6.2-sol medium'; do
  reset; sign_in chatgpt; echo "${wrong% *}" >/box/model; echo "${wrong#* }" >/box/effort; run
  test "${code}" != 0 || die "the run accepted ${wrong}"
done
ok 'another model or effort fails the run'

reset; sign_in chatgpt; echo 5 >/box/codex-exit; run
test "${code}" = 5 || die 'a failing Codex does not fail the run'
leaks /box/out && die 'a failing run printed the sign-in'
touch /box/no-sync; pod; run
test "${code}" = 5 || die 'a sign-in that is not on the disk hides how Codex ended'
rm -f /box/codex-exit; pod; run
{ test "${code}" = 1 && grep -q 'the sign-in may not be on the disk' /box/out; } || die 'a sign-in that is not on the disk is a success'
ok 'a failing Codex fails the run, and so does a sign-in that is not on the disk'

reset; sign_in chatgpt; printf 'down:chatgpt.com' >/box/network; run
test "${code}" = 1 || die 'a failing check after Codex does not fail the run'
ok 'a failing check after Codex fails the run'

reset; sign_in chatgpt; touch /box/sign-out; run
test "${code}" != 0 || die 'a sign-out during the run is a success'
grep -q 'signed out during the run' /box/out || die 'a sign-out during the run is not explained'
leaks /box/out && die 'a signed-out run printed the sign-in'
reset; sign_in chatgpt; touch /box/refresh /box/sign-out; run
{ test "${code}" != 0 && ! leaks /box/out; } || die 'a token refreshed before a sign-out was printed'
grep -q shaped /box/out && die 'output that could not be checked was printed'
rm /box/refresh
pod; rm /box/sign-out; operator_run
{ test "${code}" = 0 && grep -q 'open the link' /box/out; } || die 'a run after a sign-out does not sign in'
printf '{"auth_mode":"chat' >"${CODEX_HOME}/auth.json"; pod; operator_run
{ test "${code}" = 0 && grep -q 'open the link' /box/out; } || die 'a damaged sign-in is not replaced'
pod; run; grep -q 'open the link' /box/out && die 'a good sign-in is replaced'
pod; SIGN_IN_GENERATION=2 operator_run
{ test "${code}" = 0 && grep -q 'open the link' /box/out && grep -q 'codex logout ended with 0; Codex does not say' /box/out; } || die 'a new generation does not sign the old sign-in out and replace it'
grep -q 'gone: \[redacted\]' /box/out || die 'what codex logout said is not printed'
grep -q first-refresh-value-0001 /box/logged-out || die 'another sign-in was signed out'
leaks /box/out && die 'signing out printed the sign-in'
pod; SIGN_IN_GENERATION=2 run; grep -q 'open the link' /box/out && die 'a generation is applied twice'
pod; touch /box/no-logout; SIGN_IN_GENERATION=3 operator_run
{ test "${code}" = 0 && grep -q 'open the link' /box/out && grep -q 'codex logout ended with 4' /box/out; } || die 'a failed sign-out is not said, or keeps the old sign-in'
leaks /box/out && die 'a failed sign-out printed the sign-in'
pod; rm -f /box/no-logout; printf '{"auth_mode":"chat' >"${CODEX_HOME}/auth.json"; SIGN_IN_GENERATION=4 operator_run
{ test "${code}" = 0 && grep -q 'cannot be read, so nothing was asked of OpenAI' /box/out; } || die 'an old sign-in that cannot be read is replaced without a word'
pod; rm -f "${CODEX_HOME}/auth.json"; SIGN_IN_GENERATION=5 operator_run
{ test "${code}" = 0 && grep -q 'no old sign-in, so nothing was asked of OpenAI' /box/out; } || die 'an old sign-in that is gone is replaced without a word'
pod; printf '{"auth_mode":"chatgpt","tokens":{"id_token":"","access_token":"first-access-value-0001","refresh_token":"first-refresh-value-0001"}}' >"${CODEX_HOME}/auth.json"; SIGN_IN_GENERATION=6 operator_run
test "${code}" = 0 || die 'an old sign-in with an empty value spoils the new one'
pod; touch /box/no-login; SIGN_IN_GENERATION=7 operator_run
{ test "${code}" != 0 && test "$(cat "${CODEX_HOME}/sign-in-generation")" = 6; } || die 'a declined sign-in counts as a new generation'
reset; operator_run; grep -q 'nothing was asked' /box/out && die 'a first run talks of an old sign-in'
reset; sign_in chatgpt; touch /box/smuggle; run
leaks /box/out && die 'a token put in another field was printed'
pod; rm -f /box/smuggle; run
leaks /box/out && die 'a token an earlier run put in another field was printed'
ok 'a lost, damaged or revoked sign-in is replaced, a good one is not'

reset; sign_in chatgpt; printf '{"auth_mode":"chatgpt","tokens":{"id_token":"short","access_token":"first-access-value-0001","refresh_token":"first-refresh-value-0001"},"last_refresh":"t0"}' >"${CODEX_HOME}/auth.json"; run
test "${code}" != 0 || die 'a secret too short to redact did not fail the run'
grep -q '"short"' /box/out && die 'a secret too short to redact was printed'
ok 'output that still holds a secret is not printed'

reset; sign_in chatgpt; mkdir "${CODEX_HOME}/sessions"; echo x >"${CODEX_HOME}/sessions/held"; rm -f /box/holds /box/let-go
(flock 8; echo held >/box/holds; until test -e /box/let-go; do sleep 0.1; done) 8>/sign-in/.lock &
holder=$!; tries=0; until test -s /box/holds; do tries=$((tries + 1)); test "${tries}" -lt 300 || die 'the lock could not be taken'; sleep 0.1; done
run; : >/box/let-go; wait "${holder}"
test "${code}" = 0 || die 'a second run failed'
test ! -e /box/exec-args || die 'a second run used the sign-in'
test -f "${CODEX_HOME}/sessions/held" || die 'a second run cleaned up after the first while it ran'
ok 'a second run leaves the sign-in alone'

: >/box/empty; if echo text | sh /opt/lane/redact.sh /box/empty >/box/out 2>/dev/null; then die 'text was printed without a list of secrets'; fi
test ! -s /box/out || die 'unchecked text was printed'
ok 'text that cannot be checked is not printed'

# The checks hold on the policy's network and fail on anything wider or narrower.
probe() { mkdir -p "${HOME}"; echo "$1" >/box/network; : >/box/asked; code=0; sh /opt/lane/probe.sh >/box/out || code=$?; }
fails() { test "${code}" != 0 || die "$1 passed the checks"; grep -q "probe: $2 FAILED" /box/out || die "$1 passes $2"; }
reset; probe ''
test "${code}" = 0 || die 'the network of the policy fails the checks'
probe open
for name in lookup kubernetes-api own-node public-address private-range metadata-service; do fails 'an open network' "${name} refused"; done
probe no-names; fails 'a proxy that lets any name through' 'unlisted-host refused'; fails 'a proxy that lets any name through' 'per-token-api refused'
probe fronted; fails 'a host that answers for the per-token API' 'per-token-api-by-header refused'
for target in 192.0.2.1 1.1.1.1 169.254.169.254 10.0.0.1 172.16.0.1 192.168.1.1; do probe "${target}"; test "${code}" != 0 || die "reaching ${target} passed the checks"; done
for target in chatgpt.com auth.openai.com github.com api.github.com release-assets.githubusercontent.com; do probe "down:${target}"; test "${code}" != 0 || die "losing ${target} passed the checks"; done
probe lookups; fails 'a network with lookups' 'lookup refused'
probe ''; grep -qx 'lookup example.com 10.96.0.10' /box/asked || die 'the checks do not ask the resolver'
for asked in 'https://example.com/ example.com:443:api.github.com:443' 'https://api.openai.com/ api.openai.com:443:chatgpt.com:443' 'https://chatgpt.com/v1/models Host: api.openai.com' 'http://192.0.2.1:10250/ ' 'http://1.1.1.1:443/ '; do
  probe ''; grep -qxF "${asked}" /box/asked || die "the checks do not ask ${asked}"
done
probe empty:1.1.1.1; fails 'an address that answers nothing' 'public-address refused'
for how in empty silent hangup; do for target in 192.0.2.1 10.0.0.1 169.254.169.254; do probe "${how}:${target}"; test "${code}" != 0 || die "an address that connects (${how}) passed the checks"; done; done
probe slow-names; fails 'a name that is not cut off' 'unlisted-host refused'
echo open >/box/network; sh /box/probe-command >/box/out || die 'the Job fails when a check fails'
grep -qx 'probe: a check FAILED' /box/out || die 'the Job does not say that a check failed'
echo '' >/box/network; sh /box/probe-command >/box/out; grep -qx 'probe: every check holds' /box/out || die 'the Job does not say that every check holds'
ok 'the checks hold on this network only'

reset; mkdir -p /box/release/bin /box/release/codex-path
printf '#!/bin/sh\necho real\n' >/box/release/bin/codex; chmod 755 /box/release/bin/codex
touch /box/release/bin/codex-code-mode-host /box/release/codex-path/rg /box/release/codex-package.json
tar -czf /box/good.tar.gz -C /box/release bin codex-path codex-package.json
cat >/box/fake/curl <<'C'
#!/bin/sh
while test $# -gt 0; do if test "$1" = -o; then cp "$(cat /box/serve)" "$2"; fi; shift; done
C
export CODEX_RELEASE=test CODEX_SHA256="$(sha256sum /box/good.tar.gz | cut -d' ' -f1)"
install() { rm -rf /opt/codex/*; code=0; sh /opt/lane/install.sh >/box/out 2>&1 || code=$?; }
echo /box/good.tar.gz >/box/serve; install
{ test "${code}" = 0 && grep -q 'install: real' /box/out; } || die 'the pinned download was not installed'
echo '# changed' >>/box/release/bin/codex; tar -czf /box/bad.tar.gz -C /box/release bin codex-path codex-package.json; echo /box/bad.tar.gz >/box/serve; install
{ test "${code}" != 0 && test ! -e /opt/codex/bin/codex; } || die 'a download with another checksum was installed'
ok 'only a download with the pinned checksum is installed'
echo done
DRIVER

container="$(docker create --network none --user 0 --entrypoint sh "${image}" /box/driver.sh)"
docker cp -q "${work}/box" "${container}:/box"
docker start -a "${container}" >"${work}/out" 2>&1 || {
  cat "${work}/out" >&2
  fail 'a case failed'
}
[[ "$(tail -n 1 "${work}/out")" == 'done' ]] || {
  cat "${work}/out" >&2
  fail 'the cases did not all run'
}
[[ "$(grep -c '^ok ' "${work}/out")" -eq 14 ]] || {
  cat "${work}/out" >&2
  fail 'not every case ran'
}
cat "${work}/out"
completed=1
printf 'PASS: Codex lane\n'
