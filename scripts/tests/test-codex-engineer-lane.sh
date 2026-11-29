#!/usr/bin/env bash
# Prove the Codex lane's limits (k8s/providers/hetzner/apps/codex-engineer, devantler-tech/monorepo#4941).
#
# 1. Its rendered manifests: suspended, one run at a time, no API key or other Secret, and a network
#    policy that names the same hosts for addresses, TLS names and lookups, without the per-token API.
# 2. Its real scripts, in the image it runs, against a stub Codex: no sign-in value reaches the log or
#    the kept transcript, also after a refresh during the run; nothing an earlier run planted steers the
#    next; an API-key sign-in, a wrong model or effort, and a second run stop; and only a Codex download
#    with the pinned checksum is installed.
set -euo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
lane="${root}/k8s/providers/hetzner/apps/codex-engineer"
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
holds 'a container is not hardened' 'all((.initContainers + .containers)[]; .securityContext.readOnlyRootFilesystem and .securityContext.capabilities.drop == ["ALL"] and .securityContext.allowPrivilegeEscalation == false)' <<<"${pod}"
holds 'the run can write to the program, the scripts or the settings' '[.containers[].volumeMounts[] | select(.mountPath == "/opt/codex" or .mountPath == "/opt/lane" or .mountPath == "/etc/codex") | .readOnly] == [true, true, true]' <<<"${pod}"
holds 'the install step can read the sign-in' 'all(.initContainers[].volumeMounts[]; .name != "sign-in")' <<<"${pod}"
image="$(jq -r '[(.initContainers + .containers)[].image] | unique | join(" ")' <<<"${pod}")"
[[ "${image}" =~ ^[^\ ]+@sha256:[0-9a-f]{64}$ ]] || fail "the containers do not share one image pinned by digest: ${image}"
object PersistentVolumeClaim sign-in | holds 'the sign-in is in the backups' '.metadata.labels["velero.io/exclude-from-backup"] == "true"'

# The claims bind when a pod first uses them, and the apps layer waits for them, so a suspended lane
# needs the Job that uses both. It must succeed whatever the checks say, or it would hold up deploys.
probe="$(object Job codex-engineer-probe)"
[[ -n "${probe}" ]] || fail 'the Job that binds the claims is missing'
holds 'the Job does not use both claims' '[.spec.template.spec.volumes[].persistentVolumeClaim.claimName // empty] | sort == ["sign-in", "work"]' <<<"${probe}"
holds 'the Job may end as Failed' '.spec.backoffLimit == 2147483647 and (.spec | has("activeDeadlineSeconds") | not)' <<<"${probe}"
holds 'the Job gets a Kubernetes token or runs another image' ".spec.template.spec | .automountServiceAccountToken == false and ([.containers[].image] == [\"${image}\"]) and (has(\"initContainers\") | not)" <<<"${probe}"
probe_command="$(jq -r '.spec.template.spec.containers[0].command | if .[0:2] == ["sh", "-c"] then .[2] else "" end' <<<"${probe}")"

policy="$(object CiliumNetworkPolicy codex-engineer)"
holds 'the policy does not select every pod of the namespace' '.spec.endpointSelector == {} and (.spec | keys == ["egress", "endpointSelector"])' <<<"${policy}"
holds 'the policy has another way out than the named hosts and their lookups' '.spec.egress | length == 2 and (.[0] | keys == ["toFQDNs", "toPorts"]) and (.[1].toEndpoints == [{"matchLabels": {"k8s-app": "kube-dns", "k8s:io.kubernetes.pod.namespace": "kube-system"}}])' <<<"${policy}"
hosts='["api.github.com","auth.openai.com","chatgpt.com","github.com","release-assets.githubusercontent.com"]'
holds 'the hosts, the TLS names and the lookups are not one list' ".spec.egress as [\$out, \$dns] | ([\$out.toFQDNs[].matchName] | sort) == ${hosts} and (\$out.toPorts | length == 1) and (\$out.toPorts[0].serverNames | sort) == ${hosts} and (\$out.toPorts[0].ports == [{\"port\": \"443\", \"protocol\": \"TCP\"}]) and (\$dns.toPorts | length == 1) and ([\$dns.toPorts[0].rules.dns[].matchName] | sort) == ${hosts}" <<<"${policy}"
# The generated policy that allows every lookup must not select this namespace; the default deny must.
default_deny="${root}/k8s/bases/infrastructure/cluster-policies/best-practices/add-default-deny.yaml"
[[ "$(yq '[.spec.rules[] | select(.name == "generate-allow-dns").exclude.any[].resources.names[] | select(. == "codex-engineer")] | length' "${default_deny}")" == 1 ]] ||
  fail 'allow-dns is generated in the lane namespace'
