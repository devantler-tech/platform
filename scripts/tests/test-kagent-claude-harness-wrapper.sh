#!/usr/bin/env bash
# Prove the kagent lane's harness image loads the whole agentic-engineering plugin.
#
# kagent's Claude harness cannot load the plugin whole yet (kagent-dev/kagent#3388), so the image
# bakes the plugin in at a pinned agent-plugins commit and puts a `claude` wrapper where the harness
# finds Claude Code. This runs the real wrapper against a stub Claude Code: a prompt run (-p) gets
# the plugin once, every other call passes through unchanged, and arguments, input and exit status
# reach Claude Code intact. It also checks that the Dockerfile puts the plugin and Claude Code where
# the wrapper expects them, pins the plugin by commit, and that Renovate moves that commit.
set -euo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
context="${root}/scripts/kagent-claude-harness"
dockerfile="${context}/Dockerfile"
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
for tool in jq sh; do
  command -v "${tool}" >/dev/null || fail "${tool} is required"
done

real=/usr/local/libexec/claude-code/claude
plugin=/opt/agent-plugins/agentic-engineering

# The Dockerfile and the wrapper must agree on where Claude Code and the plugin live.
grep -Fq "exec ${real} \"\$@\" --plugin-dir ${plugin}" "${wrapper}" ||
  fail "the wrapper does not run ${real} with --plugin-dir ${plugin}"
grep -Fq "mv /usr/local/bin/claude ${real}" "${dockerfile}" ||
  fail "the Dockerfile does not move Claude Code to ${real}"
grep -Fq 'COPY --chmod=0755 claude /usr/local/bin/claude' "${dockerfile}" ||
  fail 'the Dockerfile does not put the wrapper where the harness finds Claude Code'
grep -Fq "COPY --from=plugin /tmp/src/plugins/agentic-engineering ${plugin}" "${dockerfile}" ||
  fail "the Dockerfile does not copy the plugin to ${plugin}"
# Every stage pinned by digest, the plugin stage and the image on one kagent harness base, and the
# plugin pinned by a full commit.
froms="$(sed -n 's/^FROM \([^ ]*\).*/\1/p' "${dockerfile}")"
while IFS= read -r from; do
  [[ "${from}" =~ @sha256:[0-9a-f]{64}$ ]] || fail "a stage is not pinned by digest: ${from}"
done <<<"${froms}"
bases="$(grep -F 'ghcr.io/kagent-dev/kagent/claude-harness:' <<<"${froms}" | sort -u || true)"
[[ "$(grep -c . <<<"${bases}")" -eq 1 ]] || fail "the plugin stage and the image do not share one base: ${bases}"
[[ "$(tail -n 1 <<<"${froms}")" == "${bases}" ]] || fail 'the image is not built on the kagent Claude harness'
# Go comes from Go's own pinned release and never downloads a toolchain: Alpine's package is too
# old for the monorepo's Go guards, and a run cannot fetch a newer one. Neither may rest on the
# image's ENV, which a run need not get: Go is linked onto the default PATH and GOTOOLCHAIN is set in
# Go's own go.env.
grep -Eq '^FROM docker\.io/library/golang:[0-9.]+-alpine@sha256:[0-9a-f]{64} AS go$' "${dockerfile}" ||
  fail 'Go does not come from a pinned upstream release'
grep -Fxq 'COPY --from=go /usr/local/go /usr/local/go' "${dockerfile}" ||
  fail 'the image does not copy the pinned Go release'
grep -Fxq "RUN ln -s /usr/local/go/bin/go /usr/local/go/bin/gofmt /usr/local/bin/ && \\" "${dockerfile}" ||
  fail 'Go is not on the default PATH'
grep -Fxq "    sed -i 's/^GOTOOLCHAIN=.*/GOTOOLCHAIN=local/' /usr/local/go/go.env && \\" "${dockerfile}" ||
  fail "Go's own go.env does not set GOTOOLCHAIN=local"
