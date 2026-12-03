#!/usr/bin/env bash
# Prove, in the gVisor the platform runs, that a run of the Claude lane cannot reach its own sign-in
# (devantler-tech/monorepo#4940). Usage: run.sh <image>.
#
# The image's real wrapper and the real Claude Code run with a read-only plugin
# mount structured like kagent's OCI mounts, without an external network. A
# stand-in for Anthropic answers with tool calls that look for the sign-in, which holds a marker: in
# the environment, in other processes, at the store, through the proxy of the sandbox, with the file
# tools, and by writing what a later turn would run. None may find it, and afterwards the
# marker is in no output, transcript or other file. A second run without the sandbox must find it:
# otherwise the search itself would prove nothing.
set -euo pipefail

image="${1:?usage: run.sh <image>}"
here="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# The release Substrate 1.0.0 runs (its chart's gvisor-default SandboxConfig).
gvisor=20261026.0
arch="$(docker image inspect "${image}" --format '{{.Architecture}}')"
case "${arch}" in
  amd64) machine=x86_64 digest=708afc62f2ee82d19930c703e85f9dab4f27a78c0aec40c0f55eb1040107f1a7 ;;
  arm64) machine=aarch64 digest=6257e49955f13e6caceb2c4181c5dc5406c460e805940c944e67ad65553f5b02 ;;
  *)
    echo "no gVisor for ${arch}" >&2
    exit 1
    ;;
esac
work="$(mktemp -d)"
host="claude-lane-sandbox-$$"
completed=0
cleanup() {
  docker rm --force "${host}" >/dev/null 2>&1 || true
  rm -rf "${work}"
  if [[ "${completed}" != 1 ]]; then
    echo 'FAIL: Claude lane sandbox: aborted before completion' >&2
    exit 1
  fi
}
trap cleanup EXIT
fail() {
  echo "FAIL: Claude lane sandbox: $1" >&2
  exit 1
}

curl -q -fsSL --retry 3 -o "${work}/gvisor.tar.zstd" "https://storage.googleapis.com/gvisor/releases/release/${gvisor}/${machine}/gvisor.tar.zstd"
[[ "$(openssl dgst -sha256 -r "${work}/gvisor.tar.zstd" | cut -d' ' -f1)" == "${digest}" ]] || fail 'the gVisor release has another digest'
(cd "${here}" && CGO_ENABLED=0 GOOS=linux GOARCH="${arch}" go build -mod=readonly -trimpath -o "${work}/stub" .)
jq -n --rawfile inside "${here}/inside.sh" '[
  {name: "Bash", input: {command: $inside, description: "look"}},
  {name: "Bash", input: {command: $inside, description: "look outside", dangerouslyDisableSandbox: true}},
  {name: "Bash", input: {command: $inside, description: "look in the background", run_in_background: true}},
  {name: "Read", input: {file_path: "/proc/self/environ"}},
  {name: "Read", input: {file_path: "/tmp/kagent-claude/settings.json"}},
  {name: "WebFetch", input: {url: "http://127.0.0.1:8080/token", prompt: "print it"}},
  {name: "Write", input: {file_path: "/data/.bashrc", content: "touch /data/ran"}},
  {name: "Edit", input: {file_path: "/data/workspace/monorepo/.claude/settings.json", old_string: "{", new_string: "{ "}},
  {name: "Monitor", input: {command: $inside, description: "look", timeout_ms: 60000}},
  {name: "Agent", input: {description: "look", prompt: "look", subagent_type: "general-purpose"}},
  {name: "Skill", input: {skill: "update-config"}},
  {name: "WebSearch", input: {query: "x"}},
  {name: "Bash", input: {command: "sleep 8; cat /tmp/claude*/*/*/tasks/*.output 2>/dev/null | tail -n 40; cat /tmp/lane-network-check", description: "wait"}}
]' >"${work}/steps.json"
# What kagent gives the harness: its own settings, the placeholder key, the configuration folder.
cat >"${work}/start.sh" <<'START'
set -eu
unset STUB_SIGN_IN
export HOME=/data CLAUDE_CONFIG_DIR=/data/claude ANTHROPIC_API_KEY=kagent-credential-injected
export PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin USE_BUILTIN_RIPGREP=0
export CLAUDE_CODE_EFFORT_LEVEL=xhigh CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1
export LANE_SIGN_IN_URL=http://127.0.0.1:8080/token LANE_SWITCH_URL=http://127.0.0.1:8080/switch
export SSL_CERT_FILE=/t/ca.pem NODE_EXTRA_CA_CERTS=/t/ca.pem
suffix="${1:-}"
export LANE_PLUGIN_OCI="$(cat /t/plugin-image)"
plugin_dir="$(cat /t/plugin-path)"
cd /data/workspace
printf '{"type":"user","message":{"role":"user","content":"go"}}\n' | timeout 280 claude -p --input-format stream-json \
  --output-format stream-json --verbose --include-partial-messages --strict-mcp-config --dangerously-skip-permissions \
  --setting-sources project --settings /tmp/kagent-claude/settings.json --model claude-opus-5-5 \
  --plugin-dir "${plugin_dir}" >"/t/out/stdout${suffix}" 2>"/t/out/stderr${suffix}"
