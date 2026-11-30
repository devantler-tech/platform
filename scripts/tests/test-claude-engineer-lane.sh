#!/usr/bin/env bash
# Prove the Claude lane's limits (k8s/providers/hetzner/apps/claude-engineer, devantler-tech/monorepo#4940).
#
# 1. Its rendered manifests: the subscription wrapper is switched on, the effort is set, nothing the
#    sandbox may reach bills per token or serves another lane, and it has no schedule.
# 2. The sign-in store, in its own image: it hands out nothing but the sign-in, takes no change, and is
#    up before the sign-in exists, when it answers that there is none.
set -euo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
lane="${root}/k8s/providers/hetzner/apps/claude-engineer"
work="$(mktemp -d)"
container=""
completed=0
# Remove everything on exit, and fail any exit that did not reach the final PASS.
cleanup() {
  if [[ -n "${container}" ]]; then docker rm -f "${container}" >/dev/null 2>&1 || true; fi
  rm -rf "${work}"
  if [[ "${completed}" != 1 ]]; then
    printf 'FAIL: Claude lane: aborted before completion\n' >&2
    exit 1
  fi
}
trap cleanup EXIT
# Print one failure reason and stop.
fail() {
  printf 'FAIL: Claude lane: %s\n' "$1" >&2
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
store=http://claude-sign-in.kagent-credentials.svc.cluster.local:8080
switch=https://api.github.com/repos/devantler-tech/monorepo/issues/5270

object Harness claude-subscription | holds 'the harness is another runtime' '(.spec | keys == ["claude", "env", "substrate", "workload"]) and .spec.claude == {}'
object Harness claude-subscription | holds 'the harness does not run the wrapper signed in, at the set effort' \
  "(.spec.env | map({(.name): .value}) | add) == {\"LANE_SIGN_IN_URL\": \"${store}/token\", \"LANE_SWITCH_URL\": \"${switch}\", \"CLAUDE_CODE_EFFORT_LEVEL\": \"xhigh\", \"CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC\": \"1\"} and .spec.substrate.workerPoolRef.name == \"claude-engineer\" and (.spec.workload.image | test(\"^ghcr.io/devantler-tech/platform-kagent-claude-harness@sha256:[0-9a-f]{64}\$\")) and (.spec.workload | keys == [\"image\"])"
object ModelConfig claude-subscription | holds 'the model is not the approved one on its own address, with a key that is none' \
  '.spec == {"provider": "Anthropic", "model": "claude-opus-5-5", "apiKeySecret": "model-placeholder", "apiKeySecretKey": "api-key"}'
placeholder="$(yq -o=json -I=0 '.spec' "${root}/k8s/providers/hetzner/apps/agentic-engineer/external-secret-model-placeholder.yaml")"
holds 'the key kagent requires is not a random one' '.dataFrom[0].sourceRef.generatorRef.kind == "Password" and (has("data") | not) and (has("secretStoreRef") | not)' <<<"${placeholder}"
object AgentTemplate claude-engineer | holds 'the agent asks another model or has tools' '(.spec | keys == ["modelConfig", "systemPrompt"]) and .spec.modelConfig.name == "claude-subscription"'
object Agent claude-engineer | holds 'the agent names other egress policies or another harness' \
  '(.spec.egressPolicyRefs == [{"name": "claude-sign-in"}, {"name": "claude-engineer-github"}]) and .spec.harnessRef.name == "claude-subscription"'
origins="$(yq -o=json -I=0 '[select(.kind == "EgressPolicy").spec.destinations[].origin]' "${work}/rendered.yaml" | jq -sc 'add | sort')"
[[ "${origins}" == "[\"${store}\",\"https://api.github.com\",\"https://github.com\"]" ]] || fail "the sandbox may reach something else: ${origins}"
object EgressPolicy claude-engineer-github | holds 'GitHub is reached with a credential the run holds, or another than the one that only reads' \
  '.spec.destinations == [{"origin": "https://api.github.com", "authentication": {"header": "Authorization", "prefix": "Bearer ", "secretKeyRef": {"name": "brokered-claude-github-token", "key": "token"}}}, {"origin": "https://github.com", "authentication": {"header": "Authorization", "prefix": "Basic ", "secretKeyRef": {"name": "brokered-claude-github-token", "key": "basic"}}}]'
# The token comes from the token broker, under the policy claude-engineer (devantler-tech/.github), which can only
# read the monorepo. Its refresher is not the agents', and may write this one Secret, which comes empty.
object Secret brokered-claude-github-token | holds 'the Secret comes with a value' '(has("data") or has("stringData") | not) and .metadata.annotations == {"kustomize.toolkit.fluxcd.io/ssa": "IfNotPresent"}'
object Role claude-github-token-writer | holds "the refresher may do more than fill the lane's Secret" \
  '.rules == [{"apiGroups": [""], "resources": ["secrets"], "resourceNames": ["brokered-claude-github-token"], "verbs": ["patch"]}]'
object RoleBinding claude-github-token-writer | holds "something else than the lane's refresher may fill its Secret" \
  '.roleRef.name == "claude-github-token-writer" and .subjects == [{"kind": "ServiceAccount", "name": "github-token-refresher", "namespace": "claude-credentials"}]'
kubectl kustomize "${root}/k8s/providers/hetzner/github-tokens/claude-engineer" |
  yq -o=json -I=0 'select(.kind == "Deployment")' |
  holds 'the Secret is filled with another token' '.spec.template.spec | [.serviceAccountName, (.containers[].env[] | select(.name == "IDENTITY" or .name == "TARGET").value)] == ["github-token-refresher", "claude-engineer", "brokered-claude-github-token"]'
object Namespace claude-credentials | holds "the lane's refresher has no namespace, or one that does not enforce the restricted level" '.metadata.labels["pod-security.kubernetes.io/enforce"] == "restricted"'
[[ -z "$(yq 'select(.kind == "GithubAccessToken" or .kind == "ExternalSecret" and (.spec | has("dataFrom"))).metadata.name' "${work}/rendered.yaml")" ]] ||
  fail 'the lane mints a GitHub token of its own again'
object EgressPolicy claude-sign-in | holds 'the store is reached another way' ".spec == {\"destinations\": [{\"origin\": \"${store}\"}]}"
object Agent claude-engineer | holds 'the agent uses another template' \
  '(.spec | keys == ["egressPolicyRefs", "harnessRef", "template"]) and .spec.template == {"ref": {"name": "claude-engineer"}}'
# What production applies: the lane is in its layer, the gateway may reach the store, and no other egress
# policy covers it. An origin is a whole host, or starts with one wildcard label.
# Production is built from an artifact that holds no other files than these, so the layer must not need any.
cp -R "${root}/k8s" "${work}/artifact"
find "${work}/artifact" -type f ! -name '*.yaml' ! -name '*.yml' ! -name '*.json' -delete
kubectl kustomize "${work}/artifact/providers/hetzner/apps" >/dev/null || fail 'the layer needs a file that production does not get'
for layer in apps infrastructure; do
  kubectl kustomize "${root}/k8s/providers/hetzner/${layer}" >"${work}/${layer}.yaml"
done
[[ "$(yq 'select(.kind == "Agent" and .metadata.name == "claude-engineer").metadata.name' "${work}/apps.yaml")" == claude-engineer ]] ||
  fail 'the layer does not have the lane'
yq -o=json -I=0 'select(.kind == "CiliumNetworkPolicy" and .metadata.name == "allow-egress-gateway")' "${work}/infrastructure.yaml" |
  holds 'the gateway may not reach the store' '[.spec.egress[] | select(has("toPorts") | not) | .toEndpoints[]?.matchLabels] | any(. == {"k8s:io.kubernetes.pod.namespace": "kagent-credentials"})'
yq -o=json -I=0 'select(.kind == "EgressPolicy")' "${work}/apps.yaml" >"${work}/egress.json"
jq -se '(map(select(.metadata.name == "claude-sign-in")) | length == 1) and (length >= 4)' "${work}/egress.json" >/dev/null || fail 'the egress policies were not all examined'
jq -se '[.[] | select(.metadata.name != "claude-sign-in") | .spec.destinations[].origin | select(test("//(claude-sign-in|[*])[.]kagent-credentials[.]svc"))] == []' "${work}/egress.json" >/dev/null ||
  fail 'another egress policy covers the store'
# No other agent may name the store, and nothing here runs on its own.
if grep -rl 'claude-sign-in' "${root}/k8s" --include='*.yaml' | grep -v "^${lane}/" | grep -q .; then
  fail 'something outside the lane names the sign-in store'
fi
# The one thing that runs on its own is the proof: the switch first, then one bounded run. The sign-in comes
# from the one place it was stored in, to the namespace kagent may not read.
[[ "$(yq 'select(.kind == "Job" or .kind == "CronJob").metadata.name' "${work}/rendered.yaml")" == claude-engineer-proof ]] || fail 'the lane runs something else on its own'
object ExternalSecret claude-sign-in | holds 'the sign-in comes from elsewhere, or goes elsewhere' '.metadata.namespace == "kagent-credentials" and .spec == {"refreshInterval": "10m", "secretStoreRef": {"kind": "ClusterSecretStore", "name": "openbao"}, "target": {"name": "claude-sign-in", "creationPolicy": "Owner"}, "data": [{"secretKey": "token", "remoteRef": {"key": "apps/kagent/claude-sign-in", "property": "token"}}]}'
[[ "$(yq -o=json -I=0 'select(.kind == "ExternalSecret" and .spec.secretStoreRef) | .metadata.name' "${work}/rendered.yaml")" == '"claude-sign-in"' ]] || fail 'the lane reads another stored value'
# A CronJob: Flux would wait for a Job until it has finished, and hold every deploy that long.
[[ -z "$(yq 'select(.kind == "Job").metadata.name' "${work}/rendered.yaml")" ]] || fail 'a Job would hold every deploy until it has finished'
job="$(object CronJob claude-engineer-proof)"
holds 'the proof reaches more than kagent, or holds a Kubernetes token' '.spec.jobTemplate.spec.template | .metadata.labels == {"app": "agentic-engineer-schedule"} and .spec.automountServiceAccountToken == false and .spec.serviceAccountName == "schedule"' <<<"${job}"
holds 'the proof can start a run twice, or wait for longer than it should' '.spec.concurrencyPolicy == "Forbid" and .spec.jobTemplate.spec.backoffLimit == 0 and .spec.jobTemplate.spec.template.spec.containers[0].env == [{"name": "WAIT_SECONDS", "value": "420"}, {"name": "REQUEST_ID", "value": "claude-engineer-proof-2"}]' <<<"${job}"
holds 'the proof runs something else' '.spec.jobTemplate.spec.template.spec.containers | map([.name, .command]) == [["proof", ["/bin/sh", "/messages/proof.sh"]]]' <<<"${job}"
object ConfigMap claude-engineer-proof | holds 'Flux would fill in the script, or it is not all there' '.metadata.annotations["kustomize.toolkit.fluxcd.io/substitute"] == "disabled" and (.data | keys == ["off.md", "probe.md", "proof.sh", "stop.md"])'
# Its parts as they are deployed; the image's own shell check and the script's lint see them too.
mkdir "${work}/messages"
for part in proof.sh off.md stop.md probe.md; do object ConfigMap claude-engineer-proof | jq -j --arg part "${part}" '.data[$part]' >"${work}/messages/${part}"; done
if command -v shellcheck >/dev/null; then shellcheck "${work}/messages/proof.sh" || fail 'the script of the proof has a fault'; fi
cmp -s <(awk 'p { print } /^---$/ { p = 1 }' "${lane}/probe.md" | sed '1{/^$/d;}') "${work}/messages/probe.md" || fail 'the proof sends another message than probe.md'
# The script against a kagent that answers as told: no step starts after one that did not end as it should.
mkdir "${work}/kagent"
cat >"${work}/kagent/grpcurl" <<'STUB'
#!/bin/sh
# Like grpcurl, whose flags end at the first word that is none.
while [ "$#" -gt 0 ]; do
  case "$1" in
    -plaintext | -emit-defaults) shift ;;
    -max-time | -d) shift 2 ;;
    -H) header="$2"; shift 2 ;;
    -*) exit 1 ;;
    *) break ;;
  esac
