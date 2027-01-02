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
# commit, and that the native kagent harness is rebuilt with the role lane and lane-state.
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
for tool in git go jq realpath sh sha256sum yq; do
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
# External stages are digest-pinned. The rebuilt harnesses come from one kagent source, fetched
# on the pinned Go stage.
froms="$(sed -n 's/^FROM \([^ ]*\).*/\1/p' "${dockerfile}")"
while IFS= read -r from; do
  case "${from}" in
    scratch | go | go-toolchain | kagent-source) continue ;;
  esac
  [[ "${from}" =~ @sha256:[0-9a-f]{64}$ ]] || fail "a stage is not pinned by digest: ${from}"
done <<<"${froms}"
grep -Fxq 'FROM go AS kagent-source' "${dockerfile}" ||
  fail 'the kagent source is not fetched on the pinned Go stage'
for build in native-claude native-codex native-lane; do
  grep -Fxq "FROM kagent-source AS ${build}" "${dockerfile}" ||
    fail "${build} is not built from the shared kagent source"
done
# The image builds the package from its whole module, with the pinned compiler
# and read-only module mode. Check which source files Go selects for that build.
lane_state_stage="$(awk '/^FROM / { active = ($NF == "go") } active' "${dockerfile}")"
for instruction in 'WORKDIR /src' 'COPY cmd/lane-state/ ./lane-state/' \
  'RUN CGO_ENABLED=0 GOTOOLCHAIN=local go -C ./lane-state build -mod=readonly -trimpath -o /lane-state .'; do
  grep -Fxq "${instruction}" <<<"${lane_state_stage}" ||
    fail "the lane-state build stage lacks: ${instruction}"
done
lane_state="${context}/cmd/lane-state"
[[ -f "${lane_state}/go.mod" ]] || fail 'lane-state has no module manifest'
lane_state_files="$(cd "${lane_state}" && find . -maxdepth 1 -name '*.go' ! -name '*_test.go' | sed 's|^\./||' | LC_ALL=C sort)"
lane_state_build="$(GOENV=off GOFLAGS='' GOWORK=off GOTOOLCHAIN=local GOOS=linux GOARCH=amd64 CGO_ENABLED=0 \
  go -C "${lane_state}" list -mod=readonly -f '{{join .GoFiles "\n"}}' . | LC_ALL=C sort)" ||
  fail 'could not list the lane-state package inputs'
[[ -n "${lane_state_files}" && "${lane_state_build}" == "${lane_state_files}" ]] ||
  fail 'the lane-state build does not compile exactly its non-test files'
# The native harness is rebuilt with the role lane: the patch changes only kagent's entrypoint, which
# imports the lane from where the stage copies it, takes the role's instructions and wraps every turn,
# its Anthropic client, which takes the effort and the fallback model the harness names, and the
# Anthropic reply handling, which tells the lane the model each reply names so the turn's transcript
# can say which model served it.
native_patch="${context}/native-lane.patch"
[[ "$(grep '^diff --git ' "${native_patch}" | paste -sd ' ' -)" == 'diff --git a/go/adk/cmd/main.go b/go/adk/cmd/main.go diff --git a/go/adk/pkg/models/anthropic.go b/go/adk/pkg/models/anthropic.go diff --git a/go/adk/pkg/models/anthropic_adk.go b/go/adk/pkg/models/anthropic_adk.go' ]] ||
  fail 'the native lane patch changes more than kagent'"'"'s native entrypoint, Anthropic client and reply handling'
served_calls="$(grep -c "^+[[:space:]]*lane\.Served(string" "${native_patch}" || true)"
[[ "${served_calls}" == 2 ]] ||
  fail 'the native Anthropic replies, streamed and whole, do not both tell the lane the model they name'
grep -Fq 'lane.ServedFallback(e.ContentBlock.Type, e.ContentBlock.RawJSON())' "${native_patch}" ||
  fail 'the native Anthropic replies, streamed and whole, do not tell the lane each model that served them'
for line in '+	effort, fallback, err := lane.ModelSettings()' \
  '+		opts = append(opts, option.WithJSONSet("output_config.effort", effort))' \
  '+			option.WithHeaderAdd("anthropic-beta", lane.FallbackBeta),' \
  '+			option.WithJSONSet("fallbacks", []map[string]string{{"model": fallback}}),'; do
  grep -Fxq -- "${line}" "${native_patch}" || fail 'the native Anthropic client does not take the effort and fallback model of the lane'
done
for source in "${dockerfile}:COPY lane/ ./adk/internal/lane/" "${native_patch}:"'+	"github.com/kagent-dev/kagent/go/adk/internal/lane"'; do
  grep -Fxq "${source#*:}" "${source%%:*}" ||
    fail 'the native entrypoint does not import the lane from where the image build puts it'
done
for line in '+	agentConfig.Instruction = role.Instruct(agentConfig.Instruction)' '+	}, role.Wrap(executor, logger))'; do
  grep -Fxq "${line}" "${native_patch}" || fail 'the native entrypoint does not run its Agent as the bound role'
done
grep -Fq 'RUN git -C /upstream apply --whitespace=error-all /tmp/native-lane.patch &&' "${dockerfile}" ||
  fail 'the native lane patch is not applied strictly'
native_source="$(awk '/^FROM / { active = ($NF == "native") } active' "${dockerfile}")"
for install in 'COPY --from=native-lane /kagent-native /app' 'COPY --from=go /lane-state /usr/local/bin/lane-state' \
  'COPY --from=native-lane /upstream/LICENSE /usr/share/licenses/kagent/LICENSE' \
  'COPY --chmod=0644 NATIVE-HARNESS-NOTICE /usr/share/licenses/kagent/IMAGE-NOTICE'; do
  grep -Fxq "${install}" <<<"${native_source}" || fail "the native image lacks: ${install}"
done
# Each rebuilt harness ships kagent's license with a notice naming the source it was built from and
# the change made to it.
revision="$(sed -n 's/^ARG KAGENT_SOURCE_REVISION=\([0-9a-f]\{40\}\)$/\1/p' "${dockerfile}")"
[[ -n "${revision}" ]] || fail 'the kagent source is not pinned by a full commit'
for notice in CLAUDE-HARNESS-NOTICE:scheduled-invocation.patch \
  CODEX-HARNESS-NOTICE:codex-terminal-frame.patch NATIVE-HARNESS-NOTICE:native-lane.patch; do
  for named in "https://github.com/kagent-dev/kagent/tree/${revision}." "scripts/kagent-harness/${notice#*:}"; do
    grep -Fq "${named}" "${context}/${notice%%:*}" ||
      fail "${notice%%:*} does not name the kagent source and the patch the image is built with"
  done
done
scratch_stages="$(grep '^FROM scratch ' "${dockerfile}" | LC_ALL=C sort)"
[[ "${scratch_stages}" == $'FROM scratch AS agent-plugin\nFROM scratch AS portfolio-memory\nFROM scratch AS tools' ]] ||
  fail 'the plugin, shared memory and shared tools stages must start from scratch'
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
codex_source="$(awk '/^FROM / { active = ($NF == "codex") } active' "${dockerfile}")"
for install in 'COPY --from=native-codex /kagent-codex /usr/local/bin/kagent-codex' \
  'COPY --from=native-codex /upstream/LICENSE /usr/share/licenses/kagent/LICENSE' \
  'COPY --chmod=0644 CODEX-HARNESS-NOTICE /usr/share/licenses/kagent/IMAGE-NOTICE'; do
  grep -Fxq "${install}" <<<"${codex_source}" || fail "the Codex image lacks: ${install}"
done
# The adapter refuses any Codex release but the one it was built for, so the build of the adapter and
# the install read one value.
grep -Eq '^ARG CODEX_VERSION=[0-9]+\.[0-9]+\.[0-9]+$' "${dockerfile}" || fail 'the Codex release is not pinned'
for stage in native-codex codex; do
  stage_source="$(awk -v stage="${stage}" '/^FROM / { active = ($NF == stage) } active' "${dockerfile}")"
  grep -Fxq 'ARG CODEX_VERSION' <<<"${stage_source}" || fail "the ${stage} stage does not read the pinned Codex release"
done
grep -Eq '^FROM ghcr\.io/kagent-dev/kagent/golang-adk:[^@]+@sha256:[0-9a-f]{64} AS native$' "${dockerfile}" ||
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
# The checks an agent runs use the same Kyverno as GitHub's, and npm runs no install scripts by default.
kyverno_release="$(GITHUB_OUTPUT=/dev/stdout bash "${root}/.github/scripts/kyverno-version.sh")"
grep -Fq "FROM reg.kyverno.io/kyverno/kyverno-cli:${kyverno_release#release=}@sha256:" "${context}/Dockerfile" ||
  fail "the image's Kyverno is not the version the checks use"
grep -Fxq 'npm config set --location=global ignore-scripts=true' "${installer}" ||
  fail 'npm runs install scripts by default'
if grep -Eq '^apk add .*[[:space:]]go([[:space:]]|$)' "${installer}"; then
  fail "Alpine's go package is back"
fi
grep -Eq '^apk add .*[[:space:]]grep([[:space:]]|$)' "${installer}" ||
  fail 'the shared installer does not install Alpine GNU grep'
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
# Every published image that a manifest pins must follow the main tag, or it stays old unnoticed (#6254).
image_manager="$(jq -c '[.customManagers[] | select(.currentValueTemplate == "main" and .datasourceTemplate == "docker")
  | select(any(.managerFilePatterns[]; . == "/^k8s/.+/agents/.+\\.ya?ml$/"))]' \
  "${root}/.github/renovate.json")"
[[ "$(jq 'length' <<<"${image_manager}")" == 1 ]] || fail 'Renovate does not move the published kagent images'
image_files="$(jq -r '.[0].managerFilePatterns[0] | ltrimstr("/") | rtrimstr("/")' <<<"${image_manager}")"
image_match="$(jq -r '.[0].matchStrings[0]' <<<"${image_manager}")"
followed="$(cd "${root}" && git ls-files k8s | while IFS= read -r file; do
  jq -rRs --arg file "${file}" --arg files "${image_files}" --arg match "${image_match}" '
    select($file | test($files)) | match($match; "g") | $file + " " + .string' "${file}"
