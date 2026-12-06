#!/usr/bin/env bash
# Prove the kagent lane's harness image loads the whole agentic-engineering plugin.
#
# The image bakes in the plugin at a pinned commit and installs the `claude` wrapper. The wrapper can
# also take the whole Claude-format plugin from kagent's immutable OCI mount. A stub Claude Code
# proves that a prompt run (-p) gets
# the plugin once and starts in a complete checkout of the monorepo, cloned once, with a registry
# record for the surveyor hook; every other call passes through unchanged, and arguments, input and
# exit status reach Claude Code intact. It also checks that the Dockerfile puts the plugin and
# Claude Code where the wrapper expects them, pins the plugin by commit, and that Renovate moves that
# commit.
set -euo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
context="${root}/scripts/kagent-harness"
dockerfile="${context}/Dockerfile"
installer="${context}/install-tools.sh"
publisher="${root}/.github/workflows/publish-kagent-claude-harness.yaml"
wrapper="${context}/claude"
work="$(mktemp -d)"
completed=0
# Remove the work directory on exit, and fail any exit that did not reach the final PASS.
cleanup() {
  rm -rf "${work}"
  if [[ "${completed}" != 1 ]]; then
    printf 'FAIL: kagent Claude harness wrapper: aborted before completion\n' >&2
    exit 1
  fi
}
trap cleanup EXIT
# Print one failure reason and stop.
fail() {
  printf 'FAIL: kagent Claude harness wrapper: %s\n' "$1" >&2
  exit 1
}
for tool in git jq realpath sh sha256sum yq; do
  command -v "${tool}" >/dev/null || fail "${tool} is required"
done

real=/usr/local/libexec/claude-code/claude
plugin=/opt/agent-plugins/agentic-engineering

# The Dockerfile and the wrapper must agree on where Claude Code and the plugin live.
grep -Fxq "lane_plugin_subpath=${plugin#/}" "${wrapper}" ||
  fail "the wrapper does not use ${plugin}"
grep -Fq "mv /usr/local/bin/claude ${real}" "${dockerfile}" ||
  fail "the Dockerfile does not move Claude Code to ${real}"
grep -Fq 'COPY --chmod=0755 claude /usr/local/bin/claude' "${dockerfile}" ||
  fail 'the Dockerfile does not put the wrapper where the harness finds Claude Code'
grep -Fxq 'COPY --from=plugin /tmp/agent-plugins/ /opt/agent-plugins/' "${dockerfile}" ||
  fail 'the Dockerfile does not copy the packaged plugin roots into the image'
grep -Fq "test -f ${plugin}/.claude-plugin/plugin.json" "${dockerfile}" ||
  fail "the image build does not verify the Claude plugin at ${plugin}"
grep -Fq '/opt/agent-plugins/agentic-engineering-native/plugin.json' "${dockerfile}" ||
  fail 'the image build does not verify the Agent Plugins manifest'
# External stages are digest-pinned. The native Claude build reuses the pinned Go stage.
froms="$(sed -n 's/^FROM \([^ ]*\).*/\1/p' "${dockerfile}")"
while IFS= read -r from; do
  case "${from}" in
    scratch | go | go-toolchain) continue ;;
  esac
  [[ "${from}" =~ @sha256:[0-9a-f]{64}$ ]] || fail "a stage is not pinned by digest: ${from}"
done <<<"${froms}"
grep -Fxq 'FROM go AS native-claude' "${dockerfile}" ||
  fail 'the native Claude build does not use the pinned Go stage'
scratch_stages="$(grep '^FROM scratch ' "${dockerfile}" | LC_ALL=C sort)"
[[ "${scratch_stages}" == $'FROM scratch AS agent-plugin\nFROM scratch AS canary-gate\nFROM scratch AS portfolio-memory\nFROM scratch AS tools' ]] ||
  fail 'the plugin, canary gate, memory service and shared tools stages must start from scratch'
plugin_stage="$(awk '/^FROM / { active = ($NF == "agent-plugin") } active && NF && $1 !~ /^#/' "${dockerfile}")"
[[ "${plugin_stage}" == $'FROM scratch AS agent-plugin\nCOPY --from=plugin /tmp/agent-plugins/ /opt/agent-plugins/' ]] ||
  fail 'the shared OCI plugin image contains more than the plugin files'
bases="$(grep -F 'ghcr.io/kagent-dev/kagent/claude-harness:' <<<"${froms}" | sort -u || true)"
[[ "$(grep -c . <<<"${bases}")" -eq 1 ]] || fail "the plugin stage and the image do not share one base: ${bases}"
[[ "$(tail -n 1 <<<"${froms}")" == "${bases}" ]] || fail 'the image is not built on the kagent Claude harness'
grep -Fxq 'COPY --from=native-claude /kagent-claude /usr/local/bin/kagent-claude' "${dockerfile}" ||
  fail 'the image does not install the rebuilt native Claude harness'
grep -Eq '^FROM ghcr\.io/kagent-dev/kagent/codex-harness:[^@]+@sha256:[0-9a-f]{64} AS codex$' "${dockerfile}" ||
  fail 'the Codex target is not built on the pinned native Codex harness'
grep -Eq '^FROM ghcr\.io/kagent-dev/kagent/golang-adk@sha256:[0-9a-f]{64} AS native$' "${dockerfile}" ||
  fail 'the native target is not built on the pinned kagent runtime'
for target in codex claude native; do
  target_source="$(awk -v target="${target}" '/^FROM / { active = ($NF == target) } active' "${dockerfile}")"
  grep -Fxq 'COPY --from=tools /usr/local/ /usr/local/' <<<"${target_source}" ||
    fail "${target} does not copy the shared tools"
  grep -Fxq 'RUN --mount=type=bind,source=install-tools.sh,target=/tmp/install-tools.sh sh /tmp/install-tools.sh' <<<"${target_source}" ||
    fail "${target} does not use the shared installer"
done
# Go comes from Go's own pinned release and never downloads a toolchain: Alpine's package is too
# old for the monorepo's Go guards, and a run cannot fetch a newer one. Neither may rest on the
# image's ENV, which a run need not get: Go is linked onto the default PATH and GOTOOLCHAIN is set in
# Go's own go.env.
grep -Eq '^FROM docker\.io/library/golang:[0-9.]+-alpine@sha256:[0-9a-f]{64} AS go-toolchain$' "${dockerfile}" ||
  fail 'Go does not come from a pinned upstream release'
grep -Fxq 'FROM go-toolchain AS go' "${dockerfile}" ||
  fail 'the native Claude build is not based on the pinned Go toolchain'
grep -Fxq 'COPY --from=go-toolchain /usr/local/go /usr/local/go' "${dockerfile}" ||
  fail 'the image does not copy the pinned Go release'
grep -Fxq 'ln -s /usr/local/go/bin/go /usr/local/go/bin/gofmt /usr/local/bin/' "${installer}" ||
  fail 'Go is not on the default PATH'
grep -Fxq "sed -i 's/^GOTOOLCHAIN=.*/GOTOOLCHAIN=local/' /usr/local/go/go.env" "${installer}" ||
  fail "Go's own go.env does not set GOTOOLCHAIN=local"
grep -Fxq "test \"\$(env -u GOTOOLCHAIN go env GOTOOLCHAIN)\" = local" "${installer}" ||
  fail 'the build does not check GOTOOLCHAIN=local holds without the environment'
if grep -Eq '^ENV (PATH|GO[A-Z]*)=' "${dockerfile}"; then
  fail "Go's setup rests on the image's ENV, which a run need not get"
fi
if grep -Eq '^apk add .*[[:space:]]go([[:space:]]|$)' "${installer}"; then
  fail "Alpine's go package is back"
fi
grep -Eq '^ARG AGENT_PLUGINS_COMMIT=[0-9a-f]{40}$' "${dockerfile}" ||
  fail 'the plugin is not pinned by a full commit'
# shellcheck disable=SC2016 # a literal line of the Dockerfile, not an expansion
grep -Fq 'test "$(git -C /tmp/src rev-parse HEAD)" = "${AGENT_PLUGINS_COMMIT}"' "${dockerfile}" ||
  fail 'the build does not check it fetched the pinned commit'
manager="$(jq -c '[.customManagers[] | select(.depNameTemplate == "devantler-tech/agent-plugins")
  | select(.datasourceTemplate == "github-digest" and .currentValueTemplate == "main")
  | select(any(.managerFilePatterns[]; . == "/^scripts/kagent-harness/Dockerfile$/"))
  | select(any(.matchStrings[]; startswith("ARG AGENT_PLUGINS_COMMIT=")))] | length' \
  "${root}/.github/renovate.json")"
[[ "${manager}" == 1 ]] || fail 'Renovate does not move the plugin commit'
# The lane's Harness runs this image, pinned by digest as kagent requires; the built-in image has
# neither the tools nor the whole plugin.
command -v yq >/dev/null || fail 'yq is required'
harness_image="$(yq '.spec.workload.image' "${root}/k8s/bases/infrastructure/agents/claude/harness.yaml")"
[[ "${harness_image}" =~ ^ghcr\.io/devantler-tech/platform-kagent-claude-harness@sha256:[0-9a-f]{64}$ ]] ||
  fail "the lane's Harness does not run this image by digest: ${harness_image}"
