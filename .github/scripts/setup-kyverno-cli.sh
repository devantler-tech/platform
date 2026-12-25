#!/usr/bin/env bash
set -euo pipefail

# Install the reviewed Kyverno CLI release named by KYVERNO_RELEASE, which every
# job reads from .github/scripts/kyverno-version.sh.
#
# This replaces kyverno/action-install-cli: that action downloads once, without
# retries, saves an error page as if it were the archive, and checks no digest.
# One lost connection therefore failed a required check (#6065).
#
# Update both SHA-256 pins together with the version in kyverno-version.sh, from
# the named release.
# kyverno-cli_v1.19.2_linux_x86_64.tar.gz
KYVERNO_CLI_SHA256="357eaf1df8bc24ddd5a73979fadeaae6a032e8710f11af264229756e4956bf4a"
# kyverno-cli_v1.19.2_linux_arm64.tar.gz
KYVERNO_CLI_ARM64_SHA256="250f2a02f143d5c6425e686b13c130d3a3ba7372dba6a7210d599d1b0dd12e92"

: "${KYVERNO_RELEASE:?KYVERNO_RELEASE must name the Kyverno release tag}"
: "${RUNNER_TEMP:?RUNNER_TEMP must name the runner temporary directory}"
: "${GITHUB_PATH:?GITHUB_PATH must name the runner path file}"

if [[ ! "${KYVERNO_RELEASE}" =~ ^v[0-9]+\.[0-9]+\.[0-9]+$ ]]; then
  echo "::error::KYVERNO_RELEASE must be a release tag such as v1.2.3." >&2
  exit 1
fi

case "$(uname -s)/$(uname -m)" in
  Linux/x86_64)
    asset="kyverno-cli_${KYVERNO_RELEASE}_linux_x86_64.tar.gz"
    expected="${KYVERNO_CLI_SHA256}"
    ;;
  Linux/aarch64)
    asset="kyverno-cli_${KYVERNO_RELEASE}_linux_arm64.tar.gz"
    expected="${KYVERNO_CLI_ARM64_SHA256}"
    ;;
  *)
    echo "::error::The Kyverno CLI pins support Linux x86_64 and Arm64 runners. Add a reviewed release digest before using another platform." >&2
    exit 1
    ;;
esac

download="$(mktemp -d "${RUNNER_TEMP}/kyverno-cli.XXXXXX")"
trap 'rm -rf -- "${download}"' EXIT

# shellcheck source=.github/scripts/release-asset-download.shlib
source "$(dirname "${BASH_SOURCE[0]}")/release-asset-download.shlib"
release_asset_download kyverno/kyverno "${KYVERNO_RELEASE}" "${asset}" "${download}/archive"

actual="$(sha256sum "${download}/archive" | cut -d " " -f 1)"
if [[ "${actual}" != "${expected}" ]]; then
  echo "::error::Kyverno CLI digest mismatch for ${asset}: expected ${expected}, got ${actual}. Refusing to install it. Review the release, then update the version in .github/scripts/kyverno-version.sh and both SHA-256 pins in .github/scripts/setup-kyverno-cli.sh together." >&2
  exit 1
fi

tar -xzf "${download}/archive" -C "${download}" kyverno
tools="${RUNNER_TEMP}/reviewed-kyverno-cli"
mkdir -p "${tools}"
install -m 0755 "${download}/kyverno" "${tools}/kyverno"
"${tools}/kyverno" version
printf '%s\n' "${tools}" >>"${GITHUB_PATH}"
