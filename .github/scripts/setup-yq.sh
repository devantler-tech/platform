#!/usr/bin/env bash
set -euo pipefail

# Install the reviewed yq release. The checks compare exact YAML coordinates, so
# every job uses this one instead of the yq that comes with the runner image.
# Building it from source took about 30 seconds in every job.
#
# Update the version AND both SHA-256 pins together, from the named release.
# renovate: datasource=github-releases depName=mikefarah/yq extractVersion=^v(?<version>.+)$
YQ_VERSION="4.55.1"
# yq_linux_amd64
YQ_SHA256="6e92be74575f4a03255b0aff9f7fcba37071a26c955387d4f62ca21ed4e190e9"
# yq_linux_arm64
YQ_ARM64_SHA256="69d0349df0e6b6bcedc7261d4672c09169505fbbbce277e4a20dcec8ee7580e9"

: "${RUNNER_TEMP:?RUNNER_TEMP must name the runner temporary directory}"
: "${GITHUB_PATH:?GITHUB_PATH must name the runner path file}"

case "$(uname -s)/$(uname -m)" in
  Linux/x86_64)
    asset=yq_linux_amd64
    expected="${YQ_SHA256}"
    ;;
  Linux/aarch64)
    asset=yq_linux_arm64
    expected="${YQ_ARM64_SHA256}"
    ;;
  *)
    echo "::error::The yq pins support Linux x86_64 and Arm64 runners. Add a reviewed release digest before using another platform." >&2
    exit 1
    ;;
esac

download="$(mktemp "${RUNNER_TEMP}/yq.XXXXXX")"
trap 'rm -f -- "${download}"' EXIT

# shellcheck source=.github/scripts/release-asset-download.shlib
source "$(dirname "${BASH_SOURCE[0]}")/release-asset-download.shlib"
release_asset_download mikefarah/yq "v${YQ_VERSION}" "${asset}" "${download}"

if ! printf '%s  %s\n' "${expected}" "${download}" | sha256sum -c - >/dev/null; then
  echo "::error::yq digest mismatch for ${asset} v${YQ_VERSION}. Refusing to install it. Review the release, then update the version and both SHA-256 pins together in .github/scripts/setup-yq.sh." >&2
  exit 1
fi

tools="${RUNNER_TEMP}/reviewed-yq"
mkdir -p "${tools}"
install -m 0755 "${download}" "${tools}/yq"
"${tools}/yq" --version
printf '%s\n' "${tools}" >>"${GITHUB_PATH}"