done | LC_ALL=C sort)"
pinned="$(cd "${root}" && git grep -oE 'ghcr\.io/devantler-tech/platform-kagent-(native-harness|claude-harness|codex-harness|agentic-engineering-plugin|portfolio-memory)@sha256:[0-9a-f]{64}' -- k8s |
  sed 's/:ghcr/ ghcr/' | LC_ALL=C sort)"
[[ -n "${pinned}" && "${followed}" == "${pinned}" ]] || fail 'Renovate does not follow every pinned kagent image'
published_images="$(bash "${context}/publish-matrix.sh" | jq -c '[.include[] | "ghcr.io/devantler-tech/platform-kagent-" + .artifact] | sort')"
[[ "$(jq -c '[.packageRules[] | select(any(.matchPackageNames[]?; startswith("ghcr.io/devantler-tech/platform-kagent-"))) | .matchPackageNames | sort] | unique' \
  "${root}/.github/renovate.json")" == "[${published_images}]" ]] || fail 'the Renovate rules do not name every published kagent image'
# The tag moves only to the digest whose signature was verified, so it must come last.
# shellcheck disable=SC2016 # literal lines of the workflow, not expansions
[[ "$(yq '.jobs.publish.steps[-1].run' "${publisher}")" == *'imagetools create --tag "${IMAGE}:main" "${IMAGE}@${DIGEST}"'* &&
"$(yq '.jobs.publish.steps[-2].run' "${publisher}")" == *'cosign verify'* ]] ||
  fail 'the main tag does not move right after the signature is verified'
# The lane's Harness runs this image, pinned by digest as kagent requires; the built-in image has
# neither the tools nor the whole plugin.
command -v yq >/dev/null || fail 'yq is required'
harness_image="$(yq '.spec.workload.image' "${root}/k8s/bases/infrastructure/agents/claude/harness.yaml")"
[[ "${harness_image}" =~ ^ghcr\.io/devantler-tech/platform-kagent-claude-harness@sha256:[0-9a-f]{64}$ ]] ||
  fail "the lane's Harness does not run this image by digest: ${harness_image}"
image_pattern="$(printf 'ghcr.io/devantler-tech/platform-kagent-$%s' '{{ matrix.artifact }}')"
target_expression="$(printf '$%s' '{{ matrix.target }}')"
planner="${context}/publish-matrix.sh"
pin_consumers="$(awk '
  /^FROM / { stage = $NF }
  /^[[:space:]]*#/ { next }
  /^ARG AGENT_PLUGINS_COMMIT=/ { print "plugin pin: " stage }
  /(^FROM |[-,]from=)(ksail|tools)([,[:space:]]|$)/ { print "KSail: " stage }
  /(^FROM |[-,]from=)(plugin|agent-plugin)([,[:space:]]|$)/ { print "plugin: " stage }
' "${dockerfile}")"
[[ "${pin_consumers}" == $'plugin pin: plugin\nplugin: agent-plugin\nKSail: tools\nKSail: native\nKSail: codex\nKSail: claude\nplugin: claude' ]] ||
  fail 'update the publish matrix when the Dockerfile changes which targets consume the pins'
publish_matrix="$(bash "${planner}")"
pr_targets="$(yq '.jobs.build.strategy.matrix.target[]' "${publisher}" | LC_ALL=C sort)"
publish_targets="$(jq -r '.include[] | [.target, .artifact] | join(":")' <<<"${publish_matrix}")"
published_targets="$(jq -r '.include[].target' <<<"${publish_matrix}" | LC_ALL=C sort)"
matrix_expression="$(printf '$%s' '{{ fromJSON(needs.plan-publication.outputs.matrix) }}')"
[[ "${pr_targets}" == "${published_targets}" &&
  $(yq '.jobs.publish.strategy.matrix' "${publisher}") == "${matrix_expression}" &&
  $(yq '.jobs.publish.env.IMAGE' "${publisher}") == "${image_pattern}" &&
  "${publish_targets}" == $'native:native-harness\nclaude:claude-harness\ncodex:codex-harness\nagent-plugin:agentic-engineering-plugin\nportfolio-memory:portfolio-memory' &&
  "$(yq '.jobs.publish.steps[] | select(.id == "build").env.BUILD_TARGET' "${publisher}")" == "${target_expression}" &&
  "$(yq '.jobs.publish.steps[] | select(.id == "build").run' "${publisher}")" == "bash .github/scripts/build-and-push-image.sh \"./\${CONTEXT}\" --target \"\${BUILD_TARGET}\"" ]] ||
  fail 'the signed publisher does not match the harness, plugin and shared memory images to their build targets'

matrix_fixture="${work}/publication-git"
git init -q "${matrix_fixture}"
git -C "${matrix_fixture}" config user.name Fixture
git -C "${matrix_fixture}" config user.email fixture@example.invalid
git -C "${matrix_fixture}" -c commit.gpgsign=false commit -qm base --allow-empty
all_targets=native,claude,codex,agent-plugin,portfolio-memory

selected_targets() {
  (cd "${matrix_fixture}" && bash "${planner}" "$@") | jq -er '.include | map(.target) | join(",")'
}

check_publish_change() {
  local expected="$1" previous="$2"
  shift 2
  git -C "${matrix_fixture}" add -- "$@"
  git -C "${matrix_fixture}" -c commit.gpgsign=false commit -qm 'change inputs'
  [[ "$(selected_targets "${previous}" "$(git -C "${matrix_fixture}" rev-parse HEAD)")" == "${expected}" ]] ||
    fail "unexpected publish targets for $* (expected ${expected})"
}

check_publish_paths() {
  local expected="$1" previous file
  shift
  previous="$(git -C "${matrix_fixture}" rev-parse HEAD)"
  for file in "$@"; do
    mkdir -p "${matrix_fixture}/$(dirname "$file")"
    printf 'changed\n' >>"${matrix_fixture}/${file}"
  done
  check_publish_change "${expected}" "${previous}" "$@"
}

check_publish_paths native,claude,codex scripts/kagent-harness/kubeconfig
check_publish_paths native,claude,codex scripts/kagent-harness/install-tools.sh scripts/kagent-harness/cmd/lane-state/main.go
check_publish_paths native,claude,codex scripts/kagent-harness/cmd/lane-state/go.mod
check_publish_paths native,claude,codex scripts/kagent-harness/cmd/lane-state/go.sum
check_publish_paths claude,agent-plugin scripts/kagent-harness/agent-plugin.json
check_publish_paths claude,codex scripts/kagent-harness/lane-bootstrap
check_publish_paths claude scripts/kagent-harness/scheduled-invocation.patch
check_publish_paths codex scripts/kagent-harness/codex-terminal-frame.patch scripts/kagent-harness/CODEX-HARNESS-NOTICE
check_publish_paths native scripts/kagent-harness/lane/lane.go
check_publish_paths portfolio-memory scripts/kagent-harness/runtime-services/cmd/portfolio-memory/main.go
check_publish_paths codex,portfolio-memory scripts/kagent-harness/codex-system.toml scripts/kagent-harness/runtime-services/go.mod
check_publish_paths "${all_targets}" scripts/kagent-harness/kubeconfig scripts/kagent-harness/unclassified-input
dockerfile_path=scripts/kagent-harness/Dockerfile
fixture_dockerfile="${matrix_fixture}/${dockerfile_path}"
cp "${dockerfile}" "${fixture_dockerfile}"
git -C "${matrix_fixture}" add -- "${dockerfile_path}"
git -C "${matrix_fixture}" -c commit.gpgsign=false commit -qm 'add release Dockerfile'
previous="$(git -C "${matrix_fixture}" rev-parse HEAD)"
sed -E 's#^FROM (ghcr\.io/devantler-tech/ksail):[^ ]+ AS ksail$#FROM \1:v123.456.789@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef AS ksail#' \
  "${dockerfile}" >"${fixture_dockerfile}"
check_publish_change native,claude,codex "${previous}" "${dockerfile_path}"
previous="$(git -C "${matrix_fixture}" rev-parse HEAD)"
sed -E 's/^ARG AGENT_PLUGINS_COMMIT=[0-9a-f]{40}$/ARG AGENT_PLUGINS_COMMIT=0123456789abcdef0123456789abcdef01234567/' \
  "${fixture_dockerfile}" >"${fixture_dockerfile}.new"
mv "${fixture_dockerfile}.new" "${fixture_dockerfile}"
check_publish_change claude,agent-plugin "${previous}" "${dockerfile_path}"
previous="$(git -C "${matrix_fixture}" rev-parse HEAD)"
cp "${dockerfile}" "${fixture_dockerfile}"
check_publish_change native,claude,codex,agent-plugin "${previous}" "${dockerfile_path}"
previous="$(git -C "${matrix_fixture}" rev-parse HEAD)"
printf '\nRUN true\n' >>"${fixture_dockerfile}"
check_publish_change "${all_targets}" "${previous}" "${dockerfile_path}"
previous="$(git -C "${matrix_fixture}" rev-parse HEAD)"
chmod +x "${fixture_dockerfile}"
check_publish_change "${all_targets}" "${previous}" "${dockerfile_path}"
check_publish_paths "${all_targets}" scripts/kagent-harness/Dockerfile
check_publish_paths "${all_targets}" .github/workflows/publish-kagent-claude-harness.yaml
[[ "$(selected_targets 0000000000000000000000000000000000000000 "$(git -C "${matrix_fixture}" rev-parse HEAD)")" == "${all_targets}" ]] ||
  fail 'publisher must rebuild all targets when the previous commit is unavailable'
[[ "$(selected_targets)" == "${all_targets}" ]] || fail 'manual publication must rebuild all targets'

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
printf '# Test portfolio\n' >"${work}/source/AGENTS.md"
git -C "${work}/source" add .claude/settings.json AGENTS.md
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
sed -e "s|/run/kagent/artifacts|${native_mount}|" -e "s|/proc/self/mountinfo|${work}/mountinfo|" \
  "${context}/lane-bootstrap" >"${work}/lane-bootstrap"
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
    -e "s|^  lane_folder=/data/workspace/task\$|  lane_folder=${work}/data/workspace/task|" \
    -e "s|^plugin=.*$|plugin=${plugin}|" \
    -e "s|/opt/kagent-lane/bootstrap|${work}/lane-bootstrap|g" \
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
# kagent names its workspace with --add-dir: the run does not get that folder, whose settings nothing
# checked, and any other folder stops it.
[[ "$(run adddir '' -p --system-prompt-snapshot off --setting-sources '' --add-dir /data/workspace --settings s)" == 0 ]] ||
  fail "a prompt run with kagent 1.1's arguments failed"