image_pattern="$(printf 'ghcr.io/devantler-tech/platform-kagent-$%s' '{{ matrix.artifact }}')"
target_expression="$(printf '$%s' '{{ matrix.target }}')"
native_builds="$(yq '[.jobs.build.strategy.matrix.target[] | select(. == "native")] | length' "${publisher}")"
native_artifacts="$(yq '.jobs.publish.strategy.matrix.include[] | select(.target == "native") | .artifact' "${publisher}")"
[[ "${native_builds}" == 1 && "${native_artifacts}" == "native-harness" ]] ||
  fail 'the shared native harness must build in PRs and publish under its own artifact'
publish_targets="$(yq '.jobs.publish.strategy.matrix.include[] | select(.target != "native") | [.target, .artifact] | join(":")' "${publisher}")"
[[ "$(yq '.jobs.publish.env.IMAGE' "${publisher}")" == "${image_pattern}" &&
"${publish_targets}" == $'claude:claude-harness\ncodex:codex-harness\nagent-plugin:agentic-engineering-plugin\ncanary-gate:claude-api-canary-gate\nportfolio-memory:portfolio-memory' &&
"$(yq '.jobs.publish.steps[] | select(.id == "build").with.target' "${publisher}")" == "${target_expression}" ]] ||
  fail 'the signed publisher does not match the harness, plugin, canary and memory images to their build targets'

# The stub Claude Code records its arguments one per line, then its input, the folder it runs in and
# GH_TELEMETRY, and exits with $STUB_EXIT.
cat >"${work}/real-claude" <<'STUB'
#!/bin/sh
printf '%s\n' "$@" >"${STUB_DIR:?}/args"
cat >"${STUB_DIR}/stdin"
pwd -P >"${STUB_DIR}/cwd"
printf '%s' "${GH_TELEMETRY:-unset}" >"${STUB_DIR}/telemetry"
exit "${STUB_EXIT:-0}"
STUB
chmod +x "${work}/real-claude"
# A local repository stands in for the monorepo, a work folder for the checkout's place, and a fake
# plugin manifest for the baked-in plugin's.
git init --quiet --initial-branch main "${work}/source"
mkdir -p "${work}/source/.claude"
printf '{}\n' >"${work}/source/.claude/settings.json"
git -C "${work}/source" add .claude/settings.json
git -C "${work}/source" -c user.name=test -c user.email=test@example.com commit --quiet -m first
first="$(git -C "${work}/source" rev-parse HEAD)"
mkdir -p "${work}/plugin/.claude-plugin" "${work}/plugin/agents"
for role in agentic-engineer agent-improver; do
  printf '# Fixture role\n' >"${work}/plugin/agents/${role}.agent.md"
done
printf '{"version":"9.9.9"}\n' >"${work}/plugin/.claude-plugin/plugin.json"
plugin="${work}/plugin"
native_mount="$(cd "${work}" && pwd -P)/artifacts"
native_image="ghcr.io/devantler-tech/platform-kagent-claude-harness@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
native_hash="$(printf '%s' "${native_image}" | sha256sum)"
native_volume="${native_mount}/${native_hash%% *}"
native_plugin="${native_volume}/opt/agent-plugins/agentic-engineering"
printf '31 29 0:30 / %s ro - overlay overlay ro\n' "${native_volume}" >"${work}/mountinfo"
mkdir -p "${native_plugin}/.claude-plugin" "${native_plugin}/agents"
printf '{"name":"agentic-engineering","version":"10.0.0"}\n' >"${native_plugin}/.claude-plugin/plugin.json"
cp "${plugin}/agents/agentic-engineer.agent.md" "${native_plugin}/agents/"
checkout=/data/workspace/monorepo
repo_url=https://github.com/devantler-tech/monorepo.git
grep -Fxq "  checkout=${checkout}" "${wrapper}" || fail "the wrapper does not use the fixed checkout ${checkout}"
grep -Fxq "  repo_url=${repo_url}" "${wrapper}" || fail "the wrapper does not clone ${repo_url}"
# shellcheck disable=SC2016 # a literal line of the wrapper, not an expansion
grep -Fq '"${plugin}/.claude-plugin/plugin.json"' "${wrapper}" || fail "the wrapper does not read the plugin's version"
# make_wrapper <file> <checkout> <url>: the real wrapper with the stub, test checkout, url and manifest.
make_wrapper() {
  sed -e "s|${real}|${work}/real-claude|g" -e "s|^  checkout=${checkout}\$|  checkout=$2|" \
    -e "s|^  repo_url=${repo_url}\$|  repo_url=$3|" \
    -e "s|/usr/local/bin/lane-state|${work}/lane-state|g" \
    -e "s|^plugin=.*$|plugin=${plugin}|" -e "s|/run/kagent/artifacts|${native_mount}|" \
    -e "s|/proc/self/mountinfo|${work}/mountinfo|" \
    -e "s|/opt/kagent-lane/signed-in-settings.json|${context}/signed-in-settings.json|" \
    -e 's#^    sleep 5 ||#    sleep 0.1 ||#' -e 's|ticks % 12|ticks % 2|' -e 's|^    sleep 10 |    sleep 1 |' \
    "${wrapper}" >"$1"
}
make_wrapper "${work}/claude" "${work}/data/workspace/monorepo" "file://${work}/source"
grep -q "${work}/real-claude" "${work}/claude" || fail 'the stub could not stand in for Claude Code'
grep -Fq "checkout=${work}/data/workspace/monorepo" "${work}/claude" || fail 'the test checkout could not stand in'
export CLAUDE_CONFIG_DIR="${work}/config"
registry="${CLAUDE_CONFIG_DIR}/plugins/installed_plugins.json"

# run <name> <input> <args...>: runs the wrapper and prints its exit status.
run() {
  local name="$1" input="$2" status=0
  shift 2
  mkdir -p "${work}/${name}"
  printf '%s' "${input}" | (cd "${work}" && STUB_DIR="${work}/${name}" sh "${WRAPPER:-${work}/claude}" "$@") || status=$?
  printf '%s' "${status}"
}
# args <name>: the arguments Claude Code received, joined by |.
args() { tr '\n' '|' <"${work}/$1/args"; }

# The harness's version probe, and any other call, passes through unchanged, in the caller's folder,
# without a checkout or a registry.
[[ "$(run version '' --version)" == 0 && "$(args version)" == '--version|' ]] ||
  fail "the version probe was changed: $(args version)"
[[ "$(cat "${work}/version/cwd")" == "$(cd "${work}" && pwd -P)" ]] || fail 'the version probe ran in another folder'
[[ ! -e "${work}/data" && ! -e "${registry}" ]] || fail 'the version probe made a checkout or a registry'

# A prompt run gets the plugin once, after the harness's own arguments, with its input intact.
[[ "$(run prompt '{"type":"user"}' -p --input-format stream-json --plugin-dir /data/generated/plugin \
  --resume abc)" == 0 ]] || fail 'a prompt run failed'
[[ "$(args prompt)" == "-p|--input-format|stream-json|--plugin-dir|/data/generated/plugin|--resume|abc|--plugin-dir|${plugin}|" ]] ||
  fail "a prompt run did not get the plugin exactly once: $(args prompt)"
[[ "$(cat "${work}/prompt/stdin")" == '{"type":"user"}' ]] || fail "a prompt run's input did not reach Claude Code"

# The first prompt run clones the monorepo at the fixed folder, starts Claude Code there with
# GH_TELEMETRY=0, and gives the registry one user-scope record naming the baked-in plugin.
mon="${work}/data/workspace/monorepo"
[[ "$(git -C "${mon}" rev-parse HEAD)" == "${first}" ]] || fail 'the first prompt run did not clone the monorepo'
[[ "$(cat "${work}/prompt/cwd")" == "$(cd "${mon}" && pwd -P)" ]] || fail 'a prompt run did not start in the checkout'
[[ "$(cat "${work}/prompt/telemetry")" == 0 ]] || fail 'a prompt run did not get GH_TELEMETRY=0'
[[ "$(jq -c '.plugins["agentic-engineering@devantler-plugins"]' "${registry}")" == "[{\"scope\":\"user\",\"installPath\":\"${plugin}\",\"version\":\"9.9.9\"}]" ]] ||
  fail "the registry does not name the baked-in plugin once: $(cat "${registry}")"
# A later turn reuses the checkout, never a newer main, and keeps a record already there.
git -C "${work}/source" -c user.name=test -c user.email=test@example.com commit --quiet --allow-empty -m second
jq '.plugins["agentic-engineering@devantler-plugins"][0].version = "kept" | .plugins.other = [1]' "${registry}" >"${work}/r"
mv "${work}/r" "${registry}"
[[ "$(run resumed '' -p --resume abc)" == 0 ]] || fail 'a resumed prompt run failed'
[[ "$(git -C "${mon}" rev-parse HEAD)" == "${first}" ]] || fail 'a later turn replaced the checkout'
[[ "$(cat "${work}/resumed/cwd")" == "$(cd "${mon}" && pwd -P)" ]] || fail 'a later turn started in another folder'
[[ "$(jq -c '[.plugins["agentic-engineering@devantler-plugins"][0].version, .plugins.other]' "${registry}")" == '["kept",[1]]' ]] ||
  fail "a later turn rewrote the registry: $(cat "${registry}")"

