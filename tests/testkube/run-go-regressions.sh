#!/usr/bin/env bash
# Runs in a disposable Testkube pod in a GitHub-hosted CI job.
set -euo pipefail

test "$(git rev-parse --show-toplevel)" = "$PWD"
mode=${1:-regressions}
case "$mode" in
  regressions | race-coverage) ;;
  *)
    echo 'Unknown Go test execution mode' >&2
    exit 2
    ;;
esac

# The snapshot selection fixture uses POSIX awk interval expressions.
packages=(age docker.io gawk shellcheck zip)
if [[ "${TESTKUBE_STAGED_GO_PACKAGES:-false}" == true ]]; then
  (cd /data/go-packages && sha256sum --strict --check SHA256SUMS)
  cp -- /data/go-packages/archives/*.deb /var/cache/apt/archives/
  cp -- /data/go-packages/lists/* /var/lib/apt/lists/
  apt-get install --no-download -y --no-install-recommends "${packages[@]}"
  for tool in jq kubectl helm yq; do
    install "/data/go-packages/bin/$tool" "/usr/local/bin/$tool"
  done
else
  apt-get -o Acquire::Retries=3 -o APT::Update::Error-Mode=any update
  apt-get -o Acquire::Retries=3 install -y --no-install-recommends "${packages[@]}"
  bash tests/testkube/install-go-tools.sh
fi
export PATH="/usr/local/bin:$PATH"

# Keep fixture tests running as a normal user, as they do on GitHub Actions.
useradd --create-home --groups docker platform-test
chown -R platform-test:platform-test /data/repo /data/artifacts
dockerd --host=unix:///var/run/docker.sock --iptables=false --bridge=none --storage-driver=vfs \
  >/data/artifacts/docker.log 2>&1 &
daemon_pid=$!
trap '
  kill "$daemon_pid" 2>/dev/null || true
  wait "$daemon_pid" 2>/dev/null || true
' EXIT

for ((attempt = 0; attempt < 30; attempt++)); do
  if runuser --user platform-test -- docker info >/dev/null 2>&1; then
    break
  fi
  kill -0 "$daemon_pid"
  sleep 1
done
runuser --user platform-test -- docker info --format '{{.ServerVersion}}'
result=0
case "$mode" in
  regressions)
    runuser --user platform-test -- env GOPATH=/home/platform-test/go \
      go test -count=1 -json -parallel 8 -timeout 20m ./... \
      >/data/artifacts/go.jsonl 2>/data/artifacts/go-stderr.log || result=$?
    ;;
  race-coverage)
    runuser --user platform-test -- env GOPATH=/home/platform-test/go \
      go test -json -parallel 8 -race -coverprofile=/data/artifacts/coverage.txt -covermode=atomic ./... \
      >/data/artifacts/go.jsonl 2>/data/artifacts/go-stderr.log || result=$?
    ;;
esac
jq -Rr 'fromjson? | select(.Action == "fail") | [.Package, .Test] | @tsv' /data/artifacts/go.jsonl
if [[ "$result" == 0 && "$mode" == race-coverage ]]; then
  test "$(head -n 1 /data/artifacts/coverage.txt)" = 'mode: atomic'
  runuser --user platform-test -- env GOPATH=/home/platform-test/go \
    go run github.com/boumenot/gocover-cobertura@v1.5.0 \
    </data/artifacts/coverage.txt >/data/artifacts/coverage.cobertura.xml
  runuser --user platform-test -- env GOPATH=/home/platform-test/go \
    go tool cover -func=/data/artifacts/coverage.txt >/data/artifacts/coverage-summary.txt
fi
exit "$result"
