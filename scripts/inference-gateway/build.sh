#!/usr/bin/env bash
set -euo pipefail

if [[ $# != 2 ]]; then
  printf 'Usage: %s <upstream-source.tgz> <output-directory>\n' "$0" >&2
  exit 2
fi

script_dir="$(cd -- "$(dirname -- "$0")" && pwd)"
archive="$(cd -- "$(dirname -- "$1")" && pwd)/$(basename -- "$1")"
expected_archive=57bf37836a19c69075cb34f9aa6974783ad87c85fe475a686b59c4a9867b0b86
printf '%s  %s\n' "$expected_archive" "$archive" | shasum -a 256 -c -

export GOTOOLCHAIN=local GOWORK=off CGO_ENABLED=0
if [[ "$(go env GOVERSION)" != go1.27.4 ]]; then
  printf 'Use Go 1.27.4 to build the gateway.\n' >&2
  exit 2
fi

mkdir -p -- "$2"
output_dir="$(cd -- "$2" && pwd)"
build_dir="$(mktemp -d "${TMPDIR:-/tmp}/inference-gateway-build.XXXXXXXX")"
trap 'rm -rf -- "$build_dir"' EXIT
tar -xzf "$archive" -C "$build_dir" --strip-components=1
cd -- "$build_dir"
GIT_CEILING_DIRECTORIES="$(dirname -- "$build_dir")" git apply --unidiff-zero --whitespace=error "$script_dir/private-inference.patch"

go test -mod=readonly ./api ./api/middlewares ./cmd/gateway ./config ./internal/guardrails ./providers/routing ./tests
for arch in amd64 arm64; do
  stage="$output_dir/linux-$arch"
  mkdir -p -- "$stage"
  GOOS=linux GOARCH="$arch" go build -mod=readonly -buildvcs=false -trimpath \
    -ldflags '-buildid= -s -w -X main.version=v0.71.3-devantler' \
    -o "$stage/inference-gateway" ./cmd/gateway
done
install -m 0644 LICENSE "$output_dir/LICENSE.upstream"