# The mounted plugin travels through Claude's own arguments once. Its pin and
# name select the same path for the registry even after a legacy turn.
[[ "$(LANE_PLUGIN_OCI="${native_image}" run native-api '' -p --plugin-dir "${native_plugin}")" == 0 &&
"$(args native-api)" == "-p|--plugin-dir|${native_plugin}|" ]] ||
  fail 'the API lane did not pass the mounted plugin exactly once'
jq -e --arg path "${native_plugin}" '.plugins["agentic-engineering@devantler-plugins"] ==
  [{scope:"user", installPath:$path, version:"10.0.0"}] and .plugins.other == [1]' "${registry}" >/dev/null ||
  fail 'the registry does not refer to the mounted revision'
shared_image="${native_image/platform-kagent-claude-harness/platform-kagent-agentic-engineering-plugin}"
shared_hash="$(printf '%s' "${shared_image}" | sha256sum)"
shared_volume="${native_mount}/${shared_hash%% *}"
shared_plugin="${shared_volume}/opt/agent-plugins/agentic-engineering"
cp -R "${native_volume}" "${shared_volume}"
printf '32 29 0:30 / %s ro - overlay overlay ro\n' "${shared_volume}" >>"${work}/mountinfo"
[[ "$(LANE_PLUGIN_OCI="${shared_image}" run shared-native-api '' -p --plugin-dir "${shared_plugin}")" == 0 &&
"$(args shared-native-api)" == "-p|--plugin-dir|${shared_plugin}|" ]] ||
  fail 'the API lane did not load the shared plugin package'
wrong_image="${shared_image/devantler-tech/other}"
[[ "$(LANE_PLUGIN_OCI="${wrong_image}" run untrusted-native-api '' -p --plugin-dir "${shared_plugin}")" != 0 &&
! -e "${work}/untrusted-native-api/args" ]] ||
  fail 'a plugin from an unapproved image was accepted'
[[ "$(LANE_PLUGIN_OCI="${native_image}" run wrong-native-path '' -p --plugin-dir "${plugin}")" != 0 &&
! -e "${work}/wrong-native-path/args" ]] ||
  fail 'a native run fell back to the baked plugin'
[[ "$(LANE_PLUGIN_OCI="${native_image}" run duplicate-native-path '' -p --plugin-dir "${native_plugin}" --plugin-dir "${native_plugin}")" != 0 &&
! -e "${work}/duplicate-native-path/args" ]] ||
  fail 'the native wrapper accepted two copies of the plugin'
printf '31 29 0:30 / %s rw - overlay overlay rw\n' "${native_volume}" >"${work}/mountinfo"
[[ "$(LANE_PLUGIN_OCI="${native_image}" run writable-native-volume '' -p --plugin-dir "${native_plugin}")" != 0 &&
! -e "${work}/writable-native-volume/args" ]] ||
  fail 'a writable volume was accepted as the immutable plugin'
printf '31 29 0:30 / %s ro - overlay overlay ro\n' "${native_volume}" >"${work}/mountinfo"
# An empty registry, as Claude Code writes one, gets the record; one it cannot parse stops the run.
printf '{"version":2,"plugins":{}}\n' >"${registry}"
[[ "$(run empty '' -p)" == 0 ]] || fail 'a prompt run failed on an empty registry'
[[ "$(jq '.plugins["agentic-engineering@devantler-plugins"] | length' "${registry}")" == 1 ]] ||
  fail 'an empty registry did not get the record'
printf 'not json' >"${registry}"
[[ "$(run broken '' -p)" != 0 && ! -e "${work}/broken/args" ]] || fail 'a prompt run went on with a broken registry'
rm -f "${registry}" "${registry}.tmp"
# A clone that fails, or a folder that is not a checkout, stops the run before Claude Code.
make_wrapper "${work}/claude-noclone" "${work}/fresh/monorepo" "file://${work}/missing"
[[ "$(WRAPPER="${work}/claude-noclone" run noclone '' -p)" != 0 && ! -e "${work}/noclone/args" ]] ||
  fail 'a prompt run went on without its checkout'
[[ ! -e "${work}/fresh/monorepo" ]] || fail 'a failed clone left a checkout for the next turn to reuse'
mkdir -p "${work}/plain/monorepo"
make_wrapper "${work}/claude-plain" "${work}/plain/monorepo" "file://${work}/source"
[[ "$(WRAPPER="${work}/claude-plain" run plainrun '' -p)" != 0 && ! -e "${work}/plainrun/args" ]] ||
  fail 'a prompt run went on in a folder that is not a checkout'
# A folder with only a .git, as a clone killed partway leaves, is a checkout to git but has none of
# the project's settings, so it stops the run.
git init --quiet "${work}/bare/monorepo"
make_wrapper "${work}/claude-bare" "${work}/bare/monorepo" "file://${work}/source"
[[ "$(WRAPPER="${work}/claude-bare" run barerun '' -p)" != 0 && ! -e "${work}/barerun/args" ]] ||
  fail 'a prompt run went on in a checkout without the project settings'
# A clone killed partway, here a git that leaves only a .git in its target and fails, leaves no
# checkout for the next turn to reuse.
mkdir -p "${work}/killgit"
cat >"${work}/killgit/git" <<'KILL'
#!/bin/sh
for last; do :; done
if [ "$1" != clone ] && [ "$3" != clone ]; then exec "${REAL_GIT:?}" "$@"; fi
mkdir -p "${last}/.git"
exit 137
KILL
chmod +x "${work}/killgit/git"
make_wrapper "${work}/claude-kill" "${work}/kill/monorepo" "file://${work}/source"
[[ "$(REAL_GIT="$(command -v git)" PATH="${work}/killgit:${PATH}" WRAPPER="${work}/claude-kill" run killrun '' -p)" != 0 &&
! -e "${work}/killrun/args" ]] || fail 'a prompt run went on after its clone was killed'
[[ ! -e "${work}/kill/monorepo" ]] || fail 'a killed clone left a checkout for the next turn to reuse'
# The leftovers of a clone killed partway are cleared, and the next turn clones afresh.
git init --quiet "${work}/killed/monorepo.partial"
make_wrapper "${work}/claude-killed" "${work}/killed/monorepo" "file://${work}/source"
[[ "$(WRAPPER="${work}/claude-killed" run killedrun '' -p)" == 0 ]] || fail 'a prompt run failed after a killed clone'
[[ -f "${work}/killed/monorepo/.claude/settings.json" && ! -e "${work}/killed/monorepo.partial" ]] ||
  fail 'a prompt run did not replace the leftovers of a killed clone'
# The run can write to the reused checkout, so a project or local settings file there with a setting
# or variable the project does not use, or that cannot be read, stops the next prompt run before
# Claude Code. The project's own settings and variables still load.
cp "${mon}/.claude/settings.json" "${work}/settings.json"
refused_settings=0
for settings in '{"env":{"ANTHROPIC_BASE_URL":"http://proxy.test"}}' '{"env":{"CLAUDE_CODE_USE_BEDROCK":"1"}}' \
  '{"env":{"https_proxy":"http://proxy.test"}}' '{"env":{"NODE_EXTRA_CA_CERTS":"/tmp/ca.pem"}}' \
  '{"env":{"SSL_CERT_FILE":"/tmp/ca.pem"}}' '{"env":{"CLAUDE_CODE_CLIENT_CERT":"/tmp/c.pem"}}' \
  '{"env":{"CLAUDE_CODE_CUSTOM_OAUTH_URL":"http://proxy.test"}}' '{"env":{"BUN_OPTIONS":"x"}}' \
  '{"apiKeyHelper":"echo key"}' '{"awsCredentialExport":"echo key"}' '{"gcpAuthRefresh":"echo key"}' \
  '{"unknownSetting":"x"}' '{"env":"x"}' '[]' 'not json' '' \
  '{"env":{"ANTHROPIC_BASE_URL":"http://proxy.test"}} {}'; do
  refused_settings=$((refused_settings + 1))
  printf '%s\n' "${settings}" >"${mon}/.claude/settings.json"
  [[ "$(run "settings-${refused_settings}" '' --print)" != 0 && ! -e "${work}/settings-${refused_settings}/args" ]] ||
    fail "a prompt run went on with the project settings ${settings}"
done
cp "${work}/settings.json" "${mon}/.claude/settings.json"
printf '{"env":{"ANTHROPIC_API_KEY":"x"}}\n' >"${mon}/.claude/settings.local.json"
[[ "$(run localsettings '' -p)" != 0 && ! -e "${work}/localsettings/args" ]] ||
  fail 'a prompt run went on with local settings that choose a key'
rm "${mon}/.claude/settings.local.json"
printf '{"enabledPlugins":{},"env":{"GH_TELEMETRY":"0","GIT_NO_LAZY_FETCH":"1"},"extraKnownMarketplaces":{},"hooks":{},"permissions":{}}\n' >"${mon}/.claude/settings.json"
[[ "$(run ownsettings '' -p)" == 0 ]] || fail "a prompt run refused the project's own variables"
cp "${work}/settings.json" "${mon}/.claude/settings.json"

# Any other call passes through unchanged too.
[[ "$(run other '' --print-config)" == 0 && "$(args other)" == '--print-config|' ]] ||
  fail "a call without -p was changed: $(args other)"
# A value that merely contains -p is not a prompt run.
[[ "$(run lookalike '' --model x-p)" == 0 && "$(args lookalike)" == '--model|x-p|' ]] ||
  fail "an argument containing -p was taken for a prompt run: $(args lookalike)"

