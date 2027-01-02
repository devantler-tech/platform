#!/usr/bin/env bash
set -euo pipefail

# Install talosctl and verify the downloaded bytes before running it with
# production credentials.
#
# Production callers install the binary with sudo for use on a live cluster.
# Renovate tracks each architecture's exact release tag and digest together.
# Keep both pairs on the same release. A stale digest still fails verification.
#
# Keep the version in step with spec.cluster.talos.version in ksail.prod.yaml —
# the Talos version the prod cluster runs (ksail's node image pin, see ksail
# DefaultTalosImage). A client older than the cluster can start failing before it
# inspects a single node, which reads as a fleet-wide fault rather than a stale
# pin.
# SHA-256 for each asset in this release's sha256sum.txt.
# renovate: datasource=github-release-attachments depName=siderolabs/talos asset=talosctl-linux-amd64
TALOS_VERSION="v1.13.14"
TALOSCTL_SHA256="8efdba6ff7b39194dc146fed75fd14f0caa7699a150649b64986082f63ce9972"
# renovate: datasource=github-release-attachments depName=siderolabs/talos asset=talosctl-linux-arm64
TALOSCTL_ARM64_VERSION="v1.13.14"
TALOSCTL_ARM64_SHA256="6a0aeab68e83cb1781a0aeb1976fa78c6bf778a9e29f53811e6bf716b9b8a94d"

if [ "${TALOS_VERSION}" != "${TALOSCTL_ARM64_VERSION}" ]; then
  printf '::error::talosctl architecture pins name different release tags: AMD64 %s, ARM64 %s\n' \
    "${TALOS_VERSION}" "${TALOSCTL_ARM64_VERSION}" >&2
  exit 1
fi

case "${1:-}" in
  "") machine_arch=$(uname -m) ;;
  --verify-amd64) machine_arch=x86_64 ;;
  *)
    printf 'Usage: %s [--verify-amd64]\n' "${0##*/}" >&2
    exit 2
    ;;
esac
case "${machine_arch}" in
  x86_64)
    asset_name=talosctl-linux-amd64
    digest_pin=TALOSCTL_SHA256
    expected_digest="${TALOSCTL_SHA256}"
    ;;
  aarch64)
    asset_name=talosctl-linux-arm64
    digest_pin=TALOSCTL_ARM64_SHA256
    expected_digest="${TALOSCTL_ARM64_SHA256}"
    ;;
  *)
    printf '::error::unsupported talosctl runner architecture: %s\n' "${machine_arch}" >&2
    exit 1
    ;;
esac
release_base="https://github.com/siderolabs/talos/releases/download/${TALOS_VERSION}"
# mktemp, not a fixed name: the fallback below is a world-writable directory, so
# a predictable path lets another user pre-create the target as a symlink and
# have curl write through it — and it is this file that sudo install then reads.
target=$(mktemp "${RUNNER_TEMP:-/tmp}/talosctl.XXXXXX")
trap 'rm -f "${target}"' EXIT

# The download retries curl's transient failures (timeouts, 408, 429 and 5xx) a few
# times, because one momentary error from the release host would otherwise fail the job
# (#4549). With GITHUB_TOKEN set it uses the authenticated asset API first and falls
# back to the public URL (#5942). The bytes are still checked against the pin above,
# and a persistent failure still stops here.
# shellcheck source=.github/scripts/release-asset-download.shlib
source "$(dirname "${BASH_SOURCE[0]}")/release-asset-download.shlib"
release_asset_download siderolabs/talos "${TALOS_VERSION}" "${asset_name}" "${target}"

actual_digest=$(sha256sum "${target}" | cut -d' ' -f1)

if [ "${actual_digest}" != "${expected_digest}" ]; then
  # Two very different faults land here, and the operator response differs, so
  # name which one it is rather than printing a bare mismatch. The published
  # manifest is consulted ONLY to explain the failure — the pin above is what
  # authorises the install, so an unreachable manifest still fails closed.
  published_digest=$(
    curl -fsSL "${release_base}/sha256sum.txt" 2>/dev/null |
      awk -v asset="${asset_name}" '$2 == asset {print $1}'
  ) || published_digest=''

  if [ -z "${published_digest}" ]; then
    # Say so rather than implying the manifest disagreed — it was never read, so
    # which of the two faults this is remains unknown.
    echo "::error::talosctl digest mismatch for ${TALOS_VERSION}: expected ${expected_digest}, got ${actual_digest}. This release's published sha256sum.txt could not be read, so whether the pin is stale or the bytes are wrong is undetermined. Refusing to install unverified bytes."
  elif [ "${published_digest}" = "${actual_digest}" ]; then
    echo "::error::the pinned talosctl digest is stale for ${TALOS_VERSION} — the served bytes match this release's published sha256sum.txt, so the version was bumped without its digest. Set ${digest_pin} to ${actual_digest} in .github/scripts/setup-talosctl.sh"
  else
    echo "::error::talosctl digest mismatch for ${TALOS_VERSION}: expected ${expected_digest}, got ${actual_digest} — the served bytes match neither the pin nor this release's published sha256sum.txt (${published_digest}). Refusing to install unverified bytes."
  fi
  exit 1
fi

if [ "${1:-}" = --verify-amd64 ]; then
  printf 'Verified %s for %s\n' "${asset_name}" "${TALOS_VERSION}"
  exit 0
fi

sudo install "${target}" /usr/local/bin/talosctl
talosctl version --client