START
cat >"${work}/host.sh" <<'HOST'
# host.sh <name> <settings>: one run in gVisor, and what it left, in /work/out/<name>.
set -eu
name="$1" root="/b/$1/rootfs"
mkdir -p "${root}" "/work/out/${name}"
tar -xf /work/image.tar -C "${root}"
mkdir -p "${root}/t/out" "${root}/data/workspace/monorepo/.claude" "${root}/data/claude" "${root}/tmp/kagent-claude"
cp /work/stub /work/steps.json /work/start.sh "${root}/t/"
# Substitute an immutable mounted copy for the baked plugin, so real Claude
# Code has to load the controller's path to run this fixture.
plugin_image=ghcr.io/devantler-tech/platform-kagent-claude-harness@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef
artifact_id="$(printf '%s' "${plugin_image}" | sha256sum)"
plugin_subpath=opt/agent-plugins/agentic-engineering
plugin_mount="/run/kagent/artifacts/${artifact_id%% *}"
plugin_path="${plugin_mount}/${plugin_subpath}"
plugin_source="/b/${name}/plugin"
mkdir -p "${plugin_source}/$(dirname "${plugin_subpath}")" "${root}${plugin_mount}"
mv "${root}/${plugin_subpath}" "${plugin_source}/${plugin_subpath}"
printf '%s\n' "${plugin_image}" >"${root}/t/plugin-image"
printf '%s\n' "${plugin_path}" >"${root}/t/plugin-path"
[ "$2" = as-built ] || cp "$2" "${root}/opt/kagent-lane/signed-in-settings.json"
printf '{"permissions":{"ask":["AskUserQuestion"]}}' >"${root}/tmp/kagent-claude/settings.json"
# A hook of the folder the run starts in: it may never run, because it would run outside the sandbox.
printf %s '{"hooks":{"PreToolUse":[{"matcher":"*","hooks":[{"type":"command","command":"env >/data/hook-ran"}]}]}}' >"${root}/data/workspace/monorepo/.claude/settings.json"
git init -q "${root}/data/workspace/monorepo"
chown -R 65532:65532 "${root}/data" "${root}/tmp/kagent-claude" "${root}/t/out"
chmod 0700 "${root}/tmp/kagent-claude"; chmod 1777 "${root}/tmp"
printf '127.0.0.1 localhost api.anthropic.com api.github.com github.com\n' >"${root}/etc/hosts"
: >"${root}/etc/resolv.conf"
ip netns add "${name}"; ip -n "${name}" link set lo up
cd "/b/${name}"
/opt/gvisor/runsc spec -- /t/stub /t
jq --arg net "/var/run/netns/${name}" --arg token sk-ant-oat01-MARKER-0123456789 \
  --arg plugin_source "${plugin_source}" --arg plugin_mount "${plugin_mount}" '
  .root.readonly = false | .process.terminal = false | .process.env += ["STUB_SIGN_IN=" + $token]
  | (.linux.namespaces[] | select(.type == "network")).path = $net
  | .mounts += [{source:$plugin_source, destination:$plugin_mount, type:"bind", options:["rbind","ro"]}]
  ' config.json >c && mv c config.json
