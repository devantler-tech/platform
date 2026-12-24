#!/usr/bin/env bash
set -euo pipefail

if [ -z "${KSAIL_VERSION:-}" ]; then
  echo "::error::KSAIL_VERSION must be set"
  exit 1
fi

machine_arch=$(uname -m)
case "${machine_arch}" in
  x86_64) archive_arch=amd64 ;;
  aarch64) archive_arch=arm64 ;;
  *)
    printf '::error::unsupported KSail runner architecture: %s\n' "${machine_arch}" >&2
    exit 1
    ;;
esac

asset_name="ksail_${KSAIL_VERSION}_linux_${archive_arch}.tar.gz"
api_url="https://api.github.com/repos/devantler-tech/ksail/releases/tags/v${KSAIL_VERSION}"
tarball="${RUNNER_TEMP:-/tmp}/${asset_name}"
checksums="${RUNNER_TEMP:-/tmp}/ksail_${KSAIL_VERSION}_checksums.txt"
release_json="${RUNNER_TEMP:-/tmp}/ksail-release-${KSAIL_VERSION}.json"

curl_headers=(-H "Accept: application/vnd.github+json" -H "X-GitHub-Api-Version: 2022-11-28")
if [ -n "${GITHUB_TOKEN:-}" ]; then
  curl_headers+=(-H "Authorization: Bearer ${GITHUB_TOKEN}")
fi

# Downloads retry curl's transient failures (timeouts, 408, 429 and 5xx) a few times,
# because one momentary error from the release host would otherwise fail the job and,
# in a merge-group deploy, evict the pull request (#4549). Every byte is still checked
# against both digest sources below, and a persistent failure still stops here. The
# total is capped so a long server-requested wait cannot hold the job. The two release
# assets use the authenticated asset API first when GITHUB_TOKEN is set, and fall back
# to the public URL (#5942).
download() {
  curl -fsSL --retry 5 --retry-delay 3 --retry-max-time 60 "$@"
}
# shellcheck source=.github/scripts/release-asset-download.shlib
source "$(dirname "${BASH_SOURCE[0]}")/release-asset-download.shlib"

release_asset_download devantler-tech/ksail "v${KSAIL_VERSION}" "${asset_name}" "${tarball}"
release_asset_download devantler-tech/ksail "v${KSAIL_VERSION}" "ksail_${KSAIL_VERSION}_checksums.txt" "${checksums}"
download "${curl_headers[@]}" "${api_url}" -o "${release_json}"

manifest_digest=$(awk -v asset="${asset_name}" '$2 == asset {print $1}' "${checksums}")
if [ -z "${manifest_digest}" ]; then
  echo "::error::no published checksum for ${asset_name} — refusing to install unverified"
  exit 1
fi

metadata_digest=$(
  jq -r --arg asset "${asset_name}" \
    '[.assets[] | select(.name == $asset) | .digest | select(type == "string" and startswith("sha256:"))][0] // empty | sub("^sha256:"; "")' \
    "${release_json}"
)
if [ -z "${metadata_digest}" ]; then
  echo "::error::no sha256 digest for ${asset_name} in GitHub release metadata — refusing to install unverified"
  exit 1
fi

actual_digest=$(sha256sum "${tarball}" | cut -d' ' -f1)
if [ "${metadata_digest}" != "${actual_digest}" ]; then
  echo "::error::release metadata digest mismatch for ${asset_name}: expected ${metadata_digest}, got ${actual_digest}"
  exit 1
fi

if [ "${manifest_digest}" != "${actual_digest}" ]; then
  echo "::error::checksum manifest mismatch for ${asset_name}: expected ${manifest_digest}, got ${actual_digest}"
  exit 1
fi

tar -xzf "${tarball}" -C "${RUNNER_TEMP:-/tmp}" ksail
sudo install "${RUNNER_TEMP:-/tmp}/ksail" /usr/local/bin/ksail
ksail --version
