#!/usr/bin/env bash
# Run the shipped Kyverno CLI installer against a fixture release: it must install
# only bytes that match the pin of the runner's own architecture. Every workflow
# must use it instead of an installer that does not retry a lost download (#6065).
set -euo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
work="$(mktemp -d "${TMPDIR:-/tmp}/test-setup-kyverno-cli.XXXXXX")"
trap 'rm -rf -- "${work}"' EXIT
fail() {
  printf 'FAIL: %s\n' "$*" >&2
  exit 1
}

mkdir -p "${work}/bin" "${work}/scripts" "${work}/runner" "${work}/release"
cp "${root}/.github/scripts/release-asset-download.shlib" "${work}/scripts/"

cat >"${work}/bin/curl" <<'CURL'
#!/usr/bin/env bash
set -euo pipefail
output='' url=''
while [ "$#" -gt 0 ]; do
  case "$1" in
    --output) output=$2; shift 2 ;;
    --connect-timeout | --retry | --retry-delay | --retry-max-time | --proto | --proto-redir | --write-out) shift 2 ;;
    -*) shift ;;
    *) url=$1; shift ;;
  esac
done
printf '%s\n' "${url}" >"${TEST_URL}"
[[ -z "${TEST_LOST:-}" ]] || { printf partial >"${output}"; exit 7; }
cp "${TEST_ASSET}" "${output}"
printf 200
CURL
cat >"${work}/bin/uname" <<'UNAME'
#!/usr/bin/env bash
case "$1" in -s) echo "${TEST_OS}" ;; -m) echo "${TEST_ARCH}" ;; *) exit 2 ;; esac
UNAME
chmod +x "${work}/bin/curl" "${work}/bin/uname"

printf '#!/usr/bin/env bash\necho fixture kyverno "$@"\n' >"${work}/release/kyverno"
tar -czf "${work}/asset" -C "${work}/release" kyverno
served="$(sha256sum "${work}/asset" | cut -d ' ' -f 1)"
absent="$(printf '%064d' 0)"

# run OS ARCH AMD64_PIN ARM64_PIN [RELEASE]
run() {
  sed -e "s|^KYVERNO_CLI_SHA256=.*|KYVERNO_CLI_SHA256=\"$3\"|" \
    -e "s|^KYVERNO_CLI_ARM64_SHA256=.*|KYVERNO_CLI_ARM64_SHA256=\"$4\"|" \
    "${root}/.github/scripts/setup-kyverno-cli.sh" >"${work}/scripts/setup-kyverno-cli.sh"
  grep -qx "KYVERNO_CLI_SHA256=\"$3\"" "${work}/scripts/setup-kyverno-cli.sh" || fail 'the amd64 pin was not replaced'
  grep -qx "KYVERNO_CLI_ARM64_SHA256=\"$4\"" "${work}/scripts/setup-kyverno-cli.sh" || fail 'the arm64 pin was not replaced'
  rm -rf "${work}/runner/reviewed-kyverno-cli" "${work}/url"
  : >"${work}/path"
  PATH="${work}/bin:${PATH}" RUNNER_TEMP="${work}/runner" GITHUB_PATH="${work}/path" GITHUB_TOKEN='' \
    KYVERNO_RELEASE="${5-v9.8.7}" TEST_OS="$1" TEST_ARCH="$2" TEST_ASSET="${work}/asset" TEST_URL="${work}/url" \
    bash "${work}/scripts/setup-kyverno-cli.sh" >"${work}/log" 2>&1
}
refused() {
  [[ ! -e "${work}/runner/reviewed-kyverno-cli" && ! -s "${work}/path" ]] || fail "$1 was installed"
}

for case in "x86_64 x86_64 ${served} ${absent}" "aarch64 arm64 ${absent} ${served}"; do
  read -r arch asset amd64_pin arm64_pin <<<"${case}"
  run Linux "${arch}" "${amd64_pin}" "${arm64_pin}" || fail "${arch}: matching bytes were refused: $(cat "${work}/log")"
  [[ "$("${work}/runner/reviewed-kyverno-cli/kyverno")" == 'fixture kyverno' ]] || fail "${arch}: the CLI was not installed"
  [[ "$(cat "${work}/path")" == "${work}/runner/reviewed-kyverno-cli" ]] || fail "${arch}: the CLI is not on the path"
  [[ "$(cat "${work}/url")" == *"/kyverno/kyverno/releases/download/v9.8.7/kyverno-cli_v9.8.7_linux_${asset}.tar.gz" ]] ||
    fail "${arch}: the wrong asset was downloaded"
  # Only the other architecture's pin matches.
  if run Linux "${arch}" "${arm64_pin}" "${amd64_pin}"; then fail "${arch}: a digest mismatch was accepted"; fi
  grep -Fq 'Kyverno CLI digest mismatch' "${work}/log" || fail "${arch}: refused for another reason"
  refused "${arch}: a mismatched download"
done

for platform in 'Linux riscv64' 'Darwin aarch64'; do
  read -r os arch <<<"${platform}"
  if run "${os}" "${arch}" "${served}" "${served}"; then fail "${platform} has no pin but was accepted"; fi
  [[ ! -e "${work}/url" ]] || fail "${platform} started a download"
  refused "${platform}"
done

if TEST_LOST=yes run Linux x86_64 "${served}" "${served}"; then fail "a lost download was accepted"; fi
refused "a lost download"

for release in '' main '1.2.3' 'v1.2.3/../../v1.2.4'; do
  if run Linux x86_64 "${served}" "${served}" "${release}"; then fail "release '${release}' was accepted"; fi
  [[ ! -e "${work}/url" ]] || fail "release '${release}' started a download"
  refused "release '${release}'"
done

# The pins name the release they belong to, so a version change without new pins is visible in review.
GITHUB_OUTPUT="${work}/version" bash "${root}/.github/scripts/kyverno-version.sh"
release="$(sed -n 's/^release=//p' "${work}/version")"
for asset in x86_64 arm64; do
  grep -qx "# kyverno-cli_${release}_linux_${asset}.tar.gz" "${root}/.github/scripts/setup-kyverno-cli.sh" ||
    fail "the ${asset} pin does not name ${release}; update both pins with the version"
done

# The production restore job checks out main, so it may keep the old action, with
# its comment, until setup-kyverno-cli.sh is on main.
others="$(
  find "${root}/.github" -type f \( -name "*.yaml" -o -name "*.yml" \) -exec awk '
    /uses:[[:space:]]*["'"'"']?kyverno\/action-install-cli/ && previous !~ /only once that script is on main/ {
      print FILENAME ":" FNR
    }
    { previous = $0 }
  ' {} +
)"
[[ -z "${others}" ]] ||
  fail "install the Kyverno CLI with .github/scripts/setup-kyverno-cli.sh, which retries a lost download: ${others}"
echo 'PASS: setup-kyverno-cli installs only the bytes pinned for the runner'