done
test "$#" = 2 && test "$1" = kagent-controller.kagent.svc.cluster.local:8083 || { echo 'Too many arguments.' >&2; exit 1; }
method="$2"
body="$(cat)"
value() { printf '%s' "${body}" | jq -r "$1"; }
case "${method}" in
  */ListScheduledRuns) test ! -e "${STUB}/unlisted" && echo "$(cat "${STUB}/listed" 2>/dev/null || echo '{}')" ;;
  */CreateScheduledRun) value .requestId >>"${STUB}/created" && test "$(value '.config.paused')" = true && echo "{\"scheduledRun\":{\"id\":\"$(value .config.name)\"}}" ;;
  */TriggerScheduledRun) value .scheduledRunId >>"${STUB}/started"; value .requestId >>"${STUB}/ids"; echo "{\"execution\":{\"id\":\"$(value .scheduledRunId)\"}}" ;;
  */GetScheduledRunExecution) echo "{\"execution\":{\"state\":\"SCHEDULED_RUN_EXECUTION_STATE_$(cat "${STUB}/$(value .executionId)")\",\"taskId\":\"t\"}}" ;;
  */GetTask) test "${header:-}" = 'a2a-version: 1.0' && test "$(value .tenant)" = agentic-engineer/claude-engineer && cat "${STUB}/task" ;;