[[ "$(yq '[.spec.rules[] | select(.name == "generate-default-deny").exclude.any[].resources.names[] | select(. == "codex-engineer")] | length' "${default_deny}")" == 0 ]] ||
  fail 'the default deny is not generated in the lane namespace'

mkdir -p "${work}/box/lane" "${work}/box/bin" "${work}/box/etc"
for key in install.sh redact.sh probe.sh run.sh config.toml; do
  object ConfigMap codex-engineer | jq -er --arg key "${key}" '.data[$key]' >"${work}/box/lane/${key}" || fail "the ConfigMap has no ${key}"
done
for setting in 'forced_login_method = "chatgpt"' 'model = "gpt-6.2-sol"' 'model_reasoning_effort = "xhigh"' 'apps = false' 'plugins = false' 'web_search = "disabled"'; do
  grep -qxF "${setting}" "${work}/box/lane/config.toml" || fail "the settings do not say: ${setting}"
done
for url in https://api.openai.com/ https://1.1.1.1/ https://example.com/; do
  # shellcheck disable=SC2016
  grep -qE "^denied [a-z-]+ .*${url//./\\.}" "${work}/box/lane/probe.sh" || fail "the probe does not expect ${url} to be refused"
done

printf '%s\n' "${probe_command}" >"${work}/box/probe-command"

# The stub Codex. It prints every secret it holds, as a run that leaks by accident would.
cat >"${work}/box/bin/codex" <<'STUB'
#!/bin/sh
set -eu
say() { printf '{"auth_mode":"%s","tokens":{"id_token":"%s","access_token":"%s","refresh_token":"%s"},"last_refresh":"%s"}' "$@" >"${CODEX_HOME}/auth.json"; }
case "$1 ${2:-}" in
  "login --device-auth") echo "open the link"; say chatgpt first-id-value-0001 first-access-value-0001 first-refresh-value-0001 t0 ;;
  "login status") echo "Logged in using ChatGPT" ;;
  exec*)
    echo "$*" >/box/exec-args; cat >/dev/null; env >/box/exec-env
    ls -A "${CODEX_HOME}" >/box/exec-home
    cat "${CODEX_HOME}/auth.json"; echo
    if test -f /box/refresh; then say chatgpt second-id-value-0002 second-access-value-0002 second-refresh-value-0002 t1; cat "${CODEX_HOME}/auth.json"; echo; fi
    echo "shaped eyJhbGciOiJub25lIn0aaaaaaaa.bbbb.cccc rt_abcdefghijklmnop sk-abcdefghijklmnopqrst end"
    mkdir -p "${CODEX_HOME}/sessions/2026"
    { printf '{"type":"turn_context","payload":{"model":"%s","effort":"%s"}}\n' "$(cat /box/model)" "$(cat /box/effort)"
      jq -c '{type: "message", payload: .}' "${CODEX_HOME}/auth.json"
      echo '{"type":"message","payload":"first-access-value-0001"}'; } >"${CODEX_HOME}/sessions/2026/a.jsonl"
    echo planted >"${CODEX_HOME}/config.toml" ;;