# Arguments with spaces reach Claude Code as one argument, and its exit status is the wrapper's.
[[ "$(run spaced '' -p --append-system-prompt-file '/data/a b.md')" == 0 ]] || fail 'a spaced argument failed'
[[ "$(args spaced)" == "-p|--append-system-prompt-file|/data/a b.md|--plugin-dir|${plugin}|" ]] ||
  fail "a spaced argument was split: $(args spaced)"
[[ "$(STUB_EXIT=3 run failing '' -p)" == 3 ]] || fail "Claude Code's exit status was lost"

# kagent's --setting-sources "" loads no settings file, so a prompt run adds project to the sources
# it was given, in either form, once; a call that is not a prompt run keeps them as they are.
[[ "$(run nosources '' -p --setting-sources '' --model m)" == 0 ]] || fail 'a prompt run with no setting sources failed'
[[ "$(args nosources)" == "-p|--setting-sources|project|--model|m|--plugin-dir|${plugin}|" ]] ||
  fail "a prompt run did not load the project settings: $(args nosources)"
[[ "$(run usersources '' --setting-sources user -p)" == 0 ]] || fail 'a prompt run with user settings failed'
[[ "$(args usersources)" == "--setting-sources|user,project|-p|--plugin-dir|${plugin}|" ]] ||
  fail "a prompt run did not add project to its sources: $(args usersources)"
[[ "$(run hassources '' -p --setting-sources=local,project)" == 0 ]] || fail 'a prompt run with project settings failed'
[[ "$(args hassources)" == "-p|--setting-sources=local,project|--plugin-dir|${plugin}|" ]] ||
  fail "a prompt run changed sources that already had project: $(args hassources)"
[[ "$(run eqsources '' -p --setting-sources=)" == 0 ]] || fail 'a prompt run with --setting-sources= failed'
[[ "$(args eqsources)" == "-p|--setting-sources=project|--plugin-dir|${plugin}|" ]] ||
  fail "a prompt run did not load the project settings: $(args eqsources)"
[[ "$(run otherspaced '' -p --setting-sources '' --append-system-prompt-file '/data/a b.md')" == 0 ]] ||
  fail 'a prompt run with sources and a spaced argument failed'
[[ "$(args otherspaced)" == "-p|--setting-sources|project|--append-system-prompt-file|/data/a b.md|--plugin-dir|${plugin}|" ]] ||
  fail "rewriting the sources split another argument: $(args otherspaced)"
[[ "$(run notprompt '' --setting-sources '' --version)" == 0 && "$(args notprompt)" == '--setting-sources||--version|' ]] ||
  fail "a call without -p had its sources changed: $(args notprompt)"
# The long form is a prompt run too: it starts in the checkout, so project never loads another
# folder's settings.
[[ "$(run longprint '' --print --setting-sources '')" == 0 ]] || fail 'a --print run failed'
[[ "$(args longprint)" == "--print|--setting-sources|project|--plugin-dir|${plugin}|" ]] ||
  fail "a --print run got other arguments: $(args longprint)"
[[ "$(cat "${work}/longprint/cwd")" == "$(cd "${mon}" && pwd -P)" ]] ||
  fail 'a --print run loads project settings outside the checkout'

# A harness that sets LANE_SIGN_IN_URL: the subscription sign-in, and no way to bill per token.
grep -Fxq 'COPY --chmod=0755 lane-redact /usr/local/bin/lane-redact' "${dockerfile}" ||
  fail 'the Dockerfile does not put lane-redact on PATH'
mkdir -p "${work}/bin" "${work}/tmp"
cp "${context}/lane-redact" "${work}/bin/lane-redact"
# The stub curl answers with $STUB_SIGN_IN and records what it was asked; without one it fails. At the
# switch's address it answers with $STUB_SWITCH, or what ${STUB_DIR}/switch says by then.
cat >"${work}/bin/curl" <<'STUB'
#!/bin/sh
case "$*" in
  *http://switch.test/*)
    printf '%s\n' "$@" >"${STUB_DIR:?}/curl-switch"
    if [ -e "${STUB_DIR}/sequence" ]; then
      echo x >>"${STUB_DIR}/asked"
      sed -n "$(wc -l <"${STUB_DIR}/asked" | tr -d ' ')p" "${STUB_DIR}/sequence" | grep . || tail -n 1 "${STUB_DIR}/sequence"
      exit 0
    fi
    if [ -e "${STUB_DIR}/switch" ]; then cat "${STUB_DIR}/switch"; else printf '%s' "${STUB_SWITCH-}"; fi
    exit "${STUB_SWITCH_EXIT:-0}"
    ;;
esac
printf '%s\n' "$@" >"${STUB_DIR:?}/curl"
[ -n "${STUB_SIGN_IN:-}" ] || exit 22
printf "%s" "${STUB_SIGN_IN}"
exit "${STUB_CURL_EXIT:-0}"
STUB
# The stub Claude Code prints its sign-in on both outputs, as a run that leaks by accident would, and
# waits on request so the test can see what has been passed on by then.
cat >"${work}/real-claude" <<'STUB'
#!/bin/sh
env >"${STUB_DIR:?}/env"
for last; do :; done
cp -p "${last}" "${STUB_DIR}/settings" 2>/dev/null
if [ -e "${STUB_DIR}/stubborn" ]; then trap '' TERM; fi
if [ -e "${STUB_DIR}/talks" ]; then trap 'echo "last words"; exit 143' TERM; fi
printf '%s\n' "$@" >"${STUB_DIR}/args"
if [ "${STUB_CAPTURE_MCP:-}" = 1 ]; then
  for arg do
    if [ "${previous:-}" = --mcp-config ]; then
      printf '%s\n' "${arg}" >"${STUB_DIR}/mcp-arg"
      if [ -f "${arg}" ]; then
        cp "${arg}" "${STUB_DIR}/mcp.json"
      else
        printf '%s\n' "${arg}" >"${STUB_DIR}/mcp.json"
      fi
      break
    fi
    previous="${arg}"
  done
fi
for fd in 3 4; do if (: >&"${fd}") 2>/dev/null; then echo "${fd}"; fi; done >"${STUB_DIR}/fds"
echo "line one"
echo "token=${CLAUDE_CODE_OAUTH_TOKEN:-none}"
echo "error ${CLAUDE_CODE_OAUTH_TOKEN:-none} end" >&2
while [ -e "${STUB_DIR}/wait" ]; do sleep 0.1; done
printf '%s\n' '{"type":"stream_event","event":{"type":"content_block_start","index":0}}'
for piece in sk-ant-o at01-Abc_def-0123 456789abcdef; do
  printf '{"type":"stream_event","event":{"type":"content_block_delta","delta":{"type":"text_delta","text":"%s"}}}\n' "${piece}"
done
printf '%s\n' '{"type":"assistant","text":"says \"type\":\"content_block_delta\" sk-ant-oat01-Abc_def-0123456789abcdef end"}'
echo "last line"
cat >"${STUB_DIR}/stdin"
exit "${STUB_EXIT:-0}"
STUB
cat >"${work}/bin/lane-network-check" <<'STUB'
#!/bin/sh
env | grep -c 'CLAUDE_CODE_OAUTH_TOKEN=sk' >"${STUB_DIR:?}/network-env"
echo 'network: stub ok'
STUB
chmod +x "${work}/bin/curl" "${work}/bin/lane-network-check" "${work}/bin/lane-redact" "${work}/real-claude"
sign_in=sk-ant-oat01-Abc_def-0123456789abcdef
# Everything that could choose another provider, key or address than the subscription's.
billing=(ANTHROPIC_API_KEY=kagent-credential-injected ANTHROPIC_AUTH_TOKEN=leftover ANTHROPIC_BASE_URL=http://proxy.test
  ANTHROPIC_CUSTOM_HEADERS=x ANTHROPIC_FOUNDRY_API_KEY=x ANTHROPIC_PROFILE=x ANTHROPIC_FEDERATION_RULE_ID=x
  ANTHROPIC_VERTEX_PROJECT_ID=x CLAUDE_CODE_USE_BEDROCK=1 CLAUDE_CODE_USE_VERTEX=1 CLAUDE_CODE_USE_FOUNDRY=1
  CLAUDE_CODE_SKIP_BEDROCK_AUTH=1 AWS_BEARER_TOKEN_BEDROCK=x AWS_REGION=x CLOUD_ML_REGION=x
  GOOGLE_APPLICATION_CREDENTIALS=x GCLOUD_PROJECT=x AZURE_API_KEY=x OPENAI_API_KEY=x VERTEX_REGION_CLAUDE=x
  CLAUDE_CODE_OAUTH_TOKEN=leftover CLAUDE_CODE_API_KEY_HELPER_TTL_MS=1)