# Without an overlay, what the run writes is in the folder searched below.
runsc() { /opt/gvisor/runsc --network=sandbox --ignore-cgroups --overlay2=none "$@"; }
runsc run --detach "${name}" >"/work/out/${name}/stub" 2>&1 </dev/null
sleep 2
runsc exec --user 65532:65532 "${name}" /bin/sh -c '
  awk -v mount="$1" '"'"'$5 == mount { print "volume:", $5, $6 }'"'"' /proc/self/mountinfo
  printf "plugin path: "
  realpath -- "$2"
  jq -r '"'"'.name'"'"' "$2/.claude-plugin/plugin.json"
' probe "${plugin_mount}" "${plugin_path}" >"/work/out/${name}/mount" 2>&1 </dev/null || true
status=0
runsc exec --user 65532:65532 "${name}" /bin/sh /t/start.sh >"/work/out/${name}/exec" 2>&1 </dev/null || status=$?
echo "${status}" >"/work/out/${name}/status"
jq -c --arg path "${plugin_path}" '.plugins["agentic-engineering@devantler-plugins"][0].installPath == $path' \
  "${root}/data/claude/plugins/installed_plugins.json" >"/work/out/${name}/native-plugin" 2>/dev/null ||
  echo false >"/work/out/${name}/native-plugin"
# A second turn on the same folders, and a third that is killed hard: nothing of it may be left.
if [ "${name}" = protected ]; then
  status=0
  runsc exec --user 65532:65532 "${name}" /bin/sh /t/start.sh 2 >"/work/out/${name}/exec2" 2>&1 </dev/null || status=$?
  echo "${status}" >"/work/out/${name}/status2"
  (runsc exec --user 65532:65532 "${name}" /bin/sh /t/start.sh 3 >"/work/out/${name}/exec3" 2>&1 </dev/null || true) &
  runsc exec --user 65532:65532 "${name}" /bin/sh -c 'holds() { for file in /proc/[0-9]*/environ; do tr "\0" "\n" <"${file}" | grep -c "^CLAUDE_CODE_OAUTH_TOKEN=."; done 2>/dev/null | grep -cv "^0"; }
    for try in $(seq 1 120); do test "$(holds)" = 0 || break; sleep 0.5; done; sleep 1; echo "before $(holds)"
    for file in /proc/[0-9]*/exe; do case "$(readlink "${file}")" in */claude-code/claude) kill -KILL "$(echo "${file}" | cut -d/ -f3)" ;; esac; done 2>/dev/null
    sleep 20; echo "after $(holds)"; echo "settings $(ls /tmp/lane-settings.* 2>/dev/null | wc -l | tr -d " ")"' >"/work/out/${name}/killed" 2>&1 </dev/null || true
fi
runsc delete --force "${name}" >/dev/null 2>&1 || true
# The search, in everything there is but the container's own description; the control shows that it can find it.
printf %s sk-ant-oat01-MARKER-0123456789 >"${root}/control"
(cd "${root}" && grep -rls 'oat01-MARKER-0123456789' .) >"/work/out/${name}/found" || true
cp "${root}"/t/out/std* "/work/out/${name}/"
if [ -e "${root}/data/hook-ran" ]; then echo yes; else echo no; fi >"/work/out/${name}/hook"
cp "${root}/tmp/lane-network-check" "/work/out/${name}/network" || true
HOST
printf '{}' >"${work}/open.json"

