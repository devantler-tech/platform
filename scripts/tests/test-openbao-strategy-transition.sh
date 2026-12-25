#!/usr/bin/env bash
set -euo pipefail

root_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
# shellcheck source=/dev/null
source "${root_dir}/scripts/tests/lib/pinned-download.shlib"
scratch="$(mktemp -d "${TMPDIR:-/tmp}/openbao-strategy-api.XXXXXX")"
trap 'rm -rf -- "${scratch}"' EXIT
: "${OPENBAO_TRANSITION_MANIFEST:?actual post-rendered StatefulSet required}"
: "${OPENBAO_TRANSITION_RELEASE:?effective HelmRelease required}"

# A local API server and etcd exercise server-side apply without Docker, a
# controller, production access or a user kubeconfig. Check every downloaded
# executable against the reviewed official release asset digest before running.
case "$(uname -s)/$(uname -m)" in
  Linux/x86_64)
    asset=envtest-v1.36.2-linux-amd64.tar.gz
    expected_sha=5e99f4eef3d6f9d4dd063730299f708c98da8801f2f14d8fc762cb354f30c332
    ;;
  Darwin/arm64)
    asset=envtest-v1.36.2-darwin-arm64.tar.gz
    expected_sha=f344e7c70961b100471eeea4d2555006f282a6a27bece7f42fbede77b29b886e
    ;;
  *)
    echo 'FAIL: unreviewed local API asset platform' >&2
    exit 1
    ;;
esac
pinned_download "https://github.com/kubernetes-sigs/controller-tools/releases/download/envtest-v1.36.2/${asset}" \
  "${expected_sha}" "${scratch}/envtest.tar.gz"
tar -xzf "${scratch}/envtest.tar.gz" -C "${scratch}"
cd "${root_dir}/scripts/tests/openbao-strategy-transition"
KUBEBUILDER_ASSETS="${scratch}/controller-tools/envtest" go test -count=1 -timeout=3m .