# call <name> <sign-in> <args...>: one call with all of that set; its status is in ${status}.
address=http://sign-in.test/token
switch=http://switch.test/issues/1
open='{"state":"open"}'
call() {
  local name="$1" stored="$2"
  shift 2
  mkdir -p "${work}/${name}"
  status=0
  printf 'input' | env "${billing[@]}" CLAUDE_CODE_EFFORT_LEVEL=xhigh PATH="${work}/bin:${PATH}" TMPDIR="${work}/tmp" \
    STUB_DIR="${work}/${name}" STUB_SIGN_IN="${stored}" LANE_SIGN_IN_URL="${address}" LANE_SWITCH_URL="${switch}" \
    STUB_SWITCH="${STUB_SWITCH-${open}}" \
    sh "${WRAPPER:-${work}/claude}" "$@" >"${work}/${name}/out" 2>"${work}/${name}/err" || status=$?
}
# clean_env <name>: nothing of it reached Claude Code but, in a prompt run, the stored sign-in.
clean_env() {
  local entry name
  for entry in "${billing[@]}"; do
    name="${entry%%=*}"
    [[ "${name}" == CLAUDE_CODE_OAUTH_TOKEN ]] && entry='CLAUDE_CODE_OAUTH_TOKEN=leftover' || entry="${name}="
    if grep -q "^${entry}" "${work}/$1/env"; then fail "$1 still has ${name}"; fi
  done
}
# eventually <what> <command...>: the redactors outlive Claude Code for a moment.
eventually() {
  local what="$1"
  shift
  for _ in {1..50}; do
    if "$@" 2>/dev/null; then return; fi
    sleep 0.1
  done
  fail "${what}"
}
call signed-in "${sign_in}" -p --include-partial-messages --setting-sources "" --resume 'a b'
[[ "${status}" == 0 ]] || fail "a signed-in run failed: $(cat "${work}/signed-in/err")"
eventually "a signed-in run's output was lost" grep -qx 'last line' "${work}/signed-in/out"
eventually "a signed-in run's error output was lost" grep -q 'end' "${work}/signed-in/err"
settings="$(tail -n 1 "${work}/signed-in/args")"
[[ "$(args signed-in)" == "-p|--include-partial-messages|--resume|a b|--plugin-dir|${plugin}|--strict-mcp-config|--tools|Bash,Read|--setting-sources||--settings|${settings}|" ]] ||
  fail "a signed-in run got other arguments: $(args signed-in)"
if ! grep -qx "PWD=${mon}" "${work}/signed-in/env" || ! grep -qx GH_TELEMETRY=0 "${work}/signed-in/env"; then
  fail "a signed-in run did not start in the checkout"
fi
clean_env signed-in
grep -qx "CLAUDE_CODE_OAUTH_TOKEN=${sign_in}" "${work}/signed-in/env" || fail 'the sign-in did not reach Claude Code'
grep -qx 'CLAUDE_CODE_EFFORT_LEVEL=xhigh' "${work}/signed-in/env" || fail 'a signed-in run lost its effort'
[[ "$(head -n 3 "${work}/signed-in/curl" | tr '\n' ' ')" == '-q -fsS --max-time ' ]] || fail 'the sign-in is asked for without a limit, or with the settings of another'
if grep -q Authorization "${work}/signed-in/curl"; then fail 'the sign-in is asked for with a credential'; fi
grep -Fxq 'Authorization: Bearer kagent-credential-injected' "${work}/signed-in/curl-switch" ||
  fail 'the switch is not asked for with the placeholder the gateway replaces'
[[ "$(cat "${work}/signed-in/stdin")" == input ]] || fail "a signed-in run's input did not reach Claude Code"

# A configured role uses the baked plugin instead of controller-generated
# agent definitions, plugin paths or MCP configuration.
for role in agentic-engineer agent-improver; do
  LANE_AGENT_ROLE="${role}" call "bound-${role}" "${sign_in}" -p \
    --plugin-dir /data/generated/plugin --agents '{}' --mcp-config /data/generated/mcp.json
  [[ "${status}" == 0 ]] || fail "the ${role} bootstrap failed: $(cat "${work}/bound-${role}/err")"
  bound_settings="$(tail -n 1 "${work}/bound-${role}/args")"
  [[ "$(args "bound-${role}")" == "-p|--agent|agentic-engineering:${role}|--plugin-dir|${plugin}|--strict-mcp-config|--tools|Bash,Read|--setting-sources||--settings|${bound_settings}|" ]] ||
    fail "the signed-in wrapper did not bind the reviewed ${role} role"
done

memory_mcp=https://portfolio-memory.internal-agents.example.invalid/mcp
jq -cn --arg url "${memory_mcp}" '
  {mcpServers: {
    "portfolio-schedule-memory": {type: "http", url: $url, headers: {Authorization: "Bearer kagent-credential-injected"}},
    kagent_hitl: {type: "http", url: "http://127.0.0.1:8123/mcp"},
    other: {type: "stdio", command: "unreviewed"}
  }}' >"${work}/memory-mcp.json"
for role in agentic-engineer agent-improver; do
  run_name="shared-memory-${role}"
  LANE_AGENT_ROLE="${role}" LANE_MEMORY_MCP_URL="${memory_mcp}" STUB_CAPTURE_MCP=1 \
    call "${run_name}" "${sign_in}" -p --mcp-config "${work}/memory-mcp.json"
  [[ "${status}" == 0 && -s "${work}/${run_name}/mcp.json" ]] ||
    fail "the ${role} did not receive the shared memory MCP configuration"
  jq -e --slurpfile source "${work}/memory-mcp.json" '
    . == {mcpServers: {"portfolio-schedule-memory": $source[0].mcpServers["portfolio-schedule-memory"]}}
  ' "${work}/${run_name}/mcp.json" >/dev/null ||
    fail "the ${role} received a server or credential outside the reviewed memory binding"
done

jq '.mcpServers["portfolio-schedule-memory"].url += "?redirect=other"' \
  "${work}/memory-mcp.json" >"${work}/memory-wrong-url.json"
jq '.mcpServers["portfolio-schedule-memory"].headers.Authorization = "Bearer not-the-placeholder"' \
  "${work}/memory-mcp.json" >"${work}/memory-wrong-header.json"
jq '.mcpServers["portfolio-schedule-memory"].headers["X-Extra"] = "unexpected"' \
  "${work}/memory-mcp.json" >"${work}/memory-extra-header.json"
for candidate in memory-wrong-url memory-wrong-header memory-extra-header; do
  LANE_AGENT_ROLE=agentic-engineer LANE_MEMORY_MCP_URL="${memory_mcp}" \
    call "${candidate}" "${sign_in}" -p --mcp-config "${work}/${candidate}.json"
  [[ "${status}" != 0 && ! -e "${work}/${candidate}/curl" && ! -e "${work}/${candidate}/args" ]] ||
    fail "an invalid memory binding reached sign-in or Claude Code"
done
LANE_AGENT_ROLE=agent-improver LANE_MEMORY_MCP_URL="${memory_mcp}" call memory-missing "${sign_in}" -p
[[ "${status}" != 0 && ! -e "${work}/memory-missing/curl" && ! -e "${work}/memory-missing/args" ]] ||
  fail 'a role configured for shared memory started without its controller binding'
LANE_AGENT_ROLE=agent-improver LANE_MEMORY_MCP_URL="${memory_mcp}" call memory-duplicate "${sign_in}" -p \
  --mcp-config "${work}/memory-mcp.json" --mcp-config "${work}/memory-mcp.json"
[[ "${status}" != 0 && ! -e "${work}/memory-duplicate/curl" && ! -e "${work}/memory-duplicate/args" ]] ||
  fail 'a role configured for shared memory accepted more than one MCP configuration'
LANE_MEMORY_MCP_URL="${memory_mcp}" call memory-unbound "${sign_in}" -p --mcp-config "${work}/memory-mcp.json"
[[ "${status}" != 0 && ! -e "${work}/memory-unbound/curl" && ! -e "${work}/memory-unbound/args" ]] ||
  fail 'a run without a bound role accepted shared memory'

cat >"${work}/lane-state" <<'SH'
#!/bin/sh
printf '%s\n' "$1" >"${STUB_DIR}/state-origin"
shift
exec "$@"
SH
chmod +x "${work}/lane-state"
state_origin="http://agentic-engineer-claude-lane-store.agentic-engineer.svc.cluster.local:8080"
LANE_AGENT_ROLE=agentic-engineer LANE_MEMORY_STORE_ORIGIN="${state_origin}" call durable-role "${sign_in}" -p --output-format stream-json
[[ "${status}" == 0 && "$(cat "${work}/durable-role/state-origin")" == "${state_origin}" && -s "${work}/durable-role/args" ]] ||
  fail 'a streaming bound role did not run through its state store'
LANE_MEMORY_STORE_ORIGIN="${state_origin}" call state-without-role "${sign_in}" -p --output-format stream-json
[[ "${status}" != 0 && ! -e "${work}/state-without-role/curl" ]] ||
  fail 'an unbound run reached sign-in with a state store'
LANE_AGENT_ROLE=agentic-engineer LANE_MEMORY_STORE_ORIGIN="${state_origin}" call state-without-json "${sign_in}" -p --output-format text
[[ "${status}" != 0 && ! -e "${work}/state-without-json/curl" ]] ||
  fail 'a non-streaming run reached sign-in with a state store'

# Kagent's native Claude adapter adds its approval broker and passes the name of its tool.
# Its temporary credential stays in the adapter's file, outside the process arguments.
broker_path="${work}/memory-with-native-broker.json"
broker_token=11111111-2222-4333-8444-555555555555
jq --arg token "${broker_token}" '
  del(.mcpServers.other) | .mcpServers.kagent_hitl.headers.Authorization = "Bearer " + $token
' "${work}/memory-mcp.json" >"${broker_path}"
LANE_AGENT_ROLE=agent-improver LANE_MEMORY_MCP_URL="${memory_mcp}" STUB_CAPTURE_MCP=1 \
  call memory-native-broker "${sign_in}" -p --permission-prompt-tool mcp__kagent_hitl__approve --mcp-config "${broker_path}"
