#!/usr/bin/env bash
# Run the shipped yq installer against a fixture release: it must install only
# bytes that match the pin of the runner's own architecture.
set -euo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
work="$(mktemp -d "${TMPDIR:-/tmp}/test-setup-yq.XXXXXX")"
trap 'rm -rf -- "${work}"' EXIT
fail() {
  printf 'FAIL: %s\n' "$*" >&2
  exit 1
}

mkdir -p "${work}/bin" "${work}/scripts" "${work}/runner"
cp "${root}/.github/scripts/release-asset-download.shlib" "${work}/scripts/"

cat >"${work}/bin/curl" <<'CURL'
#!/usr/bin/env bash
set -euo pipefail
output='' url=''
while [ "$#" -gt 0 ]; do
  case "$1" in
    --output) output=$2; shift 2 ;;
    --retry | --retry-delay | --retry-max-time | --proto | --proto-redir | --write-out) shift 2 ;;
    -*) shift ;;
    *) url=$1; shift ;;
  esac
done
printf '%s\n' "${url}" >"${TEST_URL}"
cp "${TEST_ASSET}" "${output}"
printf 200
CURL
cat >"${work}/bin/uname" <<'UNAME'
#!/usr/bin/env bash
case "$1" in -s) echo "${TEST_OS}" ;; -m) echo "${TEST_ARCH}" ;; *) exit 2 ;; esac
UNAME
chmod +x "${work}/bin/curl" "${work}/bin/uname"

printf '#!/usr/bin/env bash\necho fixture yq\n' >"${work}/asset"
served="$(sha256sum "${work}/asset" | cut -d ' ' -f 1)"
absent="$(printf '%064d' 0)"

# run OS ARCH AMD64_PIN ARM64_PIN
run() {
  sed -e "s|^YQ_SHA256=.*|YQ_SHA256=\"$3\"|" -e "s|^YQ_ARM64_SHA256=.*|YQ_ARM64_SHA256=\"$4\"|" \
    "${root}/.github/scripts/setup-yq.sh" >"${work}/scripts/setup-yq.sh"
  grep -qx "YQ_SHA256=\"$3\"" "${work}/scripts/setup-yq.sh" || fail 'the amd64 pin was not replaced'
  grep -qx "YQ_ARM64_SHA256=\"$4\"" "${work}/scripts/setup-yq.sh" || fail 'the arm64 pin was not replaced'
  rm -rf "${work}/runner/reviewed-yq" "${work}/url"
  : >"${work}/path"
  PATH="${work}/bin:${PATH}" RUNNER_TEMP="${work}/runner" GITHUB_PATH="${work}/path" GITHUB_TOKEN='' \
    TEST_OS="$1" TEST_ARCH="$2" TEST_ASSET="${work}/asset" TEST_URL="${work}/url" \
    bash "${work}/scripts/setup-yq.sh" >"${work}/log" 2>&1
}
refused() {
  [[ ! -e "${work}/runner/reviewed-yq" && ! -s "${work}/path" ]] || fail "$1 was installed"
}

for case in "x86_64 amd64 ${served} ${absent}" "aarch64 arm64 ${absent} ${served}"; do
  read -r arch asset amd64_pin arm64_pin <<<"${case}"
  run Linux "${arch}" "${amd64_pin}" "${arm64_pin}" || fail "${arch}: matching bytes were refused: $(cat "${work}/log")"
  [[ "$("${work}/runner/reviewed-yq/yq")" == 'fixture yq' ]] || fail "${arch}: yq was not installed"
  [[ "$(cat "${work}/path")" == "${work}/runner/reviewed-yq" ]] || fail "${arch}: yq is not on the path"
  [[ "$(cat "${work}/url")" == *"/mikefarah/yq/releases/download/v"*"/yq_linux_${asset}" ]] ||
    fail "${arch}: the wrong asset was downloaded"
  # Only the other architecture's pin matches.
  if run Linux "${arch}" "${arm64_pin}" "${amd64_pin}"; then fail "${arch}: a digest mismatch was accepted"; fi
  grep -Fq 'yq digest mismatch' "${work}/log" || fail "${arch}: refused for another reason"
  refused "${arch}: a mismatched download"
done

for platform in 'Linux riscv64' 'Darwin aarch64'; do
  read -r os arch <<<"${platform}"
  if run "${os}" "${arch}" "${served}" "${served}"; then fail "${platform} has no pin but was accepted"; fi
  [[ ! -e "${work}/url" ]] || fail "${platform} started a download"
  refused "${platform}"
done
echo 'PASS: setup-yq installs only the bytes pinned for the runner'