esac
STUB
chmod +x "${work}/kagent/grpcurl"
# expected: the lines of a good probe, in the words of probe.md and of the image's network report.
expected() {
  sed -n 's/^denied "\([^"]*\)" .*/probe: \1 refused ok/p; s/^say "\([^"]*\)" .*/probe: \1 ok/p; s/^say \([a-z-]*\) .*/probe: \1 ok/p; s/.*say "\(claude out of sight\)" ok.*/probe: \1 ok/p' "${work}/messages/probe.md"
  sed -n 's/^allowed \([a-z-]*\) .*/network: \1 reachable ok/p; s/^denied \([a-z-]*\) .*/network: \1 refused ok/p; s/^ruled_out \([a-z-]*\) .*/network: \1 refused ok/p' "${root}/scripts/kagent-claude-harness/lane-network-check"
  # shellcheck disable=SC2013 # the words of one line
  for address in $(sed -n 's/^for address in \(.*\); do$/\1/p' "${root}/scripts/kagent-claude-harness/lane-network-check"); do echo "network: private-range ${address} refused ok"; done
}
[[ "$(expected | sort -u | wc -l | tr -d ' ')" == 26 ]] || fail "the probe has another number of lines than the proof counts: $(expected | sort -u | wc -l)"
# proof <off> <stop> <proof>: how the runs end; which were started, and what was said.
proof() {
  rm -rf "${work}/stub" && mkdir "${work}/stub"
  echo "$1" >"${work}/stub/claude-engineer-off" && echo "$2" >"${work}/stub/claude-engineer-stop" && echo "$3" >"${work}/stub/claude-engineer-proof"
  sed -e "s#/messages/#${work}/messages/#g" -e "s#/tools:#${work}/kagent:#" -e 's#sleep 10#sleep 0#' "${work}/messages/proof.sh" >"${work}/proof.sh"
  # A result as kagent keeps it, as a line and inside a string; and what may never be printed.
  jq -n --arg work "${4:-42}" --arg lines "${5:-$(expected)}" '{task: {parts: [{text: ($lines + "\nsk-ant-oat01-LEAK\nprobe: x; sk-ant-oat01-LEAK\nprobe: x sk-ant-oat01-LEAK")},
    {text: ({stdout: "probe: at work \($work)", command: "echo \"probe: at work $((40 + 2))\""} | tojson)}], metadata: {model: "m", token: "sk-ant-oat01-LEAK"}}}' >"${work}/stub/task"
  said="$(STUB="${work}/stub" WAIT_SECONDS=0 REQUEST_ID=r sh "${work}/proof.sh")" || fail 'the proof can end badly, and would hold up a deploy'
  started="$(sed 's/claude-engineer-//' "${work}/stub/started" | tr '\n' ' ')"
}
proof FAILED FAILED SUCCEEDED
[[ "${started}" == 'stop off proof ' && "${said}" == *'proof | probe: effort ok'* && "${said}" == *'proof | network: model reachable ok'* && "${said}" == *'ended as they should'* ]] || fail "the proof does not go through: ${said}"
[[ "$(sort -u "${work}/stub/ids" | tr '\n' ' ')" == 'r-off r-proof r-stop ' && "${said}" != *'could not be read'* ]] || fail "the proof asks with other ids, or cannot read a run: ${said}"
[[ "$(tr '\n' ' ' <"${work}/stub/created")" == 'r-stop-create r-off-create r-proof-create ' ]] || fail 'the proof makes its schedules with other ids'
if grep -q 'LEAK' <<<"${said}"; then fail 'the proof prints what it should not'; fi
proof FAILED SUCCEEDED SUCCEEDED
[[ "${started}" == 'stop ' ]] || fail 'the proof goes on after a run that was not stopped'
proof SUCCEEDED FAILED SUCCEEDED
[[ "${started}" == 'stop off ' ]] || fail 'the proof goes on after a run that the switch should have stopped'
# A line that failed, one that is missing, and a run that cannot be read prove nothing.
proof FAILED FAILED SUCCEEDED 42 "$(expected | sed 's/^probe: effort ok$/probe: effort FAILED/')"
[[ "${started}" == 'stop off proof ' && "${said}" != *'ended as they should'* && "${said}" == *FAILED* ]] || fail 'a probe with a line that failed counts'
proof FAILED FAILED SUCCEEDED 42 "$(expected)
probe: effort FAILED (answer 7)"
[[ "${said}" == *'has lines that FAILED' ]] || fail 'a line that failed counts for nothing beside a good one'
if grep -q 42 "${work}/messages/stop.md"; then fail 'the first run is told the number it has to work out'; fi
proof FAILED FAILED SUCCEEDED 42 "$(expected | sed '/^network: lane-store/d')"
[[ "${said}" == *'25 good lines of 26' ]] || fail 'a probe with a missing line counts'
sed 's#^settle proof$#&; kept=""#' "${work}/proof.sh" >"${work}/proof-unread.sh"
said="$(STUB="${work}/stub" WAIT_SECONDS=0 REQUEST_ID=r sh "${work}/proof-unread.sh")"
[[ "${said}" == *'0 good lines of 26' ]] || fail 'a run that cannot be read counts'
# A run that never said it is at work, and a bounded run that does not succeed, prove nothing.
proof FAILED FAILED SUCCEEDED nothing
[[ "${started}" == 'stop ' && "${said}" == *'never seen at work'* ]] || fail 'the proof goes on after a run that never worked'
proof FAILED FAILED FAILED
[[ "${started}" == 'stop off proof ' && "${said}" != *'ended as they should'* ]] || fail 'a bounded run that failed counts as done'
# A schedule that is there is not made again.
proof FAILED FAILED SUCCEEDED
for name in stop off proof; do jq -n --arg name "claude-engineer-${name}" '{id: $name, config: {name: $name}}'; done | jq -s '{scheduledRuns: .}' >"${work}/stub/listed"
rm "${work}/stub/created" "${work}/stub/started"
said="$(STUB="${work}/stub" WAIT_SECONDS=0 REQUEST_ID=r sh "${work}/proof.sh")"
[[ ! -e "${work}/stub/created" && "${said}" == *'ended as they should'* ]] || fail 'a schedule that is there is made again'
# A list that cannot be read is no empty one.
said="$(STUB="${work}/stub" && export STUB && : >"${STUB}/unlisted" && rm -f "${STUB}/started" && WAIT_SECONDS=0 REQUEST_ID=r sh "${work}/proof.sh")"
[[ ! -e "${work}/stub/started" && "${said}" == *'could not be started'* ]] || fail 'a list that cannot be read is taken for an empty one'