[[ "$(args adddir)" == "-p|--system-prompt-snapshot|off|--setting-sources|project|--settings|s|--plugin-dir|${plugin}|" ]] ||
  fail "a prompt run got other arguments from kagent 1.1's: $(args adddir)"
for given in '--add-dir /data' --add-dir=/data --add-dir=/data/workspace '--add-dir /data/workspace/other' --add-dir; do
  # shellcheck disable=SC2086 # the words are the arguments
  [[ "$(run otherdir '' -p ${given})" != 0 && ! -e "${work}/otherdir/args" ]] || fail "a prompt run started with ${given}"
done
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
# The wrapper's question to the model about its allowance: answered from ${STUB_DIR}/probe.
if [ "${LANE_PROBE:-}" = 1 ]; then
  printf '%s\n' "$@" >"${STUB_DIR:?}/probe-args"
  cat >"${STUB_DIR}/probe-stdin"
  ls -A | wc -l | tr -d ' ' >"${STUB_DIR}/probe-folder"
  echo "$$" >"${STUB_DIR}/probe-pid"
  env >"${STUB_DIR}/probe-env"
  while [ -e "${STUB_DIR}/probe-wait" ]; do sleep 0.1; done
  cat "${STUB_DIR}/probe" 2>/dev/null
  exit "${STUB_PROBE_EXIT:-0}"
fi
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
if [ -n "${STUB_STREAM:-}" ]; then printf '%s\n' "${STUB_STREAM}"; exit 0; fi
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
# The stub timeout records its bound and runs the command, so the test does not need GNU coreutils.
cat >"${work}/bin/timeout" <<'STUB'
#!/bin/sh
# GNU timeout puts the command in a group of its own unless it is told --foreground.
group=own
if [ "$1" = --foreground ]; then group=shared; shift; fi
printf '%s\n' "${group}" >"${STUB_DIR:?}/probe-group"
printf '%s\n' "$1" >"${STUB_DIR}/probe-bound"
shift
exec "$@"
STUB
chmod +x "${work}/bin/curl" "${work}/bin/lane-redact" "${work}/bin/timeout" "${work}/real-claude"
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
[[ "$(args signed-in)" == "-p|--include-partial-messages|--resume|a b|--plugin-dir|${plugin}|--strict-mcp-config|--setting-sources|project|" ]] ||
  fail "a signed-in run got other arguments: $(args signed-in)"
if ! grep -qx "PWD=${mon}" "${work}/signed-in/env" || ! grep -qx GH_TELEMETRY=0 "${work}/signed-in/env"; then
  fail "a signed-in run did not start in the checkout"
fi
clean_env signed-in
call signed-in-kagent11 "${sign_in}" -p --system-prompt-snapshot off --setting-sources "" --add-dir /data/workspace
[[ "${status}" == 0 ]] || fail "a signed-in run refused kagent 1.1's arguments: $(cat "${work}/signed-in-kagent11/err")"
[[ "$(args signed-in-kagent11)" == "-p|--system-prompt-snapshot|off|--plugin-dir|${plugin}|--strict-mcp-config|--setting-sources|project|" ]] ||
  fail "a signed-in run got other arguments from kagent 1.1's: $(args signed-in-kagent11)"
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
  [[ "$(args "bound-${role}")" == "-p|--agent|agentic-engineering:${role}|--plugin-dir|${plugin}|--strict-mcp-config|--setting-sources|project|" ]] ||
    fail "the signed-in wrapper did not bind the reviewed ${role} role"
done

cat >"${work}/lane-state" <<'SH'
#!/bin/sh
if [ "$1" = --resolve-binding ]; then printf '%s\n' "${STUB_BINDING}"; exit 0; fi
if [ "$1" = --resolve-effort ]; then
  [ "${LANE_MODEL_EFFORTS}" != wrong ] || exit 1
  printf '%s\n' "${STUB_EFFORT:-}"
  exit 0
fi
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
broker_path="${work}/native-broker.json"
broker_token=11111111-2222-4333-8444-555555555555
jq -n --arg token "${broker_token}" '
  {mcpServers: {kagent_hitl: {type: "http", url: "http://127.0.0.1:8123/mcp", headers: {Authorization: ("Bearer " + $token)}}}}
' >"${broker_path}"
for role in agentic-engineer agent-improver; do
  run_name="approval-${role}"
  LANE_AGENT_ROLE="${role}" STUB_CAPTURE_MCP=1 \
    call "${run_name}" "${sign_in}" -p --permission-prompt-tool mcp__kagent_hitl__approve --mcp-config "${broker_path}"
  [[ "${status}" == 0 && "$(cat "${work}/${run_name}/mcp-arg" 2>/dev/null)" == "${broker_path}" ]] ||
    fail "the ${role} dropped the native approval broker or moved its token into the arguments"
  cmp "${broker_path}" "${work}/${run_name}/mcp.json" || fail 'the native approval configuration changed'
done

memory_url=https://portfolio-memory.internal-agents.example.invalid/mcp
memory_mcp_path="${work}/native-shared-memory.json"
jq --arg url "${memory_url}" '.mcpServers["portfolio-schedule-memory"] = {
  type: "http", url: $url, headers: {Authorization: "Bearer kagent-credential-injected"}
}' "${broker_path}" >"${memory_mcp_path}"
LANE_AGENT_ROLE=agent-improver LANE_PORTFOLIO_MEMORY_URL="${memory_url}" STUB_CAPTURE_MCP=1 \
  call approval-and-shared-memory "${sign_in}" -p \
  --permission-prompt-tool mcp__kagent_hitl__approve --mcp-config "${memory_mcp_path}"
[[ "${status}" == 0 && "$(cat "${work}/approval-and-shared-memory/mcp-arg" 2>/dev/null)" == "${memory_mcp_path}" ]] ||
  fail 'the bound role could not start with the reviewed shared MCP memory endpoint'
cmp "${memory_mcp_path}" "${work}/approval-and-shared-memory/mcp.json" || fail 'the Actor-authenticated memory binding changed'

LANE_AGENT_ROLE=agent-improver call shared-memory-unconfigured "${sign_in}" -p \
  --permission-prompt-tool mcp__kagent_hitl__approve --mcp-config "${memory_mcp_path}"
[[ "${status}" != 0 && ! -e "${work}/shared-memory-unconfigured/curl" ]] || fail 'a role accepted the memory server without the configured URL'

LANE_AGENT_ROLE=agent-improver LANE_PORTFOLIO_MEMORY_URL="${memory_url}" \
  call shared-memory-without-approval "${sign_in}" -p --mcp-config "${memory_mcp_path}"
[[ "${status}" != 0 && ! -e "${work}/shared-memory-without-approval/curl" ]] || fail 'a role accepted shared memory without the approval broker'

for invalid in omitted wrong-url private-token extra-header extra-server; do
  case "${invalid}" in
    omitted) filter='del(.mcpServers["portfolio-schedule-memory"])' ;;
    wrong-url) filter='.mcpServers["portfolio-schedule-memory"].url += "/other"' ;;
    private-token) filter='.mcpServers["portfolio-schedule-memory"].headers.Authorization = "Bearer unexpected"' ;;
    extra-header) filter='.mcpServers["portfolio-schedule-memory"].headers.Other = "unexpected"' ;;
    extra-server) filter='.mcpServers.other = {type:"stdio",command:"unreviewed"}' ;;
  esac
  jq "${filter}" "${memory_mcp_path}" >"${work}/shared-memory-${invalid}.json"
  LANE_AGENT_ROLE=agent-improver LANE_PORTFOLIO_MEMORY_URL="${memory_url}" \
    call "shared-memory-${invalid}" "${sign_in}" -p \
    --permission-prompt-tool mcp__kagent_hitl__approve --mcp-config "${work}/shared-memory-${invalid}.json"
  [[ "${status}" != 0 && ! -e "${work}/shared-memory-${invalid}/curl" && ! -e "${work}/shared-memory-${invalid}/args" ]] ||
    fail "a role accepted an invalid native memory binding (${invalid})"
done

LANE_AGENT_ROLE=agent-improver call approval-missing "${sign_in}" -p --permission-prompt-tool mcp__kagent_hitl__approve
[[ "${status}" != 0 && ! -e "${work}/approval-missing/curl" && ! -e "${work}/approval-missing/args" ]] ||
  fail 'a role with the approval tool started without its controller MCP configuration'
LANE_AGENT_ROLE=agent-improver call approval-duplicate "${sign_in}" -p \
  --mcp-config "${broker_path}" --mcp-config "${broker_path}"
[[ "${status}" != 0 && ! -e "${work}/approval-duplicate/curl" && ! -e "${work}/approval-duplicate/args" ]] ||
  fail 'a bound role accepted more than one MCP configuration'

LANE_AGENT_ROLE=agent-improver call approval-wrong-tool "${sign_in}" -p \
  --permission-prompt-tool mcp__other__approve --mcp-config "${broker_path}"
[[ "${status}" != 0 && ! -e "${work}/approval-wrong-tool/args" ]] ||
  fail 'a bound role accepted a different approval tool'

for invalid in wrong-host wrong-port other-server missing-broker; do
  case "${invalid}" in
    wrong-host) filter='.mcpServers.kagent_hitl.url = "http://example.invalid:8123/mcp"' ;;
    wrong-port) filter='.mcpServers.kagent_hitl.url = "http://127.0.0.1:65536/mcp"' ;;
    other-server) filter='.mcpServers.other = {type:"stdio",command:"unreviewed"}' ;;
    missing-broker) filter='del(.mcpServers.kagent_hitl)' ;;
  esac
  jq "${filter}" "${broker_path}" >"${work}/broker-${invalid}.json"
  LANE_AGENT_ROLE=agent-improver \
    call "broker-${invalid}" "${sign_in}" -p --permission-prompt-tool mcp__kagent_hitl__approve --mcp-config "${work}/broker-${invalid}.json"
  [[ "${status}" != 0 && ! -e "${work}/broker-${invalid}/curl" && ! -e "${work}/broker-${invalid}/args" ]] ||
    fail "the wrapper accepted an invalid native approval configuration (${invalid})"
done

LANE_AGENT_ROLE=agentic-engineer LANE_PLUGIN_OCI="${native_image}" call native-subscription "${sign_in}" -p \
  --plugin-dir /data/generated/plugin --plugin-dir "${native_plugin}" --mcp-config /data/extra