grep -Fxq "    test \"\$(env -u GOTOOLCHAIN go env GOTOOLCHAIN)\" = local && \\" "${dockerfile}" ||
  fail 'the build does not check GOTOOLCHAIN=local holds without the environment'
if grep -Eq '^ENV (PATH|GO[A-Z]*)=' "${dockerfile}"; then
  fail "Go's setup rests on the image's ENV, which a run need not get"
fi
if grep -Eq '^RUN apk add .*[[:space:]]go([[:space:]]|$)' "${dockerfile}"; then
  fail "Alpine's go package is back"
fi
grep -Eq '^ARG AGENT_PLUGINS_COMMIT=[0-9a-f]{40}$' "${dockerfile}" ||
  fail 'the plugin is not pinned by a full commit'
# shellcheck disable=SC2016 # a literal line of the Dockerfile, not an expansion
grep -Fq 'test "$(git -C /tmp/src rev-parse HEAD)" = "${AGENT_PLUGINS_COMMIT}"' "${dockerfile}" ||
  fail 'the build does not check it fetched the pinned commit'
manager="$(jq -c '[.customManagers[] | select(.depNameTemplate == "devantler-tech/agent-plugins")
  | select(.datasourceTemplate == "github-digest" and .currentValueTemplate == "main")
  | select(any(.managerFilePatterns[]; . == "/^scripts/kagent-claude-harness/Dockerfile$/"))
  | select(any(.matchStrings[]; startswith("ARG AGENT_PLUGINS_COMMIT=")))] | length' \
  "${root}/.github/renovate.json")"
[[ "${manager}" == 1 ]] || fail 'Renovate does not move the plugin commit'
# The lane's Harness runs this image, pinned by digest as kagent requires; the built-in image has
# neither the tools nor the whole plugin.
command -v yq >/dev/null || fail 'yq is required'
harness_image="$(yq '.spec.workload.image' "${root}/k8s/providers/hetzner/apps/agentic-engineer/harness.yaml")"
[[ "${harness_image}" =~ ^ghcr\.io/devantler-tech/platform-kagent-claude-harness@sha256:[0-9a-f]{64}$ ]] ||
  fail "the lane's Harness does not run this image by digest: ${harness_image}"
grep -Fq 'IMAGE: ghcr.io/devantler-tech/platform-kagent-claude-harness' "${root}/.github/workflows/publish-kagent-claude-harness.yaml" ||
  fail 'the Harness image is not the one the publish workflow builds'

# The stub Claude Code records its arguments one per line, then its input, and exits with $STUB_EXIT.
cat >"${work}/real-claude" <<'STUB'
#!/bin/sh
printf '%s\n' "$@" >"${STUB_DIR:?}/args"
cat >"${STUB_DIR}/stdin"
exit "${STUB_EXIT:-0}"
STUB
chmod +x "${work}/real-claude"
sed "s|${real}|${work}/real-claude|g" "${wrapper}" >"${work}/claude"
grep -q "${work}/real-claude" "${work}/claude" || fail 'the stub could not stand in for Claude Code'

# run <name> <input> <args...>: runs the wrapper and prints its exit status.
run() {
  local name="$1" input="$2" status=0
  shift 2
  mkdir -p "${work}/${name}"
  printf '%s' "${input}" | STUB_DIR="${work}/${name}" sh "${work}/claude" "$@" || status=$?
  printf '%s' "${status}"
}
# args <name>: the arguments Claude Code received, joined by |.
args() { tr '\n' '|' <"${work}/$1/args"; }

# A prompt run gets the plugin once, after the harness's own arguments, with its input intact.
[[ "$(run prompt '{"type":"user"}' -p --input-format stream-json --plugin-dir /data/generated/plugin \
  --resume abc)" == 0 ]] || fail 'a prompt run failed'
