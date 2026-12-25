#!/usr/bin/env bash
# Run the engineer's pre-flight scripts inside a built harness image, as the image's own user.
#
# A run clones devantler-tech/monorepo's main and starts with these scripts, so this uses the same
# main. No credential enters the container and it has no network:
#   - the memory and disk checks, and the plugin check in the Claude image, run for real and must
#     reach a verdict. A plugin behind the monorepo's pin, or a small disk, is a verdict; only
#     UNKNOWN shows the image cannot run them. The other harnesses get their plugin at run time,
#     so there is none to check here;
#   - the draft count, cluster health and review lane checks need live services, so their own tests
#     run instead, on recorded data.
# CI cannot reproduce the memory-backed volume of the kagent sandbox, where the disk check can
# report UNKNOWN (devantler-tech/monorepo#5394).
#
# Usage: smoke-preflight.sh <image> <claude|codex|native>
set -euo pipefail

fail() {
  printf 'smoke-preflight: %s\n' "$1" >&2
  exit 1
}

[[ $# -eq 2 && -n "$1" && "$2" =~ ^(claude|codex|native)$ ]] ||
  fail 'usage: smoke-preflight.sh <image> <claude|codex|native>'
work="$(mktemp -d)"
trap 'rm -rf "${work}"' EXIT
repo="${work}/in/monorepo"
plugins="${repo}/libraries/agent-plugins"

git clone --quiet --depth 1 --branch main https://github.com/devantler-tech/monorepo.git "${repo}"
# The plugin check compares the image's plugin with the commit the monorepo pins.
pin="$(git -C "${repo}" rev-parse HEAD:libraries/agent-plugins)"
git init --quiet "${plugins}"
git -C "${plugins}" fetch --quiet --depth 1 https://github.com/devantler-tech/agent-plugins.git "${pin}"
git -C "${plugins}" checkout --quiet FETCH_HEAD

mkdir "${work}/in/memory"
printf '# Memory Index\n\n- [One](one.md) - a hook\n' >"${work}/in/memory/MEMORY.md"
printf -- '---\nname: one\ndescription: one fact\nmetadata:\n  type: project\n---\n\nA fact.\n' >"${work}/in/memory/one.md"

cat >"${work}/in/run.sh" <<'INNER'
set -uo pipefail
runtime="$1"
export HOME=/tmp/preflight/home GH_TELEMETRY=0
mkdir -p "${HOME}/out"
cd /tmp/preflight/monorepo || exit 1
scripts=.claude/scripts
# check <name> <allowed exit codes> <command...>: record a result file, so a check that never
# finished is a failure too. An allowed non-zero exit must also name its verdict.
check() {
  local name="$1" allowed="$2" rc=0
  shift 2
  timeout 900 "$@" >"${HOME}/out/${name}.log" 2>&1 || rc=$?
  printf '%s' "${rc}" >"${HOME}/out/${name}.rc"
  case " ${allowed} " in
    *" ${rc} "*)
      printf 'ok   %s (exit %s)\n' "${name}" "${rc}"
      [ "${rc}" = 0 ] || grep -m 1 -E "DRIFT|LOW" "${HOME}/out/${name}.log" || : >"${HOME}/out/failed"
      ;;
    *)
      printf 'FAIL %s (exit %s)\n' "${name}" "${rc}"
      tail -n 15 "${HOME}/out/${name}.log"
      : >"${HOME}/out/failed"
      ;;
  esac
}
names="memory-hygiene disk-preflight lane-draft-count platform-live-health review-lane-health"
if [ "${runtime}" = claude ]; then
  names="${names} plugin-definition-currency"
  pin="$(git rev-parse HEAD:libraries/agent-plugins)"
  check plugin-definition-currency "0 1" "${scripts}/plugin-definition-currency.sh" --runtime claude \
    --installed /opt/agent-plugins/agentic-engineering --gitlink "${pin}" &
else
  printf 'skip plugin-definition-currency: the %s image holds no plugin\n' "${runtime}"
fi
check memory-hygiene "0" "${scripts}/memory-hygiene.sh" --layout legacy --dir /tmp/preflight/memory &
check disk-preflight "0 1" "${scripts}/disk-preflight.sh" &
check lane-draft-count "0" bash "${scripts}/lane-draft-count.test.sh" &
check platform-live-health "0" bash "${scripts}/platform-live-health.test.sh" &
check review-lane-health "0" bash "${scripts}/review-lane-health.test.sh" &
wait
for name in ${names}; do
  [ -s "${HOME}/out/${name}.rc" ] || { printf 'FAIL %s never finished\n' "${name}"; exit 1; }
done
[ ! -e "${HOME}/out/failed" ] || exit 1
printf 'pre-flight scripts run in the %s image\n' "${runtime}"
INNER

# The files go in as a stream, so they belong to the image's user and no host folder is mounted.
COPYFILE_DISABLE=1 tar -C "${work}/in" -cf - . |
  docker run --rm --interactive --network none --entrypoint /bin/bash "$1" -c \
    'mkdir /tmp/preflight && tar -xf - -C /tmp/preflight && exec bash /tmp/preflight/run.sh "$1"' _ "$2"