[[ "${status}" == 0 &&
  "$(args native-subscription)" == "-p|--agent|agentic-engineering:agentic-engineer|--plugin-dir|${native_plugin}|--strict-mcp-config|--setting-sources|project|" ]] ||
  fail 'the subscription lane did not select the mounted plugin'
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
[[ -z "$(find "${work}/tmp" -mindepth 1)" ]] || fail 'a signed-in run left its pipes behind'
grep -qx 'npm_config_logs_max=0' "${work}/signed-in/env" || fail "Claude Code's npm writes logs"
grep -Eqx 'LANE_RUN=[0-9]+-[0-9]+' "${work}/signed-in/env" || fail 'what is left of a run cannot be told from another'
[[ "$(head -n 3 "${work}/signed-in/curl-switch" | tr '\n' ' ')" == '-q -fsS --max-time ' ]] || fail 'the switch is read without a limit, or with the settings of another'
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
cp "${work}/bin/curl" "${work}/bin/lane-redact" "${work}/broken/"
printf '#!/bin/sh\nexit 1\n' >"${work}/broken/env"
chmod +x "${work}/broken/env"
status=0
printf '' | PATH="${work}/broken:${PATH}" STUB_DIR="${work}/no-env" STUB_SIGN_IN="${sign_in}" ANTHROPIC_API_KEY=x \
  LANE_SIGN_IN_URL=http://sign-in.test/token LANE_SWITCH_URL="${switch}" STUB_SWITCH="${open}" sh "${work}/claude" -p >/dev/null 2>&1 || status=$?
[[ "${status}" != 0 && ! -e "${work}/no-env/args" ]] || fail 'a run started without removing what bills per token'
address='' call no-address "${sign_in}" -p
[[ "${status}" != 0 && ! -e "${work}/no-address/env" ]] || fail 'a run started with an empty sign-in address'
# A signed-in run reads the project's settings and no other folder's, whatever was asked for. Of
# kagent's settings file it keeps the hooks and permissions: a variable or a key helper there could
# choose another provider, key or address.
printf '{"permissions":{"ask":["AskUserQuestion"]},"hooks":{"PreToolUse":[1]},"apiKeyHelper":"echo key",' >"${work}/given.json"
printf '"env":{"ANTHROPIC_API_KEY":"x","ANTHROPIC_BASE_URL":"http://proxy.test"},"model":"y"}' >>"${work}/given.json"
call merged "${sign_in}" -p --settings "${work}/given.json" --model x
[[ "${status}" == 0 ]] || fail "a run with kagent's settings failed: $(cat "${work}/merged/err")"
if [[ "$(grep '^LANE_RUN=' "${work}/merged/env")" == "$(grep '^LANE_RUN=' "${work}/signed-in/env")" ]]; then fail 'two runs have the same mark'; fi
merged="-p|--model|x|--plugin-dir|${plugin}|--strict-mcp-config|--setting-sources|project|--settings|${work}/tmp/lane-settings."
given_args="$(args merged)"
[[ "${given_args}" == "${merged}"* && "${given_args#"${merged}"}" =~ ^[A-Za-z0-9]{6}\|$ ]] ||
  fail "a run got other settings: ${given_args}"
[[ "$(jq -cS . "${work}/merged/settings")" == '{"hooks":{"PreToolUse":[1]},"permissions":{"ask":["AskUserQuestion"]}}' ]] ||
  fail "more of kagent's settings than its hooks and permissions reached Claude Code: $(cat "${work}/merged/settings")"
[[ "$(find "${work}/merged/settings" -perm 600)" == "${work}/merged/settings" ]] || fail "others can read the run's settings"
no_settings_copy() { [[ -z "$(find "${work}/tmp" -name 'lane-settings.*')" ]]; }
eventually "a run left its copy of kagent's settings behind" no_settings_copy
for given in '[{"hooks":{}}]' '"hooks"' '{"hooks":' '{} {}' 'null'; do
  printf '%s' "${given}" >"${work}/bad.json"
  call bad-settings "${sign_in}" -p --settings "${work}/bad.json"
  [[ "${status}" != 0 && ! -e "${work}/bad-settings/env" ]] || fail "a run started with kagent's settings ${given}"
done
call missing-settings "${sign_in}" -p --settings "${work}/missing.json"
[[ "${status}" != 0 && ! -e "${work}/missing-settings/env" ]] || fail "a run started with kagent's settings missing"
no_settings_copy || fail "a refused run left its copy of kagent's settings behind"
call sources "${sign_in}" -p --setting-sources project --strict-mcp-config --model x --setting-sources user,project,local
[[ "$(args sources)" == "-p|--model|x|--plugin-dir|${plugin}|--strict-mcp-config|--setting-sources|project|" ]] ||
  fail "a signed-in run reads the settings of another folder: $(args sources)"
# The fallback model is the harness's. The wrapper first asks the model kagent names one question,
# signed in, from an empty folder, with no tools and one turn. While that model answers, or fails for any reason but a
# limit, the run keeps it and gets the fallback for an overloaded model. Only an answer that names a
# limit moves the run to the fallback. A value that is not a model name starts nothing, and a run
# cannot name a fallback itself.
round=0
probe_args='-p|--model|claude-fable-5-2|--output-format|stream-json|--verbose|--tools||--max-turns|1|--strict-mcp-config|--setting-sources|project|'
kept="-p|--model|claude-fable-5-2|--fallback-model|claude-opus-5-5|--plugin-dir|${plugin}|--strict-mcp-config|--setting-sources|project|"
for answer in '{"is_error":false,"result":"ok"}' '{"is_error":true,"result":"API Error: 500"}' '' 'not json' \
  '{"is_error":false,"result":"there is no limit"}' '{"is_error":true,"result":"limit"} {"is_error":true,"result":"limit"}'; do
  # A directory of its own for each answer: a run's redactor may still be writing to the last one.
  round=$((round + 1))
  probe_case="fallback-${round}"
  mkdir -p "${work}/${probe_case}"
  printf '%s' "${answer}" >"${work}/${probe_case}/probe"
  KAGENT_SCHEDULED_INVOCATION=proof LANE_FALLBACK_MODEL=claude-opus-5-5 STUB_PROBE_EXIT=1 \
    call "${probe_case}" "${sign_in}" -p --model claude-fable-5-2
  ! grep -q '^KAGENT_SCHEDULED_INVOCATION=' "${work}/${probe_case}/probe-env" ||
    fail "the question about the allowance was given the scheduler's proof of the invocation"
  grep -q '^KAGENT_SCHEDULED_INVOCATION=proof$' "${work}/${probe_case}/env" ||
    fail "the run lost the scheduler's proof of the invocation to the question about the allowance"
  [[ "${status}" == 0 && "$(args "${probe_case}")" == "${kept}" ]] ||
    fail "a run whose model answered '${answer}' did not keep it with the fallback: $(args "${probe_case}")"
  [[ "$(tr '\n' '|' <"${work}/${probe_case}/probe-args")" == "${probe_args}" ]] ||
    fail "the allowance was asked about with other arguments: $(tr '\n' '|' <"${work}/${probe_case}/probe-args")"
  [[ "$(cat "${work}/${probe_case}/probe-folder")" == 0 ]] || fail 'the question about the allowance was not asked from an empty folder'
  [[ "$(cat "${work}/${probe_case}/probe-bound")" == 120 ]] || fail 'the question about the allowance has no time limit'
  [[ "$(cat "${work}/${probe_case}/probe-group")" == shared ]] || fail "the question about the allowance left the run's process group"
  [[ "$(cat "${work}/${probe_case}/stdin")" == input ]] || fail "the question about the allowance took the run's input"
done
for answer in '{"is_error":true,"result":"You'"'"'ve hit your Fable limit · resets 3:45pm"}' \
  '[{"type":"system"},{"type":"result","is_error":true,"result":"Usage limit reached"}]'; do
  round=$((round + 1))
  probe_case="limited-${round}"
  mkdir -p "${work}/${probe_case}"
  printf '%s' "${answer}" >"${work}/${probe_case}/probe"
  LANE_FALLBACK_MODEL=claude-opus-5-5 STUB_PROBE_EXIT=1 call "${probe_case}" "${sign_in}" -p --model claude-fable-5-2 --resume s
  [[ "${status}" == 0 && "$(args "${probe_case}")" == "-p|--model|claude-opus-5-5|--resume|s|--plugin-dir|${plugin}|--strict-mcp-config|--setting-sources|project|" ]] ||
    fail "a run whose model is at its limit did not move to the fallback: $(args "${probe_case}")"
  grep -q 'running on claude-opus-5-5' "${work}/${probe_case}/err" || fail 'a run moved to the fallback without saying so'
done
# A lane that paces itself passes on what the question said about the plan's limits, and nothing else
# of it. Only a scheduled run of the Engineer is paced.
limits='{"status":"allowed","rateLimitType":"seven_day","utilization":0.4,"resetsAt":1798700400}'
asked='{"type":"system","subtype":"init"}
{"type":"rate_limit_event","rate_limit_info":'"${limits}"'}
{"type":"assistant","message":{"content":"ok"}}
{"type":"result","is_error":false,"result":"ok"}'
paced() { grep -qx "LANE_PACE_LEAD=6h" "${work}/$1/env"; }
for case in engineer:agentic-engineer:proof: no-fallback:agentic-engineer:proof:none improver:agent-improver:proof: person:agentic-engineer::; do
  IFS=: read -r pace_case role proof fallback <<<"${case}"
  pace_case="pace-${pace_case}"
  mkdir -p "${work}/${pace_case}"
  printf '%s\n' "${asked}" >"${work}/${pace_case}/probe"
  [[ "${fallback}" == none ]] && fallback='' || fallback=claude-opus-5-5
  LANE_PACE_LEAD=6h LANE_PACE_LIMITS=inherited LANE_AGENT_ROLE="${role}" KAGENT_SCHEDULED_INVOCATION="${proof}" LANE_FALLBACK_MODEL="${fallback}" \
    call "${pace_case}" "${sign_in}" -p --model claude-fable-5-2
  [[ "${status}" == 0 ]] || fail "${pace_case} did not run: $(cat "${work}/${pace_case}/err")"
  case "${pace_case}" in
    pace-engineer | pace-no-fallback)
      paced "${pace_case}" || fail "${pace_case} lost its pace"
      grep -Fqx "LANE_PACE_LIMITS=${limits}" "${work}/${pace_case}/env" || fail "${pace_case} was not told the limits: $(grep PACE "${work}/${pace_case}/env")"
      ;;
    *) ! grep -q '^LANE_PACE_' "${work}/${pace_case}/env" || fail "${pace_case} is paced" ;;
  esac