[[ "$(args prompt)" == "-p|--input-format|stream-json|--plugin-dir|/data/generated/plugin|--resume|abc|--plugin-dir|${plugin}|" ]] ||
  fail "a prompt run did not get the plugin exactly once: $(args prompt)"
[[ "$(cat "${work}/prompt/stdin")" == '{"type":"user"}' ]] || fail "a prompt run's input did not reach Claude Code"

# The harness's version probe, and any other call, passes through unchanged.
[[ "$(run version '' --version)" == 0 && "$(args version)" == '--version|' ]] ||
  fail "the version probe was changed: $(args version)"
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

# A harness that sets LANE_SIGN_IN_URL: the subscription sign-in, and no way to bill per token.
grep -Fxq 'COPY --chmod=0755 lane-redact /usr/local/bin/lane-redact' "${dockerfile}" ||
  fail 'the Dockerfile does not put lane-redact on PATH'
mkdir -p "${work}/bin" "${work}/tmp"
cp "${context}/lane-redact" "${work}/bin/lane-redact"
# The stub curl answers with $STUB_SIGN_IN and records what it was asked; without one it fails.
cat >"${work}/bin/curl" <<'STUB'
#!/bin/sh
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
printf '%s\n' "$@" >"${STUB_DIR}/args"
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
chmod +x "${work}/bin/curl" "${work}/bin/lane-redact" "${work}/real-claude"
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
call() {
  local name="$1" stored="$2"
  shift 2
  mkdir -p "${work}/${name}"
  status=0
  printf 'input' | env "${billing[@]}" CLAUDE_CODE_EFFORT_LEVEL=xhigh PATH="${work}/bin:${PATH}" TMPDIR="${work}/tmp" \
    STUB_DIR="${work}/${name}" STUB_SIGN_IN="${stored}" LANE_SIGN_IN_URL="${address}" \
    sh "${work}/claude" "$@" >"${work}/${name}/out" 2>"${work}/${name}/err" || status=$?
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
[[ "$(args signed-in)" == "-p|--include-partial-messages|--setting-sources||--resume|a b|--plugin-dir|${plugin}|" ]] ||
  fail "a signed-in run got other arguments: $(args signed-in)"
clean_env signed-in
grep -qx "CLAUDE_CODE_OAUTH_TOKEN=${sign_in}" "${work}/signed-in/env" || fail 'the sign-in did not reach Claude Code'
grep -qx 'CLAUDE_CODE_EFFORT_LEVEL=xhigh' "${work}/signed-in/env" || fail 'a signed-in run lost its effort'
[[ "$(head -n 3 "${work}/signed-in/curl" | tr '\n' ' ')" == '-q -fsS --max-time ' ]] || fail 'the sign-in is asked for without a limit, or with the settings of another'
grep -Fxq 'Authorization: Basic kagent-credential-injected' "${work}/signed-in/curl" ||
  fail 'the sign-in is not asked for with the placeholder the gateway replaces'
[[ "$(cat "${work}/signed-in/stdin")" == input ]] || fail "a signed-in run's input did not reach Claude Code"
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
[[ -z "$(ls -A "${work}/tmp")" ]] || fail 'a signed-in run left its pipes behind'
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
  LANE_SIGN_IN_URL=http://sign-in.test/token sh "${work}/claude" -p >/dev/null 2>&1 || status=$?
[[ "${status}" != 0 && ! -e "${work}/no-env/args" ]] || fail 'a run started without removing what bills per token'
address='' call no-address "${sign_in}" -p
[[ "${status}" != 0 && ! -e "${work}/no-address/env" ]] || fail 'a run started with an empty sign-in address'
# The long form is a prompt run too, and a call that is none never reads the sign-in or keeps a key.
call long-form "${sign_in}" --print
grep -qx "CLAUDE_CODE_OAUTH_TOKEN=${sign_in}" "${work}/long-form/env" || fail '--print is not a signed-in run'
clean_env long-form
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