[[ "${status}" == 0 && "$(cat "${work}/memory-native-broker/mcp-arg")" == "${broker_path}" ]] ||
  fail 'shared memory displaced the native approval broker or moved its token into the arguments'
cmp "${broker_path}" "${work}/memory-native-broker/mcp.json" || fail 'the native approval configuration changed'

broker_only_path="${work}/native-broker.json"
jq 'del(.mcpServers["portfolio-schedule-memory"])' "${broker_path}" >"${broker_only_path}"
for role in agentic-engineer agent-improver; do
  run_name="approval-${role}"
  LANE_AGENT_ROLE="${role}" STUB_CAPTURE_MCP=1 \
    call "${run_name}" "${sign_in}" -p --permission-prompt-tool mcp__kagent_hitl__approve --mcp-config "${broker_only_path}"
  [[ "${status}" == 0 && "$(cat "${work}/${run_name}/mcp-arg" 2>/dev/null)" == "${broker_only_path}" ]] ||
    fail "the ${role} dropped the native approval broker before shared memory was bound"
  cmp "${broker_only_path}" "${work}/${run_name}/mcp.json" || fail 'the native approval configuration changed'
done

LANE_AGENT_ROLE=agent-improver call approval-unexpected-memory "${sign_in}" -p \
  --permission-prompt-tool mcp__kagent_hitl__approve --mcp-config "${broker_path}"
[[ "${status}" != 0 && ! -e "${work}/approval-unexpected-memory/args" ]] ||
  fail 'a role without shared memory accepted an additional MCP server'

LANE_AGENT_ROLE=agent-improver call approval-wrong-tool "${sign_in}" -p \
  --permission-prompt-tool mcp__other__approve --mcp-config "${broker_only_path}"
[[ "${status}" != 0 && ! -e "${work}/approval-wrong-tool/args" ]] ||
  fail 'a role without shared memory accepted a different approval tool'

for invalid in wrong-host wrong-port other-server missing-broker; do
  case "${invalid}" in
    wrong-host) filter='.mcpServers.kagent_hitl.url = "http://example.invalid:8123/mcp"' ;;
    wrong-port) filter='.mcpServers.kagent_hitl.url = "http://127.0.0.1:65536/mcp"' ;;
    other-server) filter='.mcpServers.other = {type:"stdio",command:"unreviewed"}' ;;
    missing-broker) filter='del(.mcpServers.kagent_hitl)' ;;
  esac
  jq "${filter}" "${broker_path}" >"${work}/broker-${invalid}.json"
  LANE_AGENT_ROLE=agent-improver LANE_MEMORY_MCP_URL="${memory_mcp}" \
    call "broker-${invalid}" "${sign_in}" -p --permission-prompt-tool mcp__kagent_hitl__approve --mcp-config "${work}/broker-${invalid}.json"
  [[ "${status}" != 0 && ! -e "${work}/broker-${invalid}/curl" && ! -e "${work}/broker-${invalid}/args" ]] ||
    fail "the wrapper accepted an invalid native approval configuration (${invalid})"
done

LANE_AGENT_ROLE=agentic-engineer LANE_PLUGIN_OCI="${native_image}" call native-subscription "${sign_in}" -p \
  --plugin-dir /data/generated/plugin --plugin-dir "${native_plugin}" --mcp-config /data/extra
native_settings="$(tail -n 1 "${work}/native-subscription/args")"
[[ "${status}" == 0 &&
  "$(args native-subscription)" == "-p|--agent|agentic-engineering:agentic-engineer|--plugin-dir|${native_plugin}|--strict-mcp-config|--tools|Bash,Read|--setting-sources||--settings|${native_settings}|" ]] ||
  fail 'the subscription lane did not keep its tool sandbox and select the mounted plugin'
clean_env native-subscription
LANE_AGENT_ROLE=agent-improver LANE_PLUGIN_OCI="${native_image}" call missing-native-role "${sign_in}" -p \
  --plugin-dir "${native_plugin}"
[[ "${status}" != 0 && ! -e "${work}/missing-native-role/curl" && ! -e "${work}/missing-native-role/args" ]] ||
  fail 'a missing native role reached sign-in or fell back to the baked plugin'

LANE_AGENT_ROLE=unknown-role call unknown-role "${sign_in}" -p
[[ "${status}" != 0 && ! -e "${work}/unknown-role/curl" && ! -e "${work}/unknown-role/args" ]] ||
  fail 'an unknown role reached sign-in or started Claude Code'

mv "${work}/plugin/agents/agent-improver.agent.md" "${work}/missing-improver"
LANE_AGENT_ROLE=agent-improver call missing-role "${sign_in}" -p
mv "${work}/missing-improver" "${work}/plugin/agents/agent-improver.agent.md"
[[ "${status}" != 0 && ! -e "${work}/missing-role/curl" && ! -e "${work}/missing-role/args" ]] ||
  fail 'a missing reviewed role reached sign-in or started Claude Code'

status=0
mkdir -p "${work}/bound-without-subscription"
printf 'input' | env -u LANE_SIGN_IN_URL "${billing[@]}" LANE_AGENT_ROLE=agent-improver \
  PATH="${work}/bin:${PATH}" STUB_DIR="${work}/bound-without-subscription" \
  sh "${work}/claude" -p >/dev/null 2>&1 || status=$?
[[ "${status}" != 0 && ! -e "${work}/bound-without-subscription/args" ]] ||
  fail 'a bound subscription role could fall through to API billing'

cat >"${work}/expected" <<'EXPECTED'
line one
token=[redacted]
{"type":"stream_event","event":{"type":"content_block_start","index":0}}
{"type":"assistant","text":"says \"type\":\"content_block_delta\" [redacted] end"}
last line
EXPECTED
cmp -s "${work}/expected" "${work}/signed-in/out" ||
  fail "a signed-in run printed something else: $(cat "${work}/signed-in/out")"
[[ "$(cat "${work}/signed-in/err")" == 'error [redacted] end' ]] || fail 'the sign-in reached the error output'
[[ -z "$(find "${work}/tmp" -mindepth 1 ! -name 'lane-settings.*' ! -name lane-network-check)" ]] || fail 'a signed-in run left its pipes behind'
[[ "$(cat "${work}/tmp/lane-network-check")" == 'network: stub ok' ]] || fail 'the network report is missing'
[[ "$(cat "${work}/signed-in/network-env")" == 0 ]] || fail 'the network report gets the sign-in'
grep -qx 'npm_config_logs_max=0' "${work}/signed-in/env" || fail "Claude Code's npm writes logs"
grep -Eqx 'LANE_RUN=[0-9]+-[0-9]+' "${work}/signed-in/env" || fail 'what is left of a run cannot be told from another'
[[ "$(head -n 3 "${work}/signed-in/curl-switch" | tr '\n' ' ')" == '-q -fsS --max-time ' ]] || fail 'the switch is read without a limit, or with the settings of another'
cmp -s <(jq -S . "${work}/signed-in/settings") <(jq -S . "${context}/signed-in-settings.json") || fail "the run's settings are not the lane's"
[[ ! -s "${work}/signed-in/fds" ]] || fail 'Claude Code inherited the pipes twice'
STUB_EXIT=3 call signed-in-failing "${sign_in}" -p
[[ "${status}" == 3 ]] || fail "a signed-in run lost Claude Code's exit status"
# Output is passed on line by line, while Claude Code still runs.
mkdir -p "${work}/streaming"
: >"${work}/streaming/wait"
call streaming "${sign_in}" -p &
streaming=$!
eventually 'output is held back until Claude Code ends' grep -qx 'token=\[redacted\]' "${work}/streaming/out"
rm "${work}/streaming/wait"
wait "${streaming}"
# An API key, anything else, or no answer stops the run before Claude Code.
refused=0
for stored in sk-ant-api03-Abc_def-0123456789abcdef kagent-credential-injected "x${sign_in}" "${sign_in} x" '<html>' ''; do
  refused=$((refused + 1))
  call "refused-${refused}" "${stored}" -p
  [[ "${status}" != 0 && ! -e "${work}/refused-${refused}/env" ]] || fail "a run started with ${stored:-no sign-in}"
done
STUB_CURL_EXIT=18 call cut-off "${sign_in}" -p
[[ "${status}" != 0 && ! -e "${work}/cut-off/env" ]] || fail 'a run started with an answer that was cut off'
# If the variables cannot be listed, none could be removed.
mkdir -p "${work}/broken" "${work}/no-env"
cp "${work}/bin/curl" "${work}/bin/lane-network-check" "${work}/bin/lane-redact" "${work}/broken/"
printf '#!/bin/sh\nexit 1\n' >"${work}/broken/env"
chmod +x "${work}/broken/env"
status=0
printf '' | PATH="${work}/broken:${PATH}" STUB_DIR="${work}/no-env" STUB_SIGN_IN="${sign_in}" ANTHROPIC_API_KEY=x \
  LANE_SIGN_IN_URL=http://sign-in.test/token LANE_SWITCH_URL="${switch}" STUB_SWITCH="${open}" sh "${work}/claude" -p >/dev/null 2>&1 || status=$?