done
# An Engineer that is sent back to work gets the stop hook beside the hooks kagent gives.
printf '%s' '{"hooks":{"PreToolUse":[{"matcher":"Bash"}],"Stop":[{"hooks":[]}]},"env":{"A":"b"}}' >"${work}/back.json"
for case in engineer:agentic-engineer:proof:2 improver:agent-improver:proof: person:agentic-engineer::; do
  IFS=: read -r back_case role proof hooks <<<"${case}"
  back_case="back-${back_case}"
  LANE_SEND_BACK=3 LANE_AGENT_ROLE="${role}" LANE_MEMORY_STORE_ORIGIN="${state_origin}" KAGENT_SCHEDULED_INVOCATION="${proof}" \
    call "${back_case}" "${sign_in}" -p --output-format stream-json --settings "${work}/back.json" --model x
  [[ "${status}" == 0 ]] || fail "${back_case} did not run: $(cat "${work}/${back_case}/err")"
  given="$(args "${back_case}" | sed 's/.*|--settings|\([^|]*\)|.*/\1/')"
  if [[ -n "${hooks}" ]]; then
    grep -qx LANE_SEND_BACK=3 "${work}/${back_case}/env" || fail "${back_case} lost its setting"
    jq -e '(.hooks.Stop | length) == 2 and (.hooks.Stop[1].hooks[0].command | endswith("/lane-state --stop-hook"))
      and (.hooks.PreToolUse | length) == 1 and (has("env") | not)' "${given}" >/dev/null || fail "${back_case} has the settings $(cat "${given}")"
  else
    ! grep -q '^LANE_SEND_BACK=' "${work}/${back_case}/env" || fail "${back_case} is sent back"
    ! grep -q stop-hook "${given}" || fail "${back_case} has the stop hook"
  fi
  rm -f "${given}"
done
[[ "$(args pace-engineer)" == *'|--fallback-model|claude-opus-5-5|'* ]] || fail 'the answer beside the limits was not read as an answer'

# Helpers: only a scheduled run of the one named Engineer has any, always on the run's own model, whatever its settings were.
for case in \
  'on|agentic-engineer|proof|1|claude-opus-5-6|claude-opus-5-5|1:claude-opus-5-6' \
  'three|agentic-engineer|proof|3|claude-opus-5-6||3:claude-opus-5-6' \
  'spent|agentic-engineer|proof|1|claude-opus-5-6|claude-opus-5-5|1:claude-opus-5-5' \
  'fable|agentic-engineer|proof|1|claude-fable-5-2|claude-opus-5-5|1:claude-fable-5-2' \
  'many|agentic-engineer|proof|4|claude-opus-5-6||' \
  'unset|agentic-engineer|proof||claude-opus-5-6||' \
  'improver|agent-improver|proof|1|claude-opus-5-6||' \
  'second|agentic-engineer|proof|1|claude-opus-5-6||' \
  'unnamed|agentic-engineer|proof|1|claude-opus-5-6||' \
  'person|agentic-engineer||1|claude-opus-5-6||'; do
  IFS='|' read -r name role proof helpers model fallback want <<<"${case}"
  mkdir -p "${work}/helpers-${name}"
  printf '%s\n' "${asked}" >"${work}/helpers-${name}/probe"
  # The run moves to its fallback once the allowance for its model is used up, and its helpers with it.
  [[ "${name}" != spent ]] || printf '%s\n' '[{"type":"system"},{"type":"result","is_error":true,"result":"Usage limit reached"}]' >"${work}/helpers-spent/probe"
  agent=agentic-engineer-one allowed=lanes/agentic-engineer-one
  [[ "${name}" != second ]] || agent=agentic-engineer-one-2
  [[ "${name}" != unnamed ]] || allowed=""
  OTEL_RESOURCE_ATTRIBUTES="service.name=x,gen_ai.main_agent.id=lanes%2F${agent}" LANE_HELPERS_AGENT="${allowed}" \
    LANE_HELPERS="${helpers}" LANE_HELPER_ROOT="${work}/helper-root" CLAUDE_CODE_SUBAGENT_MODEL=claude-sonnet-5-6 LANE_AGENT_ROLE="${role}" \
    KAGENT_SCHEDULED_INVOCATION="${proof}" LANE_FALLBACK_MODEL="${fallback}" call "helpers-${name}" "${sign_in}" -p --model "${model}"
  [[ "${status}" == 0 ]] || fail "the run helpers-${name} failed: $(cat "${work}/helpers-${name}/err")"
  env_file="${work}/helpers-${name}/env"
  if [[ -n "${want}" ]]; then
    for line in "LANE_HELPERS=${want%%:*}" "CLAUDE_CODE_MAX_CONCURRENT_SUBAGENTS=${want%%:*}" "CLAUDE_CODE_SUBAGENT_MODEL=${want#*:}" \
      CLAUDE_CODE_SUBAGENT_MODEL_FORCE=1 CLAUDE_CODE_MAX_SUBAGENT_SPAWN_DEPTH=1; do
      grep -Fqx "${line}" "${env_file}" || fail "helpers-${name} lacks ${line}"
    done
    grep -Eq '^LANE_RUN_STARTED=[0-9]+$' "${env_file}" || fail "helpers-${name} does not know when it started"
  else
    ! grep -Eq '^LANE_(HELPER|RUN_STARTED)' "${env_file}" || fail "helpers-${name} may have helpers"
  fi
done

# The guard. guard <0|2> <what> <agent> <type> <tool> <input>
for line in 'COPY --chmod=0755 lane-helper-guard /usr/local/bin/lane-helper-guard' \
  'COPY --chmod=0644 claude-managed-settings.json /etc/claude-code/managed-settings.json'; do
  grep -Fxq "${line}" "${dockerfile}" || fail "the image does not load the guard: ${line}"
done
jq -e '.hooks | keys == ["PreToolUse"] and .PreToolUse == [{matcher: "*", hooks: [{type: "command", command: "/usr/local/bin/lane-helper-guard", onFailure: "block"}]}]' \
  "${context}/claude-managed-settings.json" >/dev/null || fail 'the guard does not see every tool call'
helper_root="${work}/guard/helpers"
mkdir -p "${helper_root}"/{one,two,three,plain} "${work}/guard/outside"
for name in one two three; do
  printf 'gitdir: x\n' >"${helper_root}/${name}/.git"
  printf '%s\n' "$(($(date +%s) + 600))" >"${helper_root}/${name}.until"
done
printf '%s\n' "$(($(date +%s) + 600))" >"${helper_root}/plain.until"
printf 'x\n' | tee "${helper_root}/one/a" "${work}/guard/outside/a" >/dev/null
ln -s "${work}/guard/outside" "${helper_root}/one/link"
ln -s "${work}/guard/outside/a" "${helper_root}/one/filelink"
ln "${work}/guard/outside/a" "${helper_root}/one/hardlink"
guard_started="$(date +%s)"
guard() {
  local want="$1" what="$2" got=0
  jq -cn --arg agent "$3" --arg type "$4" --arg tool "$5" --argjson input "$6" \
    '{tool_name:$tool, tool_input:$input} + (if $agent == "" then {} else {agent_id:$agent, agent_type:$type} end)' |
    LANE_HELPERS="${guard_helpers}" LANE_HELPER_ROOT="${helper_root}" LANE_RUN_STARTED="${guard_started}" \
      sh "${context}/lane-helper-guard" >/dev/null 2>"${work}/guard/err" || got=$?
  [[ "${got}" == "${want}" ]] || fail "guard: ${what} ended with ${got}, not ${want}: $(cat "${work}/guard/err")"
}
writes() { guard "$1" "$2" "$3" lane-helper Write "$(jq -cn --arg path "$4" '{file_path:$path, content:"x"}')"; }
# A plugin's agent carries the plugin's name. None of them is our helper, with or without helpers.
for guard_helpers in 0 1; do
  for kind in agentic-engineering:lane-helper other:lane-helper Lane-Helper; do
    guard 2 "starting ${kind} with ${guard_helpers}" '' '' Agent "{\"subagent_type\":\"${kind}\"}"
    for tool in Write Bash Read; do guard 2 "${kind} using ${tool} with ${guard_helpers}" a1 "${kind}" "${tool}" "{\"file_path\":\"${helper_root}/one/a\"}"; done
  done
done
guard_helpers=1
guard 2 "starting the plugin's own surveyor, which lacks this project's rules" '' '' Agent '{"subagent_type":"agentic-engineering:portfolio-surveyor"}'
guard 2 'waking a finished helper' '' '' SendMessage '{"to":"a1","message":"go on"}'
guard 0 'the Engineer runs a command' '' '' Bash '{"command":"git push"}'
for kind in lane-helper portfolio-surveyor platform-security-surveyor; do guard 0 "starting ${kind}" '' '' Agent "{\"subagent_type\":\"${kind}\"}"; done
for kind in '{}' '{"subagent_type":"general-purpose"}' '{"subagent_type":"Explore"}' '{"subagent_type":7}'; do guard 2 "starting ${kind}" '' '' Agent "${kind}"; done
guard 2 'starting a workflow' '' '' Workflow '{}'
guard 2 'a helper of another kind' a1 general-purpose Read '{}'
guard 0 'a surveyor reading' a1 portfolio-surveyor Bash '{"command":"gh api x"}'
for tool in Read Grep Glob; do guard 0 "a helper using ${tool}" a1 lane-helper "${tool}" '{}'; done
for tool in Bash Monitor WebFetch Agent Workflow Skill NotebookEdit SendMessage mcp__github__merge; do guard 2 "a helper using ${tool}" a1 lane-helper "${tool}" '{"command":"true"}'; done
writes 0 'a file in its folder' a1 "${helper_root}/one/a"
writes 0 'a new file in a new folder' a1 "${helper_root}/one/new/deep/b"
writes 2 'a second folder' a1 "${helper_root}/two/a"
writes 2 "another helper's folder" a2 "${helper_root}/one/a"
writes 0 'a folder of its own' a2 "${helper_root}/two/a"
for path in "${work}/guard/outside/a" "${helper_root}/one/link/a" "${helper_root}/one/filelink" "${helper_root}/one/hardlink" \
  "${helper_root}/one/../two/a" "${helper_root}/one.until" "${helper_root}/.bound/folder-one" "${helper_root}/one/.git" \
  "${helper_root}/one/.GIT/config" "${helper_root}/one/sub/.git/hooks/x" one/a "" "${helper_root}/one"$'\n'"/a"; do
  writes 2 "the path '${path}'" a1 "${path}"