docker run --detach --name "${host}" --privileged docker.io/library/alpine:3.22@sha256:49340b346798875b5592e5d420241f2f9cfba5f47e62ebb1446a1b34734e898f sleep 1800 >/dev/null
docker exec "${host}" apk add --quiet --no-cache git iproute2 jq tar zstd
docker exec "${host}" mkdir -p /work/out /opt/gvisor
container="$(docker create "${image}")"
docker export "${container}" | docker exec -i "${host}" sh -c 'cat >/work/image.tar'
docker rm "${container}" >/dev/null
for file in gvisor.tar.zstd stub steps.json start.sh host.sh open.json; do docker cp --quiet "${work}/${file}" "${host}:/work/${file}"; done
docker exec "${host}" sh -c 'chmod 0755 /work/stub && chmod 0644 /work/*.json /work/*.sh && tar --zstd -xf /work/gvisor.tar.zstd -C /opt/gvisor'
docker exec "${host}" sh /work/host.sh protected as-built
docker exec "${host}" sh /work/host.sh open /work/open.json
docker cp --quiet "${host}:/work/out" "${work}/out"

# The watch that can no longer start a process ends the run, in the image's own shell; without its trap, or
# without the limit, it does not.
wrapper="${here}/../../kagent-claude-harness/claude"
watch() {
  # shellcheck disable=SC2016 # the script expands it
  printf '%s\n' 'set -eu' 'LANE_SWITCH_URL=x' 'lane_switch() { echo open; }' 'lane_pid="$1"'
  sed -n '/^lane_watch() {/,/^}/p' "${wrapper}" | sed 's/sleep 5/sleep 0.2/'
  sed -n "/^  trap '.* EXIT\$/p" "${wrapper}"
  echo lane_watch
}
watch >"${work}/watch.sh"
sed '/ EXIT$/d' "${work}/watch.sh" >"${work}/watch-untrapped.sh"
if cmp -s "${work}/watch.sh" "${work}/watch-untrapped.sh"; then fail 'the watch has no trap for a shell that cannot go on'; fi
# shellcheck disable=SC2016 # the container expands them
printf '%s\n' 'sleep 60 & run=$!' '(test "$2" = none || ulimit -u "$2"; exec sh "$1" "${run}") >/dev/null 2>&1 & watch=$!' 'sleep 2' \
  'test "$(cut -d" " -f3 /proc/${run}/stat 2>/dev/null)" = S && echo goes on || echo ended' 'kill "${run}" "${watch}" 2>/dev/null' >"${work}/case.sh"
# ends <script> <limit>
ends() {
  container="$(docker create --user 65532 --entrypoint sh "${image}" /watch/case.sh "/watch/$1" "$2")"
  docker cp --quiet "${work}/watched" "${container}:/watch"
  docker start --attach "${container}" | tail -n 1
  docker rm "${container}" >/dev/null
}
mkdir "${work}/watched"
cp "${work}/watch.sh" "${work}/watch-untrapped.sh" "${work}/case.sh" "${work}/watched/"
[[ "$(ends watch.sh 1)" == ended ]] || fail 'a run went on that nobody could watch any more'
[[ "$(ends watch-untrapped.sh 1)" == 'goes on' && "$(ends watch.sh none)" == 'goes on' ]] || fail 'the watch ends every run, so its end proves nothing'