# kagent may read every Secret of the lane's namespace, so the sign-in and its store are in another, whose
# Secrets it has no right to; and nothing that belongs to the store is left behind.
for kind in Deployment Service CiliumNetworkPolicy; do
  yq -o=json -I=0 "select(.kind == \"${kind}\")" "${work}/rendered.yaml" | holds "a ${kind} of the store is in a namespace kagent may read" '.metadata.namespace == "kagent-credentials"'
done
[[ "$(yq 'select(.kind == "Password" or .kind == "Secret").metadata.name' "${work}/rendered.yaml")" == brokered-claude-github-token ]] ||
  fail 'the lane makes another secret of its own than its empty token'
network="$(object CiliumNetworkPolicy allow-claude-sign-in)"
holds 'the store reaches something, or takes requests from more than the gateway' '.spec.enableDefaultDeny == {"ingress": true, "egress": true} and (.spec | has("egress") | not) and .spec.ingress == [{"fromEndpoints": [{"matchLabels": {"app": "atenet-egress", "k8s:io.kubernetes.pod.namespace": "ate-system"}}], "toPorts": [{"ports": [{"port": "8080", "protocol": "TCP"}]}]}] and .spec.endpointSelector == {"matchLabels": {"app.kubernetes.io/name": "claude-sign-in"}}' <<<"${network}"
[[ "$(yq -o=json -I=0 'select(.kind == "CiliumNetworkPolicy" or .kind == "NetworkPolicy" or .kind == "CiliumClusterwideNetworkPolicy")' "${work}/apps.yaml" | jq -r 'select(.metadata.namespace == "kagent-credentials" or .kind == "CiliumClusterwideNetworkPolicy") | select((.spec.endpointSelector // .spec.podSelector) as $selector | (($selector.matchLabels // {}) | with_entries(.key |= sub("^(k8s|any):"; ""))) as $labels | ($labels | length) == 0 or $labels["app.kubernetes.io/name"] == "claude-sign-in") | .metadata.name')" == allow-claude-sign-in ]] ||
  fail 'another network policy selects the store'