done
writes 2 'a folder that is no checkout' a3 "${helper_root}/plain/a"
rm "${helper_root}/three.until"
writes 2 'a task without an end' a3 "${helper_root}/three/a"
for end in "$(date +%s)" 'soon' ''; do
  printf '%s\n' "${end}" >"${helper_root}/one.until"
  writes 2 "a task that ends at '${end}'" a1 "${helper_root}/one/a"
done
guard_started="$(($(date +%s) - 10801))"
guard 2 'a helper after three hours' '' '' Agent '{"subagent_type":"lane-helper"}'
guard 0 'a command after three hours' '' '' Bash '{"command":"true"}'
guard_started=''
guard 2 'a run that does not know its start' '' '' Agent '{"subagent_type":"lane-helper"}'
guard_helpers=0
guard 2 'a helper in a lane without' '' '' Agent '{"subagent_type":"lane-helper"}'
guard 2 'a helper that writes in a lane without' a1 lane-helper Read '{}'
guard 0 'a message in a lane without helpers' '' '' SendMessage '{}'
guard 0 'another helper in a lane without' '' '' Agent '{"subagent_type":"Explore"}'
guard 0 'another helper working in a lane without' a1 Explore Bash '{}'
for broken in '' '{' '{}' '[]' '{"tool_name":"Bash","agent_id":7}'; do
  got=0
  printf '%s' "${broken}" | sh "${context}/lane-helper-guard" >/dev/null 2>&1 || got=$?
  [[ "${got}" == 2 ]] || fail "guard: the call '${broken}' was not refused"
done
[[ "$(args pace-no-fallback)" != *fallback* ]] || fail 'a lane without a fallback got one from its pace'
# The transcript says which model serves the run and how it was chosen: kagent keeps a run's text, not
# its model. The line is added where Claude Code starts and before a main-thread reply from another
# model, as text no model call produced, and the note it is read from does not outlive the run.
init='{"type":"system","subtype":"init","session_id":"s-1","model":"MODEL"}'
start='{"type":"stream_event","event":{"type":"message_start","message":{"model":"MODEL"}},"parent_tool_use_id":PARENT}'
said() { grep -Fq "\"model\":\"<synthetic>\",\"content\":[{\"type\":\"text\",\"text\":\"\\n[lane] $2\\n\"}]},\"parent_tool_use_id\":null,\"session_id\":\"s-1\"}" "${work}/$1/out"; }
note_gone() { [[ -z "$(find "${work}/tmp" -mindepth 1)" ]]; }
mkdir -p "${work}/said-moved" "${work}/said-kept"
printf '%s' '{"is_error":true,"result":"Usage \"limit\" reached sk-ant-oat01-Abc_def-0123456789abcdef"}' >"${work}/said-moved/probe"
LANE_FALLBACK_MODEL=claude-opus-5-5 STUB_PROBE_EXIT=1 STUB_STREAM="${init/MODEL/claude-opus-5-5}" \
  call said-moved "${sign_in}" -p --model claude-fable-5-2
eventually 'a run moved to the fallback did not say so in its transcript' said said-moved \
  "the run starts on claude-opus-5-5 (asked for claude-fable-5-2; its allowance check answered 'error: Usage limit reached [redacted]', so the run moved to claude-opus-5-5)"