esac
STUB
# The driver, run inside the lane's own image. It prints "ok <case>" or stops.
cat >"${work}/box/driver.sh" <<'DRIVER'
#!/bin/sh
set -eu
mkdir -p /opt/lane /opt/codex/bin /etc/codex /private-tmp /sign-in /work
cp /box/lane/*.sh /opt/lane/; cp /box/bin/codex /opt/codex/bin/codex; chmod 755 /opt/codex/bin/codex
export CODEX_HOME=/sign-in/codex HOME=/work/home NODE_IP=127.0.0.1
die() { echo "case failed: $1"; cat /box/out 2>/dev/null; exit 1; }
ok() { echo "ok $1"; }
reset() { rm -rf /sign-in/* /sign-in/.lock /private-tmp/* /work/* /box/refresh /box/exec-*; echo gpt-6.2-sol >/box/model; echo xhigh >/box/effort; }
run() { rm -f /private-tmp/*; code=0; sh /opt/lane/run.sh >/box/out 2>&1 || code=$?; }
sign_in() { mkdir -p "${CODEX_HOME}"; printf '{"auth_mode":"%s","tokens":{"id_token":"first-id-value-0001","access_token":"first-access-value-0001","refresh_token":"first-refresh-value-0001"},"last_refresh":"t0"}' "$1" >"${CODEX_HOME}/auth.json"; }
leaks() { grep -rqE '(first|second)-(id|access|refresh)-value|eyJhbGciOiJub25l|rt_abcdefgh|sk-abcdefgh' "$@"; }
# The probe has no network here, so it always fails; its own result is not what these cases check.
probe_only_failure() { test "${code}" = 1 && grep -q 'probe: model reachable FAILED' /box/out; }
sed -i 's/--connect-timeout 8 --max-time 15/--connect-timeout 1 --max-time 1/; s/--connect-timeout 3/--connect-timeout 1/' /opt/lane/probe.sh

reset; run
grep -q 'open the link' /box/out || die 'no sign-in did not start one'
probe_only_failure || die 'a first run'
leaks /box/out && die 'the log holds the sign-in'
leaks /work/runs && die 'the transcript holds the sign-in'
test "$(ls /work/runs | wc -l)" = 1 || die 'no transcript was kept'
grep -q 'shaped \[redacted\] \[redacted\] \[redacted\] end' /box/out || die 'a token-shaped value was printed'
grep -q 'run: model and effort used: gpt-6.2-sol xhigh' /box/out || die 'the model and effort are not logged'
test "$(ls -A "${CODEX_HOME}")" = auth.json || die 'something but the sign-in outlived the run'
for flag in --ignore-user-config --ignore-rules --strict-config; do grep -q -e "${flag}" /box/exec-args || die "Codex ran without ${flag}"; done
ok 'a first run signs in, logs the model and effort, and keeps only the sign-in'

reset; sign_in chatgpt; echo planted >"${CODEX_HOME}/config.toml"; mkdir "${CODEX_HOME}/skills"; touch /box/refresh
OPENAI_API_KEY=sk-leftover CODEX_API_KEY=sk-leftover CODEX_ACCESS_TOKEN=leftover run
probe_only_failure || die 'a refreshing run'
grep -q 'open the link' /box/out && die 'a run with a sign-in signed in again'
test "$(cat /box/exec-home)" = auth.json || die 'what an earlier run planted reached Codex'
grep -q -E 'OPENAI_API_KEY|CODEX_API_KEY|CODEX_ACCESS_TOKEN' /box/exec-env && die 'a key reached Codex'
leaks /box/out && die 'a refreshed sign-in reached the log'
leaks /work/runs && die 'a refreshed sign-in reached the transcript'
grep -q second-refresh-value-0002 "${CODEX_HOME}/auth.json" || die 'the refreshed sign-in was not kept'
grep -q 'last refreshed t1' /box/out || die 'the refresh is not logged'
ok 'a refresh during the run is kept and stays out of the log and the transcript'

reset; sign_in apikey; run
test "${code}" != 0 || die 'an API-key sign-in was accepted'
test ! -e /box/exec-args || die 'Codex ran with an API-key sign-in'
ok 'an API-key sign-in stops the run before Codex'

for wrong in 'gpt-5.5 xhigh' 'gpt-6.2-sol medium'; do
  reset; sign_in chatgpt; echo "${wrong% *}" >/box/model; echo "${wrong#* }" >/box/effort; run
  grep -q 'run: not the approved model and effort' /box/out || die "the run accepted ${wrong}"
done
ok 'another model or effort fails the run'

reset; sign_in chatgpt; (flock 8; sleep 5) 8>/sign-in/.lock & sleep 1; run; wait
test "${code}" = 0 || die 'a second run failed'
test ! -e /box/exec-args || die 'a second run used the sign-in'
ok 'a second run leaves the sign-in alone'

: >/box/empty; if echo text | sh /opt/lane/redact.sh /box/empty >/box/out 2>/dev/null; then die 'text was printed without a list of secrets'; fi
test ! -s /box/out || die 'unchecked text was printed'
ok 'text that cannot be checked is not printed'

# The probe must fail when something it expects to be refused answers.
cat >/box/curl <<'C'
#!/bin/sh
exit 0
C
chmod 755 /box/curl; mkdir -p /box/fake; mv /box/curl /box/fake/curl
if PATH="/box/fake:${PATH}" sh /opt/lane/probe.sh >/box/out; then die 'an open network passed the probe'; fi
for name in kubernetes-api own-node public-address unlisted-host per-token-api borrowed-address private-range metadata-service; do
  grep -q "probe: ${name} refused FAILED" /box/out || die "an open network passes ${name}"
done
PATH="/box/fake:${PATH}" sh /box/probe-command >/box/out || die 'the Job fails when a check fails'
grep -qx 'probe: a check FAILED' /box/out || die 'the Job does not say that a check failed'
ok 'the probe fails on an open network'

reset; mkdir -p /box/release/bin /box/release/codex-path
printf '#!/bin/sh\necho real\n' >/box/release/bin/codex; chmod 755 /box/release/bin/codex
touch /box/release/bin/codex-code-mode-host /box/release/codex-path/rg /box/release/codex-package.json
tar -czf /box/good.tar.gz -C /box/release bin codex-path codex-package.json
cat >/box/fake/curl <<'C'
#!/bin/sh
while test $# -gt 0; do if test "$1" = -o; then cp "$(cat /box/serve)" "$2"; echo x >>/box/downloads; fi; shift; done
C
export CODEX_RELEASE=test CODEX_SHA256="$(sha256sum /box/good.tar.gz | cut -d' ' -f1)"
install() { rm -rf /opt/codex/*; code=0; PATH="/box/fake:${PATH}" sh /opt/lane/install.sh >/box/out 2>&1 || code=$?; }
: >/box/downloads; echo /box/good.tar.gz >/box/serve; install
{ test "${code}" = 0 && grep -q 'install: real' /box/out; } || die 'the pinned download was not installed'
install; test "$(wc -l </box/downloads)" = 1 || die 'a good cached download was fetched again'
echo tampered >>/work/cache/test.tar.gz; install
{ test "${code}" = 0 && test "$(wc -l </box/downloads)" = 2; } || die 'a tampered cached download was used'
echo '# changed' >>/box/release/bin/codex; tar -czf /box/bad.tar.gz -C /box/release bin codex-path codex-package.json; echo /box/bad.tar.gz >/box/serve; rm -f /work/cache/*; install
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
[[ "$(grep -c '^ok ' "${work}/out")" -eq 8 ]] || {
  cat "${work}/out" >&2
  fail 'not every case ran'
}
cat "${work}/out"
completed=1
printf 'PASS: Codex lane\n'