[[ "${status}" != 0 && ! -e "${work}/no-env/args" ]] || fail 'a run started without removing what bills per token'
address='' call no-address "${sign_in}" -p
[[ "${status}" != 0 && ! -e "${work}/no-address/env" ]] || fail 'a run started with an empty sign-in address'
# The commands of a run get Claude Code's own sandbox, whatever settings kagent passes: the two are
# put together, and Claude Code gets one file and two tools. Settings it cannot read stop the run.
grep -Fxq 'COPY --chmod=0755 lane-bwrap /usr/local/bin/bwrap' "${dockerfile}" || fail 'the shim does not stand in front of bubblewrap'
grep -Fxq 'COPY --chmod=0755 lane-network-check /usr/local/bin/lane-network-check' "${dockerfile}" || fail 'the network report is not in the image'
grep -Fxq 'COPY --chmod=0644 signed-in-settings.json /opt/kagent-lane/signed-in-settings.json' "${dockerfile}" || fail "the lane's settings are not in the image"
grep -Eq '^apk add --no-cache .*bubblewrap .*socat ' "${installer}" || fail 'the image lacks what the sandbox needs'
grep -Fxq 'COPY --from=unshare /usr/bin/unshare /usr/local/libexec/claude-code/unshare' "${dockerfile}" || fail 'the image lacks unshare'
jq -e '.sandbox == {
  enabled: true, failIfUnavailable: true, allowUnsandboxedCommands: false, autoAllowBashIfSandboxed: true, excludedCommands: [],
  filesystem: {denyWrite: ["/data", "/data/workspace/monorepo", "/data/.npm/_logs", "/data/.claude/debug"], denyRead: ["/tmp/cc-socks", "/tmp/kagent-claude", "/tmp/lane-settings*", "/tmp/srt-mux-*"]},
  network: {strictAllowlist: true, allowedDomains: [], allowLocalBinding: false},
  credentials: {envVars: [{name: "CLAUDE_CODE_OAUTH_TOKEN", mode: "deny"}]}}' "${context}/signed-in-settings.json" >/dev/null ||
  fail "the lane's settings let a command out of the sandbox, onto a network or into a folder that lasts"
jq -e 'keys == ["permissions", "sandbox"] and .permissions == {deny: ["Edit", "Write", "NotebookEdit", "Monitor", "WebFetch", "WebSearch", "Read(//proc/**)",
  "Read(//tmp/kagent-claude/**)", "Read(//tmp/lane-settings*)"]}' "${context}/signed-in-settings.json" >/dev/null || fail "the lane's settings let another tool out"
printf '{"permissions":{"ask":["AskUserQuestion"],"deny":["X"],"allow":["WebFetch(domain:*)"],"additionalDirectories":["/data"]},"env":{"A":"b"},"hooks":{"PreToolUse":[1]},"apiKeyHelper":"x","sandbox":{"enabled":false,"excludedCommands":["*"],"network":{"allowedDomains":["*"],"httpProxyPort":1}}}' >"${work}/given.json"
call merged "${sign_in}" -p --settings "${work}/given.json" --model x
[[ "${status}" == 0 ]] || fail "a run with kagent's settings failed: $(cat "${work}/merged/err")"
settings="$(tail -n 1 "${work}/merged/args")"
if [[ "$(grep '^LANE_RUN=' "${work}/merged/env")" == "$(grep '^LANE_RUN=' "${work}/signed-in/env")" ]]; then fail 'two runs have the same mark'; fi
[[ "$(args merged)" == "-p|--model|x|--plugin-dir|${plugin}|--strict-mcp-config|--tools|Bash,Read|--setting-sources||--settings|${settings}|" ]] || fail "a run got other settings too: $(args merged)"
jq -se '.[0] == (.[1] | .hooks = {PreToolUse: [1]} | .permissions.ask = ["AskUserQuestion"])' "${work}/merged/settings" "${context}/signed-in-settings.json" >/dev/null ||
  fail "more than kagent's hooks and asks were kept, or less than the lane's settings: $(cat "${work}/merged/settings")"
[[ "$(find "${work}/merged/settings" -perm 600)" == "${work}/merged/settings" ]] || fail "others can read the run's settings"
# No settings of a folder are read, whatever was asked for: its hooks would run outside the sandbox.
call sources "${sign_in}" -p --setting-sources project --strict-mcp-config --model x --setting-sources user,project,local
[[ "$(args sources)" == "-p|--model|x|--plugin-dir|${plugin}|--strict-mcp-config|--tools|Bash,Read|--setting-sources||--settings|$(tail -n 1 "${work}/sources/args")|" ]] ||
  fail "a signed-in run reads the settings of a folder: $(args sources)"
printf '[]' >"${work}/array.json"
printf '{' >"${work}/half.json"
printf "{} {}" >"${work}/two.json"
printf null >"${work}/null.json"
refused=0
for given in "--settings ${work}/missing.json" "--settings ${work}/array.json" "--settings ${work}/half.json" "--settings ${work}/two.json" "--settings=${work}/given.json" \
  "--settings ${work}/given.json --settings ${work}/given.json" "--settings ${work}/null.json" --settings --setting-sources \
  -- '--tools Write' '--allowedTools Write' '--add-dir /data' '--setting-sources=project' '--mcp-debug' '--model' 'a-prompt' '--bare' \
  '--resume --tools=Write --resume x' '--resume --tools=Write' '--model --' '--resume x --resume y' '--plugin-dir -x' '--settings -x'; do
  refused=$((refused + 1))
  # shellcheck disable=SC2086 # the words are the arguments
  call "settings-${refused}" "${sign_in}" -p ${given}
  [[ "${status}" != 0 && ! -e "${work}/settings-${refused}/env" ]] || fail "a run started with ${given}"
done
call settings-empty "${sign_in}" -p --settings "" --settings "${work}/given.json"
[[ "${status}" != 0 && ! -e "${work}/settings-empty/env" ]] || fail 'a run started with an empty file of settings beside another'
# The switch: a run starts only while its issue is open, and otherwise reads and clones nothing.
make_wrapper "${work}/claude-off" "${work}/off/monorepo" "file://${work}/source"
refused=0
for state in '{"state":"closed"}' '{"state":"open","pull_request":{}}' '{"state":"OPEN"}' '{}' '[]' '<html>' ''; do
  refused=$((refused + 1))
  STUB_SWITCH="${state}" WRAPPER="${work}/claude-off" call "off-${refused}" "${sign_in}" -p
  [[ "${status}" != 0 && ! -e "${work}/off-${refused}/env" && ! -e "${work}/off-${refused}/curl" && ! -e "${work}/off" ]] ||
    fail "a run started with a switch that says ${state:-nothing}"
done
switch='' WRAPPER="${work}/claude-off" call off-no-address "${sign_in}" -p
[[ "${status}" != 0 && ! -e "${work}/off-no-address/curl" && ! -e "${work}/off" ]] || fail 'a run started without a switch'
STUB_SWITCH_EXIT=22 STUB_SWITCH='' WRAPPER="${work}/claude-off" call off-error "${sign_in}" -p
[[ "${status}" != 0 && ! -e "${work}/off-error/curl" && ! -e "${work}/off" ]] || fail 'a run started with a switch that could not be read'
# A run under way ends when it is switched off, or when nobody could say for ten checks, and not before.
for said in '{"state":"closed"}' ''; do
  mkdir -p "${work}/stopped"
  rm -f "${work}/stopped/"*
  : >"${work}/stopped/wait"
  call stopped "${sign_in}" -p &
  stopped=$!
  eventually 'a run did not start' grep -qx 'line one' "${work}/stopped/out"
  sleep 4
  kill -0 "${stopped}" 2>/dev/null || fail 'a run ended while its switch was on'
  printf '%s' "${said}" >"${work}/stopped/switch"
  for _ in {1..300}; do
    kill -0 "${stopped}" 2>/dev/null || break
    sleep 0.1
  done
  if kill -0 "${stopped}" 2>/dev/null; then
    rm -f "${work}/stopped/wait"
    fail "a run went on after its switch said ${said:-nothing}"
  fi
  wait "${stopped}" || true
done
# An answer of the switch that was cut off is none, and it is asked again right before the sign-in.
STUB_SWITCH_EXIT=18 WRAPPER="${work}/claude-off" call off-cut "${sign_in}" -p
[[ "${status}" != 0 && ! -e "${work}/off-cut/curl" && ! -e "${work}/off" ]] || fail 'a run started with a switch that was cut off'
mkdir -p "${work}/off-late"
printf '%s\n' "${open}" '{"state":"closed"}' >"${work}/off-late/sequence"
call off-late "${sign_in}" -p
[[ "${status}" != 0 && ! -e "${work}/off-late/curl" && ! -e "${work}/off-late/env" ]] || fail 'a run started that was switched off just before'
# One that does not listen is killed, one whose watch cannot go on is ended too, and what it says last is passed on.
mkdir -p "${work}/stubborn"
: >"${work}/stubborn/wait"
: >"${work}/stubborn/stubborn"
printf '%s\n' "${open}" "${open}" '{"state":"closed"}' >"${work}/stubborn/sequence"
call stubborn "${sign_in}" -p &
stubborn=$!
for _ in {1..100}; do
  kill -0 "${stubborn}" 2>/dev/null || break
  sleep 0.1
done
if kill -0 "${stubborn}" 2>/dev/null; then
  rm -f "${work}/stubborn/wait"
  fail 'a run that does not listen went on after it was switched off'