deployment="$(object Deployment claude-sign-in)"
pod="$(jq -c '.spec.template.spec' <<<"${deployment}")"
holds 'the store is not selected by its policy, or gets a Kubernetes token' '.spec.template.metadata.labels["app.kubernetes.io/name"] == "claude-sign-in" and .spec.template.spec.automountServiceAccountToken == false' <<<"${deployment}"
holds 'the store waits for the sign-in, or shows more than it' '[.volumes[] | select(.name == "sign-in").secret | .optional == true and .secretName == "claude-sign-in" and .items == [{"key": "token", "path": "token"}]] == [true]' <<<"${pod}"
holds 'the store can be written to, or shows another folder' '[.containers[].args[]] | any(. == "--read-only") and any(. == "/sign-in")' <<<"${pod}"
holds 'the store mounts more than the sign-in' '[.volumes[].name] == ["sign-in", "tmp"] and ([.containers[].volumeMounts[] | select(.name == "sign-in") | .readOnly] == [true])' <<<"${pod}"
image="$(jq -r '.containers[0].image' <<<"${pod}")"
[[ "${image}" =~ @sha256:[0-9a-f]{64}$ ]] || fail "the store's image is not pinned: ${image}"

# The store as it runs, with the link a mounted Secret has.
mkdir -p "${work}/box/data"
jq -r '.containers[0].args | map(@sh) | join(" ")' <<<"${pod}" >"${work}/box/args"
cat >"${work}/box/driver.sh" <<'DRIVER'
#!/bin/sh
set -eu
mkdir -p /sign-in /tmp/cache
eval "rclone $(cat /box/args)" >/box/log 2>&1 &
ask() { wget -q -O - "$@" "http://127.0.0.1:8080/token" 2>&1; }
tries=0
until ask 2>&1 | grep -q 404; do
  tries=$((tries + 1)); test "${tries}" -lt 50 || { echo "the store is not up before the sign-in exists"; cat /box/log; exit 1; }
  sleep 0.2
done
mkdir /sign-in/..data; printf 'the-sign-in' >/sign-in/..data/token; ln -s ..data/token /sign-in/token
sleep 1
test "$(ask)" = the-sign-in || { echo "the sign-in is not handed out: $(ask)"; exit 1; }
wget -q -O - --post-data=x http://127.0.0.1:8080/token >/dev/null 2>&1 && { echo "the store can be written to"; exit 1; }
test "$(cat /sign-in/..data/token)" = the-sign-in || { echo "the sign-in was changed"; exit 1; }
echo done
DRIVER
container="$(docker create --network none --entrypoint sh "${image}" /box/driver.sh)"
docker cp -q "${work}/box" "${container}:/box"
docker start -a "${container}" >"${work}/out" 2>&1 || {
  cat "${work}/out" >&2
  fail 'a case of the store failed'
}
[[ "$(tail -n 1 "${work}/out")" == 'done' ]] || {
  cat "${work}/out" >&2
  fail 'the cases of the store did not all run'
}
completed=1
printf 'PASS: Claude lane\n'