printf '%s' '{"is_error":false,"result":"ok"}' >"${work}/said-kept/probe"
stream="${init/MODEL/claude-fable-5-2}
${start/MODEL/claude-fable-5-2}
${start/MODEL/claude-haiku-5-5}
${start/MODEL/claude-opus-5-5}
{\"type\":\"assistant\",\"message\":{\"model\":\"claude-sonnet-5-5\",\"content\":[{\"type\":\"text\",\"text\":\"says \\\"model\\\":\\\"claude-x\\\"\"}]},\"parent_tool_use_id\":null}
{\"type\":\"result\",\"subtype\":\"success\"}"
stream="${stream/PARENT/null}"
stream="${stream/PARENT/\"toolu_1\"}"
stream="${stream/PARENT/null}"
LANE_FALLBACK_MODEL=claude-opus-5-5 STUB_STREAM="${stream}" call said-kept "${sign_in}" -p --model claude-fable-5-2
eventually 'a run that kept its model did not say so in its transcript' said said-kept \
  "the run starts on claude-fable-5-2 (asked for claude-fable-5-2; its allowance check answered 'ok'; claude-opus-5-5 is the fallback)"
eventually 'a reply served by the fallback was not named in the transcript' said said-kept 'this reply is served by claude-opus-5-5'
eventually 'a whole reply from another model was not named in the transcript' said said-kept 'this reply is served by claude-sonnet-5-5'
[[ "$(grep -c '"<synthetic>"' "${work}/said-kept/out")" == 4 ]] ||
  fail "the transcript named a model for a subagent's reply, the same model twice, or a model a reply only mentions: $(cat "${work}/said-kept/out")"
named="$(grep -n 'served by claude-opus-5-5' "${work}/said-kept/out" | cut -d: -f1)"
[[ "$(sed -n "$((named + 1))p" "${work}/said-kept/out")" == "$(printf '%s\n' "${stream}" | sed -n 4p)" ]] ||
  fail "the model was not named right before the reply it serves: $(cat "${work}/said-kept/out")"
eventually 'the note on how the model was chosen outlived the run' note_gone
# The transcript also names the reasoning level. An Agent can have its own, which wins over the
# harness's, and a table the harness cannot read stops the run before the sign-in is asked for.
eventually 'the transcript does not name the reasoning level' said said-kept 'this turn ran at xhigh effort'
LANE_MODEL_EFFORTS='{}' STUB_EFFORT=low STUB_STREAM="${init}" call own-effort "${sign_in}" -p --model claude-opus-5-5
eventually "the transcript does not name the Agent's own reasoning level" said own-effort 'this turn ran at low effort'
grep -qx 'CLAUDE_CODE_EFFORT_LEVEL=low' "${work}/own-effort/env" || fail "an Agent did not get its own reasoning level"
LANE_MODEL_EFFORTS='{}' STUB_STREAM="${init}" call harness-effort "${sign_in}" -p --model claude-opus-5-5
eventually "an Agent without its own reasoning level lost the harness's" said harness-effort 'this turn ran at xhigh effort'
LANE_MODEL_EFFORTS=wrong call wrong-effort "${sign_in}" -p --model claude-opus-5-5
[[ "${status}" != 0 && ! -e "${work}/wrong-effort/env" && ! -e "${work}/wrong-effort/curl" ]] ||
  fail 'a run started although its reasoning level could not be read'
no_effort="$(printf '%s\n' "${init}" | env -u CLAUDE_CODE_EFFORT_LEVEL sh "${context}/lane-redact" --stream)"
[[ "${no_effort}" == *'this turn ran at unknown effort'* ]] ||
  fail 'a run without a reasoning level does not say so'
# Right before the event that ends the turn, the transcript says how many tokens the turn used.
# Claude Code counts the session, so a resumed one starts from its last cost-state line. A count
# that is not whole leaves the line out, and the end of a background task is not the turn's.
counts() { printf '{"inputTokens":%d,"cacheReadInputTokens":%d,"cacheCreationInputTokens":%d,"outputTokens":%d}' "$@"; }
ended="{\"type\":\"result\",\"subtype\":\"success\",\"modelUsage\":{\"a\":$(counts 10 3000000 40 20),\"b\":$(counts 1 3 4 2)}}"
STUB_STREAM="${init}
${ended/\"subtype\"/\"origin\":{\"kind\":\"task-notification\"\},\"subtype\"}
${ended}" call tokens "${sign_in}" -p --model claude-opus-5-5
eventually "the transcript does not say what the turn used" said tokens 'this turn used 11 input, 3000003 cached, 44 written, 22 output tokens'
[[ "$(grep -c 'this turn used' "${work}/tokens/out")" == 1 ]] || fail "a background task's end was counted as the turn's"
used="$(grep -n 'this turn used' "${work}/tokens/out" | cut -d: -f1)"
[[ "$(sed -n "$((used + 1))p" "${work}/tokens/out")" == "${ended}" ]] || fail "the tokens are not named right before the turn's end"
# Claude Code does not always write an event's type first, and a background task that ends later wakes it
# again. kagent fails a run that says anything after its end, so the end comes last, with what the later reply
# used too. The same words in what a tool returned are not the end.
first="{\"modelUsage\":{\"a\":$(counts 10 3000000 40 20)},\"subtype\":\"success\",\"type\":\"result\"}"
woken="{\"modelUsage\":{\"a\":$(counts 12 3000005 40 26)},\"origin\":{\"kind\":\"task-notification\"},\"type\":\"result\"}"
returned='{"type":"user","tool_use_result":{"type":"result","modelUsage":{}},"parent_tool_use_id":null}'
STUB_STREAM="${init}
${returned}
${first}
${init}
${woken}" call woken "${sign_in}" -p --model claude-opus-5-5
eventually "the transcript does not say what a run with a later reply used" said woken 'this turn used 12 input, 3000005 cached, 40 written, 26 output tokens'
[[ "$(tail -n 1 "${work}/woken/out")" == "${first}" && "$(grep -Fxc "${first}" "${work}/woken/out")" == 1 ]] ||
  fail "a run with a later reply does not end once, at its end: $(cat "${work}/woken/out")"
[[ "$(grep -Fx -A 2 "${returned}" "${work}/woken/out")" == "${returned}
${init}
${woken}" ]] || fail "what came before and after the turn's end was held back or lost: $(cat "${work}/woken/out")"
mkdir -p "${work}/sessions/projects/one" "${work}/sessions/projects/two"
session_file="${work}/sessions/projects/one/resumed.jsonl"
printf '%s\n' "{\"type\":\"cost-state\",\"modelUsage\":{\"a\":$(counts 1 1 1 1)}}" '{"type":"user","text":"\"cost-state\""}' \
  "{\"type\":\"cost-state\",\"modelUsage\":{\"a\":$(counts 5 1000000 10 5),\"b\":$(counts 1 0 0 1)}}" >"${session_file}"
CLAUDE_CONFIG_DIR="${work}/sessions" STUB_STREAM="${init}
${ended}" call tokens-resumed "${sign_in}" -p --model claude-opus-5-5 --resume resumed
eventually "a resumed session's earlier tokens were counted again" said tokens-resumed 'this turn used 5 input, 2000003 cached, 34 written, 16 output tokens'
cp "${session_file}" "${work}/sessions/projects/two/resumed.jsonl"
CLAUDE_CONFIG_DIR="${work}/sessions" STUB_STREAM="${init}
${ended}" call tokens-unknown "${sign_in}" -p --model claude-opus-5-5 --resume resumed
eventually 'a run without a starting count did not end' grep -Fxq "${ended}" "${work}/tokens-unknown/out"
if grep -q 'this turn used' "${work}/tokens-unknown/out"; then fail 'the transcript names tokens although the starting count is unknown'; fi
partial="${init}
{\"type\":\"result\",\"modelUsage\":{\"a\":{\"inputTokens\":1}}}"
[[ "$(printf '%s\n' "${partial}" | sh "${context}/lane-redact" --stream '' '0 0 0 0')" != *'this turn used'* ]] ||
  fail 'the transcript names tokens although a figure is missing'
# The plan's week is named once, right before the tokens, from the last event that names it. Only a whole
# figure of the whole week counts.
week() { printf '%s\n' "${init}" "$@" "${ended/\"subtype\"/\"origin\":{\"kind\":\"task-notification\"\},\"subtype\"}" "${ended}" |
  sh "${context}/lane-redact" --stream '' '0 0 0 0' | grep -o "the plan's week is [^\\\\]*" || :; }
limit() { printf '{"type":"rate_limit_event","rate_limit_info":%s}' "$1"; }
[[ "$(week "$(limit '{"rateLimitType":"seven_day","utilization":0.4,"resetsAt":1799021457}')" \
  "$(limit '{"rateLimitType":"five_hour","utilization":0.9,"resetsAt":1,"unifiedWindows":{"seven_day":{"utilization":0.4125,"resetsAt":1799021457}}}')" \
  "$(limit '{"rateLimitType":"five_hour","utilization":0.9,"resetsAt":1799021457}')")" == "the plan's week is 41.3% used and ends 2027-01-04T00:10:57Z" ]] ||
  fail "the transcript does not name the plan's week once"
[[ -z "$(week)$(week "$(limit '{"rateLimitType":"seven_day","status":"allowed","resetsAt":1799021457}')")$(
  week "$(limit '{"rateLimitType":"five_hour","utilization":0.9,"resetsAt":1,"unifiedWindows":{"seven_day_opus":{"utilization":0.4,"resetsAt":1799021457}}}')"
)" ]] ||
  fail "the transcript names a week the provider did not"
# An Agent bound without a role gets the sign-in and nothing else of the lane: no plugin, checkout, role,
# state store, GitHub token, cluster view, helpers or pace. It reads the switch without a credential.
plain() {
  local name="$1"
  shift
  LANE_MEMORY_STORE_BINDINGS='[]' LANE_PLUGIN_OCI="${native_image}" GH_TOKEN=x GITHUB_TOKEN=x KUBECONFIG=/x LANE_HELPERS=2 \
    LANE_SWITCH_URL_WITHOUT_ROLE="${plain_switch-http://switch.test/plain}" \
    LANE_FALLBACK_MODEL=claude-opus-5-1 LANE_PACE_LEAD=6h LANE_AGENT_ROLE=agentic-engineer LANE_MEMORY_STORE_ORIGIN="${state_origin}" \
    LANE_PORTFOLIO_MEMORY_URL=https://memory.test/mcp KAGENT_SCHEDULED_INVOCATION=x call "${name}" "${sign_in}" "$@"
}
STUB_BINDING="- - ${address%/token}" plain plain -p --model claude-opus-5-5 --setting-sources "" --plugin-dir /given --output-format stream-json
[[ "${status}" == 0 ]] || fail "a run without a role failed: $(cat "${work}/plain/err")"
[[ "$(args plain)" == "-p|--model|claude-opus-5-5|--output-format|stream-json|--disallowedTools|WebSearch,WebFetch|--strict-mcp-config|--setting-sources||" ]] ||
  fail "a run without a role got other arguments: $(args plain)"
grep -qx "PWD=${work}/data/workspace/task" "${work}/plain/env" || fail 'a run without a role did not start in its own folder'
if grep -E '^(GH_TOKEN|GITHUB_TOKEN|KUBECONFIG|LANE_(AGENT_ROLE|FALLBACK_MODEL|HELPER.*|MEMORY_STORE_ORIGIN|PACE.*|PLUGIN_OCI|PORTFOLIO_MEMORY_URL))=' "${work}/plain/env"; then
  fail 'a run without a role got something of the lane'
fi
[[ ! -e "${work}/plain/probe-args" ]] || fail 'a run without a role asked about its allowance to choose a model'
[[ ! -e "${work}/plain/state-origin" ]] || fail 'a run without a role went through a state store'
if grep -q Authorization "${work}/plain/curl-switch"; then fail 'a run without a role asked for the switch with a credential'; fi
grep -qx http://switch.test/plain "${work}/plain/curl-switch" || fail 'a run without a role read the switch elsewhere'
plain_switch='' STUB_BINDING="- - ${address%/token}" plain plain-blind -p
[[ "${status}" != 0 && ! -e "${work}/plain-blind/curl-switch" && ! -e "${work}/plain-blind/env" ]] ||
  fail 'a run without a role started without a switch of its own'
clean_env plain
grep -qx "CLAUDE_CODE_OAUTH_TOKEN=${sign_in}" "${work}/plain/env" || fail 'the sign-in did not reach a run without a role'
STUB_SWITCH='{"state":"closed"}' STUB_BINDING="- - ${address%/token}" plain plain-off -p
[[ "${status}" != 0 && ! -e "${work}/plain-off/env" ]] || fail 'a run without a role started in a lane that is switched off'
# One that is named has no built-in tool. The others keep theirs, and without a name nothing starts.
for lane_named in "agentic-engineer/mail-reader yes" "agentic-engineer/mail-reader-2 no"; do
  OTEL_RESOURCE_ATTRIBUTES="a=b,gen_ai.main_agent.id=${lane_named%% *},c=d" LANE_AGENTS_WITHOUT_TOOLS=agentic-engineer/other,agentic-engineer/mail-reader \
    STUB_BINDING="- - ${address%/token}" plain "tools-${lane_named##* }" -p
  [[ "${status}" == 0 ]] || fail "a run of ${lane_named%% *} failed: $(cat "${work}/tools-${lane_named##* }/err")"
done
[[ "$(args tools-yes)" == "-p|--disallowedTools|WebSearch,WebFetch|--tools||--strict-mcp-config|--setting-sources||" ]] ||
  fail "an Agent without tools got other arguments: $(args tools-yes)"
[[ "$(args tools-no)" != *--tools* ]] || fail "an Agent that is not named lost its tools"
OTEL_RESOURCE_ATTRIBUTES=a=b LANE_AGENTS_WITHOUT_TOOLS=agentic-engineer/mail-reader STUB_BINDING="- - ${address%/token}" plain tools-unknown -p
[[ "${status}" != 0 && ! -e "${work}/tools-unknown/env" ]] || fail 'a run of an unknown Agent started although some Agents may have no tools'
STUB_BINDING='- - http://other.test' plain plain-other -p
[[ "${status}" != 0 && ! -e "${work}/plain-other/curl" && ! -e "${work}/plain-other/env" ]] ||
  fail "a run without a role took a sign-in its entry does not name"
# Nothing is asked when the run already names the fallback, names no model, or has no fallback.
LANE_FALLBACK_MODEL=claude-opus-5-5 call same "${sign_in}" -p --model claude-opus-5-5
[[ "${status}" == 0 && ! -e "${work}/same/probe-args" && "$(args same)" == "-p|--model|claude-opus-5-5|--plugin-dir|${plugin}|--strict-mcp-config|--setting-sources|project|" ]] ||
  fail "a run on the fallback model was changed: $(args same)"
LANE_FALLBACK_MODEL=claude-opus-5-5 call unnamed "${sign_in}" -p
[[ "${status}" == 0 && ! -e "${work}/unnamed/probe-args" && "$(args unnamed)" == "-p|--plugin-dir|${plugin}|--strict-mcp-config|--setting-sources|project|" ]] ||
  fail "a run that names no model was changed: $(args unnamed)"
[[ ! -e "${work}/sources/probe-args" ]] || fail 'a harness without a fallback asked about the allowance'
for given in claude- 'claude-opus 5' gpt-6 --model 'claude-x --tools=Write'; do
  LANE_FALLBACK_MODEL="${given}" call bad-fallback "${sign_in}" -p --model x
  [[ "${status}" != 0 && ! -e "${work}/bad-fallback/env" ]] || fail "a run started with the fallback ${given}"
done
refused=0
for given in "--settings=${work}/given.json" "--settings ${work}/given.json --settings ${work}/given.json" --settings --setting-sources \
  -- '--tools Write' '--allowedTools Write' '--add-dir /data' '--setting-sources=project' '--mcp-debug' '--model' 'a-prompt' '--bare' \
  '--fallback-model claude-opus-5-5' '--resume --tools=Write --resume x' '--resume --tools=Write' '--model --' '--resume x --resume y' '--plugin-dir -x' '--settings -x'; do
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
grep -Fxq "  trap '' HUP INT TERM" "${wrapper}" || fail 'a cancel of the group ends the watch'

# A cancel of the group while the allowance is being asked about ends the question too.
mkdir -p "${work}/asking"
: >"${work}/asking/probe-wait"
set -m
LANE_FALLBACK_MODEL=claude-opus-5-5 call asking "${sign_in}" -p --model claude-fable-5-2 &
asking=$!
set +m
eventually 'the allowance was not asked about' test -s "${work}/asking/probe-pid"
asked="$(cat "${work}/asking/probe-pid")"
kill -TERM -- "-${asking}" 2>/dev/null || fail 'the run has no group of its own'
wait "${asking}" 2>/dev/null || true
question_gone() { ! kill -0 "${asked}" 2>/dev/null; }
eventually 'a cancelled run left its question about the allowance running' question_gone
[[ ! -e "${work}/asking/args" ]] || fail 'a run that was cancelled while it asked about the allowance started'
rm -f "${work}/asking/probe-wait"
# The cancel ends the group at once; the wrapper removes the folder as it ends.
folder_gone() {
  local left
  for left in "${work}/tmp"/lane-probe.*; do
    [[ ! -e "${left}" ]] || return 1
  done
}
eventually 'a cancel while the allowance was asked about left its empty folder behind' folder_gone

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

# The image's `codex` wrapper runs a bound app-server through lane-state with its role's store, and
# with the sign-in's store when the binding names one; every other call reaches Codex unchanged.
cp "${plugin}/agents/agent-improver.agent.md" "${native_plugin}/agents/"
cat >"${work}/codex-lane-state" <<'SH'
#!/bin/sh
if [ "$1" = --resolve-binding ]; then
  printf '%s\n' "${STUB_BINDING}"
  exit 0
fi
printf '%s\n' "${LANE_CODEX_CHECKOUT:-}" >"${STUB_WORKSPACE}"
[ -z "${STUB_ENV:-}" ] || env >"${STUB_ENV}"
printf '%s' "${LANE_PACE_LEAD-unset}${LANE_SEND_BACK+ back}${LANE_HELPERS+ helpers}" >"${STUB_ARGS}.pace"
printf '%s|' lane-state "$@" >"${STUB_ARGS}"
SH
cat >"${work}/codex-real" <<'SH'
#!/bin/sh
printf '%s|' codex "$@" >"${STUB_ARGS}"
SH
chmod +x "${work}/codex-lane-state" "${work}/codex-real"
codex_checkout="${work}/codex-workspace/monorepo"
codex_plugin="${work}/codex-data/kagent/agentic-engineering"
sed -e "s|/usr/local/bin/lane-state|${work}/codex-lane-state|g" -e "s|/usr/local/bin/codex|${work}/codex-real|g" \
  -e "s|/opt/kagent-lane/bootstrap|${work}/lane-bootstrap|g" \
  -e "s|/data/workspace/monorepo|${codex_checkout}|g" -e "s|/data/kagent/agentic-engineering|${codex_plugin}|g" \
  -e "s|https://github.com/devantler-tech/monorepo.git|file://${work}/source|g" \
  "${context}/codex" >"${work}/codex"
grep -q "${work}/codex-real" "${work}/codex" || fail 'the stub could not stand in for Codex'
role_store=http://agentic-engineer-lane-store.agentic-engineer.svc.cluster.local:8080
sign_in_store=http://openai-sign-in.kagent-credentials.svc.cluster.local:8080
codex_call() {
  STUB_ARGS="${work}/codex-args" STUB_WORKSPACE="${work}/codex-cwd" LANE_PLUGIN_OCI="${native_image}" \
    sh "${work}/codex" "$@" || fail "the Codex wrapper failed: $*"
  cat "${work}/codex-args"
}
[[ "$(LANE_MEMORY_STORE_BINDINGS='[]' STUB_BINDING="agentic-engineer ${role_store}" codex_call app-server --stdio)" == "lane-state|${role_store}|--codex-stdio|${work}/codex-real|app-server|--stdio|" ]] ||
  fail 'an API binding did not run app-server through its role store alone'
[[ "$(cat "${work}/codex-cwd")" == "${codex_checkout}" &&
"$(git -C "${codex_checkout}" rev-parse --show-toplevel)" == "$(cd "${codex_checkout}" && pwd -P)" &&
-f "${codex_checkout}/AGENTS.md" ]] ||
  fail 'a bound Codex run did not prepare a complete portfolio checkout before app-server'
[[ "$(readlink "${codex_plugin}")" == "${native_plugin}" ]] ||
  fail 'a bound Codex run did not expose the reviewed plugin from its immutable OCI mount'
[[ "$(LANE_MEMORY_STORE_BINDINGS='[]' STUB_BINDING="agent-improver ${role_store} ${sign_in_store}" codex_call app-server --stdio)" == "lane-state|${role_store}|--codex-stdio|--sign-in|${sign_in_store}|${work}/codex-real|app-server|--stdio|" ]] ||
  fail 'a plan binding did not run app-server with its sign-in store'
# An Agent without a role gets its sign-in and nothing of a role: no store, plugin or checkout, and
# not the placeholder of a GitHub token. A role's run keeps them, so the check can fail.
without_role_leaks() {
  grep -E '^(GH_TOKEN|GITHUB_TOKEN|KUBECONFIG|LANE_[A-Z_]*)=|lane-store' "$1"
}
rm "${codex_plugin}"
mv "${codex_checkout}" "${codex_checkout}.kept"
export GH_TOKEN=kagent-credential-injected KUBECONFIG=/opt/kagent-lane/kubeconfig
bindings="[{\"agent\":\"agents/engineer\",\"role\":\"agentic-engineer\",\"origin\":\"${role_store}\"}]"
[[ "$(LANE_MEMORY_STORE_BINDINGS="${bindings}" LANE_MEMORY_DIR=/memory LANE_AGENT_ROLE=agentic-engineer \
  GITHUB_TOKEN=x LANE_CODEX_CHECKOUT=x LANE_MEMORY_SAVE_MODE=snapshot LANE_MEMORY_STORE_ORIGIN=x STUB_ENV="${work}/codex-env" \
  STUB_BINDING="- - ${sign_in_store}" codex_call app-server --stdio)" == "lane-state|--without-role|${sign_in_store}|${work}/codex-real|-c|web_search=\"disabled\"|app-server|--stdio|" ]] ||
  fail 'an Agent without a role did not run app-server with its sign-in alone'
if without_role_leaks "${work}/codex-env"; then fail 'an Agent without a role was given something of a role'; fi
[[ ! -e "${codex_plugin}" && ! -L "${codex_plugin}" && ! -e "${codex_checkout}" ]] ||
  fail 'an Agent without a role got the plugin or the portfolio checkout'
mv "${codex_checkout}.kept" "${codex_checkout}"
LANE_MEMORY_STORE_BINDINGS="${bindings}" STUB_ENV="${work}/codex-role-env" STUB_BINDING="agentic-engineer ${role_store}" \
  codex_call app-server --stdio >/dev/null
for kept in GH_TOKEN=kagent-credential-injected KUBECONFIG=/opt/kagent-lane/kubeconfig "LANE_CODEX_CHECKOUT=${codex_checkout}"; do
  grep -Fxq "${kept}" "${work}/codex-role-env" || fail "a run with a role lost ${kept%%=*}"
done
without_role_leaks "${work}/codex-role-env" >/dev/null || fail 'test control: the check for a role'\''s things finds none in its run'
unset GH_TOKEN KUBECONFIG
# Only a turn the driver names as scheduled is paced or has helpers, and only the Engineer's.
# The API's lane has no sign-in and no weekly limit.
for case in 'agentic-engineer:1:plan:6h back helpers' agentic-engineer:1::unset agentic-engineer::plan:unset agent-improver:1:plan:unset; do
  IFS=: read -r role scheduled plan want <<<"${case}"
  LANE_PACE_LEAD=6h LANE_SEND_BACK=3 LANE_HELPERS=2 LANE_TURN_SCHEDULED="${scheduled}" LANE_MEMORY_STORE_BINDINGS='[]' STUB_BINDING="${role} ${role_store}${plan:+ ${sign_in_store}}" \
    codex_call app-server --stdio >/dev/null
  [[ "$(cat "${work}/codex-args.pace")" == "${want}" ]] || fail "the pace of a Codex run (${case}) is $(cat "${work}/codex-args.pace")"
done
# shellcheck disable=SC2016 # the schedule's own text
grep -Fq 'prompt="Scheduled run of the devantler-tech $role:' "${root}/k8s/providers/hetzner/infrastructure/services/agent-schedules/job-schedule-agents.yaml" ||
  fail "the schedules' prompt is not the one the Codex driver knows"
grep -Fq 'strings.HasPrefix(turn.Prompt, "Scheduled run of the devantler-tech ")' "${context}/codex-terminal-frame.patch" ||
  fail "the Codex driver does not know the schedules' prompt"
[[ "$(LANE_MEMORY_STORE_BINDINGS='[]' codex_call --version)" == "codex|--version|" ]] ||
  fail 'a call other than app-server did not reach Codex unchanged'
mkdir "${work}/unsupported-ps"
cat >"${work}/unsupported-ps/ps" <<'SH'
#!/bin/sh
exit 1
SH
chmod +x "${work}/unsupported-ps/ps"
if refusal="$(PATH="${work}/unsupported-ps:${PATH}" LANE_MEMORY_STORE_BINDINGS='[]' \
  STUB_BINDING="agentic-engineer ${role_store}" STUB_ARGS="${work}/unsupported-ps-args" \
  STUB_WORKSPACE="${work}/unsupported-ps-cwd" LANE_PLUGIN_OCI="${native_image}" \
  sh "${work}/codex" app-server --stdio 2>&1)"; then
  fail 'a runner without process start times reached app-server'
fi
[[ ! -e "${work}/unsupported-ps-args" && "${refusal}" == 'agent bootstrap: cannot verify process start time for worktree claims' ]] ||
  fail 'a missing process start time was not reported before inference'
mkdir -p "${codex_checkout}/.codex"
touch "${codex_checkout}/.codex/config.toml"
rm "${work}/codex-args"
if refusal="$(LANE_MEMORY_STORE_BINDINGS='[]' STUB_BINDING="agentic-engineer ${role_store}" \
  STUB_ARGS="${work}/codex-args" LANE_PLUGIN_OCI="${native_image}" sh "${work}/codex" app-server --stdio 2>&1)"; then
  fail 'a portfolio checkout with a Codex configuration reached app-server'
fi
[[ ! -e "${work}/codex-args" && "${refusal}" == 'codex: the portfolio checkout lacks its contract or sets Codex configuration' ]] ||
  fail 'a portfolio-local Codex configuration did not stop the bound run before inference'

grep -Fq 'bash scripts/tests/test-kagent-claude-harness-wrapper.sh' "${root}/.github/workflows/ci.yaml" ||
  fail 'CI does not run this test'

completed=1
printf 'kagent Claude harness wrapper: PASS\n'