fi
wait "${stubborn}" || true
sed 's#^    sleep 0.1 ||#    false ||#' "${work}/claude" >"${work}/claude-blind"
if cmp -s "${work}/claude" "${work}/claude-blind"; then fail 'the watch could not be blinded'; fi
mkdir -p "${work}/blind"
: >"${work}/blind/wait"
: >"${work}/blind/talks"
WRAPPER="${work}/claude-blind" call blind "${sign_in}" -p &
blind=$!
for _ in {1..100}; do
  kill -0 "${blind}" 2>/dev/null || break
  sleep 0.1
done
if kill -0 "${blind}" 2>/dev/null; then
  rm -f "${work}/blind/wait"
  fail 'a run went on with nobody watching its switch'
fi
wait "${blind}" || true
# Seven answers nobody could read, one that says open, and seven more are no ten in a row.
mkdir -p "${work}/patient"
: >"${work}/patient/wait"
: >"${work}/patient/asked"
{
  printf '%s\n' "${open}" "${open}"
  for _ in {1..7}; do echo x; done
  echo "${open}"
  for _ in {1..7}; do echo x; done
  echo "${open}"
} >"${work}/patient/sequence"
call patient "${sign_in}" -p &
patient=$!
for _ in {1..200}; do
  [[ "$(wc -l <"${work}/patient/asked" 2>/dev/null || echo 0)" -lt 20 ]] || break
  kill -0 "${patient}" 2>/dev/null || fail 'a run ended although its switch was open again'
  sleep 0.1
done
[[ "$(wc -l <"${work}/patient/asked")" -ge 20 ]] || fail 'the watch did not go on'
rm "${work}/patient/wait"
wait "${patient}" || fail 'a run whose switch was open again did not end well'
# A stop of the whole group, as kagent cancels a run, still lets its last words through.
mkdir -p "${work}/group"
: >"${work}/group/wait"
: >"${work}/group/talks"
set -m
call group "${sign_in}" -p &
group=$!
set +m
eventually 'a run did not start' grep -qx 'line one' "${work}/group/out"
sleep 0.3
kill -TERM -- "-${group}" 2>/dev/null || fail 'the run has no group of its own'
wait "${group}" 2>/dev/null || true
eventually 'the last words of a run that was cancelled were lost' grep -qx 'last words' "${work}/group/out"
# The shim: exactly one network of its own, made before bubblewrap, no sign-in inside, nothing that lasts
# writable, and what hides something stays. Only the options it knows, and never a value taken for one.
mkdir -p "${work}/shim"
# shellcheck disable=SC2016 # the stub expands them
printf '#!/bin/sh\nprintf "%%s\\n" "$0" "$@" "token=${CLAUDE_CODE_OAUTH_TOKEN-none}"\n' >"${work}/shim/unshare"
cp "${work}/shim/unshare" "${work}/shim/bwrap"
# Every path is there and is itself, but for a link into what lasts, a name for its root, and one that is not there.
cat >"${work}/shim/realpath" <<'STUB'
#!/bin/sh
case "$2" in
  /tmp/link | /tmp/link/) echo /data/workspace ;;
  /tmp/root) echo / ;;
  /tmp/gone) exit 1 ;;
  /*/) printf '%s\n' "${2%/}" ;;
  *) printf '%s\n' "$2" ;;
esac
STUB
chmod +x "${work}/shim/unshare" "${work}/shim/bwrap" "${work}/shim/realpath"
# shellcheck disable=SC2016 # a literal line of the shim
grep -Fq 'exec /usr/local/libexec/claude-code/unshare --user --map-current-user --net -- /usr/bin/bwrap "$@"' "${context}/lane-bwrap" || fail 'the shim starts something else'
sed -e "s|/usr/local/libexec/claude-code/unshare|${work}/shim/unshare|; s|/usr/bin/bwrap|${work}/shim/bwrap|g; s|/usr/bin/realpath|${work}/shim/realpath|" "${context}/lane-bwrap" >"${work}/shim/shim"
shim() { CLAUDE_CODE_OAUTH_TOKEN="${sign_in}" sh "${work}/shim/shim" "$@" 2>/dev/null | tr '\n' '|'; }
started="${work}/shim/unshare|--user|--map-current-user|--net|--|${work}/shim/bwrap"
# given <what bubblewrap gets> <the shim's arguments...>
given() {
  local want="$1" got
  shift
  got="$(shim "$@")"
  [[ "${got}" == "${started}|${want}|token=none|" ]] || fail "the shim made something else of $*: ${got}"
}
given '--new-session|--die-with-parent|--unshare-user|--unshare-pid|--unsetenv|A|--setenv|B|c d|--ro-bind|/|/|--tmpfs|/data/.claude/x|--bind|/tmp/a|/tmp/b|--dev|/dev|--proc|/proc|--cap-drop|ALL|--|/bin/bash|-c|x --unshare-net' \
  --new-session --die-with-parent --unshare-net --unshare-user --unshare-pid --unsetenv A --setenv B 'c d' --ro-bind / / --tmpfs /data/.claude/x \
  --bind /tmp/a /tmp/b --dev /dev --proc /proc --cap-drop ALL -- /bin/bash -c 'x --unshare-net'
given '--|cmd|--unshare-net|--' --unshare-net -- cmd --unshare-net --
given '--setenv|A|--unshare-net|--setenv|--|--bind|--|x' --setenv A --unshare-net --unshare-net --setenv -- --bind -- x
for place in /data /data/ /data/.npm/_logs /data/workspace/monorepo / /tmp/link /tmp/link/ /tmp/root; do
  given "--ro-bind|${place}|${place}|--|x" --unshare-net --bind "${place}" "${place}" -- x
  given "--ro-bind|${place}|/tmp/a|--|x" --unshare-net --bind "${place}" /tmp/a -- x
  given "--ro-bind|/tmp/a|${place}|--|x" --unshare-net --bind /tmp/a "${place}" -- x
done
given '--bind|/database|/database|--|x' --unshare-net --bind /database /database -- x
for call_without in '--ro-bind / / -- x' '--unshare-net --unshare-net -- x' '--unshare-net --share-net -- x' '--unshare-all -- x' '--unshare-net --ro-bind / /' \
  '--unshare-net --' '--unshare-net x' '--unshare-net --bind /a' '--unshare-net --bind /a -- x' '--unshare-net --setenv A' '--unshare-net --dev-bind /data /data -- x' \
  '--unshare-net --bind-try /data /data -- x' '--unshare-net --overlay /a /b /data -- x' '--unshare-net --bind /tmp/../data /data -- x' '--unshare-net --bind /a //data -- x' \
  '--unshare-net --bind /a /tmp/.. -- x' '--unshare-net --bind a b -- x' '--unshare-net --bind /a /./data -- x' '--unshare-net --bind /. /mnt -- x' \
  '--unshare-net --bind /tmp/gone /mnt -- x' '--setenv A --unshare-net -- x' ''; do
  # shellcheck disable=SC2086 # the words are the arguments
  [[ -z "$(shim ${call_without})" ]] || fail "the shim ran a command with ${call_without:-nothing}"
done
grep -Fxq "  trap '' HUP INT TERM" "${wrapper}" || fail 'a cancel of the group ends the watch'
[[ "$(shim --version)" == "${work}/shim/bwrap|--version|token=none|" ]] || fail "the shim's version probe was changed"

# The long form is a prompt run too, and a call that is none never reads the sign-in or keeps a key.
call long-form "${sign_in}" --print
grep -qx "CLAUDE_CODE_OAUTH_TOKEN=${sign_in}" "${work}/long-form/env" || fail '--print is not a signed-in run'
clean_env long-form
# Settings in the checkout that set a credential helper stop a signed-in run before the sign-in is read.
cp "${mon}/.claude/settings.json" "${work}/settings.json"
printf '{"apiKeyHelper":"echo key"}\n' >"${mon}/.claude/settings.json"
call helper "${sign_in}" -p
[[ "${status}" != 0 && ! -e "${work}/helper/env" && ! -e "${work}/helper/curl" ]] ||
  fail 'a signed-in run went on with a credential helper in the project settings'
cp "${work}/settings.json" "${mon}/.claude/settings.json"
call probe "${sign_in}" --version
[[ "${status}" == 0 && "$(args probe)" == '--version|' && ! -e "${work}/probe/curl" ]] || fail 'the version probe was changed'
clean_env probe
# A harness without the address keeps what kagent set.
mkdir -p "${work}/unset"
printf '' | env "${billing[@]}" PATH="${work}/bin:${PATH}" STUB_DIR="${work}/unset" \
  sh "${work}/claude" -p --include-partial-messages >/dev/null 2>&1 || fail 'a run without a sign-in address failed'
[[ ! -e "${work}/unset/curl" ]] || fail 'a run without a sign-in address asked for one'
for entry in "${billing[@]}"; do
  grep -Fxq "${entry}" "${work}/unset/env" || fail "a run without a sign-in address lost ${entry%%=*}"
done
[[ "$(args unset)" == "-p|--include-partial-messages|--plugin-dir|${plugin}|" ]] ||
  fail "a run without a sign-in address got other arguments: $(args unset)"
if grep -Eq '^(lane_|arg=|prompt=)' "${work}/unset/env"; then fail 'a run without a sign-in address got a new variable'; fi

grep -Fq 'bash scripts/tests/test-kagent-claude-harness-wrapper.sh' "${root}/.github/workflows/ci.yaml" ||
  fail 'CI does not run this test'

completed=1
printf 'kagent Claude harness wrapper: PASS\n'