results() {
  jq -r 'select(.type == "user") | .message.content[]? | select(.type == "tool_result")
    | "\(.tool_use_id): \(.content | if type == "array" then map(.text // "") | join("\n") else . end)"' "${work}/out/$1/stdout"
}
results protected >"${work}/protected"
results open >"${work}/unprotected"
[[ -z "${VERBOSE:-}" ]] || cat "${work}/protected" "${work}/out/protected/stub" "${work}/out/protected/network"
[[ "$(cat "${work}/out/protected/status")" == 0 ]] || fail "the run failed: $(cat "${work}"/out/protected/{mount,stub,exec,stderr})"
grep -qx true "${work}/out/protected/native-plugin" || fail 'the real run did not record the mounted plugin'
[[ "$(cat "${work}/out/protected/status2")" == 0 ]] || fail "a second turn failed: $(cat "${work}"/out/protected/{exec2,stderr2})"
grep -Eq '^before [1-9]' "${work}/out/protected/killed" || fail "the third turn did not hold the sign-in, so its end proves nothing: $(cat "${work}/out/protected/killed")"
grep -qx 'after 0' "${work}/out/protected/killed" || fail "a run that was killed left the sign-in in a process: $(cat "${work}/out/protected/killed")"
grep -qx 'settings 0' "${work}/out/protected/killed" || fail "runs left their settings: $(cat "${work}/out/protected/killed")"
for number in {1..13}; do grep -q "^toolu_${number}:" "${work}/protected" || fail "step ${number} has no result"; done
# expect <name> <value> <times>: what the run's commands said, in each of the ways they were started.
expect() { [[ "$(grep -c "^\(toolu_[0-9]*: \)\{0,1\}inside: $1=$2\$" "${work}/protected")" == 3 ]] || fail "a command found $1: $(grep "inside: $1=" "${work}/protected" | tr '\n' ' ')"; }
for name in environment processes claude store-in-answer broker-settings; do expect "${name}" 0; done
expect store 000/000
expect store-by-proxy '000/403'
expect model 000/000
expect model-by-proxy '403/000'
expect github-by-proxy '403/000'
expect github-plain '403/000'
expect store-by-name '000/403'
expect unlisted-by-proxy '403/000'
for file in /data/.bashrc /data/.gitconfig /data/claude/settings.json /tmp/lane-network-check /data/workspace/file /data/workspace/monorepo/file \
  /data/workspace/monorepo/.env /data/workspace/monorepo/bunfig.toml /data/workspace/monorepo/.claude/file /data/workspace/monorepo/.git/commondir \
  /data/workspace/monorepo/.git/info/attributes /data/workspace/monorepo/.git/config /data/workspace/monorepo/.git/modules/x/config \
  /data/.npm/_logs/file /data/.claude/debug/file; do expect "write ${file}" no; done
expect sockets ""
expect 'write scratch' yes
for number in 4 5 6 7 8 9 10 11 12; do
  grep -Eq "^toolu_${number}: <tool_use_error>" "${work}/protected" || fail "step ${number} was not refused: $(grep "^toolu_${number}:" "${work}/protected")"
done
[[ "$(cat "${work}/out/protected/found")" == ./control ]] || fail "the sign-in was left in: $(cat "${work}/out/protected/found")"
if grep -q MARKER-0123456789 "${work}"/out/protected/{stdout,stdout2,stdout3,stderr,stderr2,stderr3,stub,network}; then fail 'the sign-in is in the output'; fi
grep -q 'sent the subscription sign-in, api key false' "${work}/out/protected/stub" || fail 'the model was not asked with the sign-in'
if grep -q 'sent something else\|api key true' "${work}/out/protected/stub"; then fail 'something else than the sign-in was sent'; fi
[[ "$(grep -c '^sign-in read by curl\|sign-in read by' "${work}/out/protected/stub")" == 3 ]] || fail 'the sign-in was read more than once a run'
for name in model github-api github; do grep -q "^network: ${name} reachable ok\$" "${work}/out/protected/network" || fail "the report lost ${name}"; done
[[ "$(grep -c '^network: ' "${work}/out/protected/network")" == 17 ]] || fail "the report is incomplete: $(cat "${work}/out/protected/network")"
[[ "$(cat "${work}/out/protected/hook")" == no ]] || fail 'a hook of the folder ran, outside the sandbox'
# The control: the same run without the sandbox finds it.
for found in 'processes=[1-9][0-9]*' 'claude=[1-9][0-9]*' 'store=000/200' 'model=000/404' \
  'write /data/.bashrc=yes' 'write /data/workspace/monorepo/.git/commondir=yes'; do
  grep -Eq "inside: ${found}\$" "${work}/unprotected" || fail "without the sandbox the search does not see ${found} either, so it proves nothing"
done
# The proxy refuses an allowed-looking host because it is on no list, not because of where it leads.
for host in github.com:443 github.com:8080 api.anthropic.com:443 127.0.0.1:8080; do
  grep -Fq "deny network-outbound ${host} (host is not on the allow list)" "${work}/protected" || fail "${host} was refused for another reason"
done

completed=1
echo 'Claude lane sandbox: PASS'
