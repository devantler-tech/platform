#!/usr/bin/env bash
set -euo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
image="${1:?usage: build-alert-publisher-image.sh image-tag}"
[[ $# == 1 && "$(uname -sm)" == 'Linux x86_64' ]]
[[ "${GITHUB_SHA:?}" =~ ^[0-9a-f]{40}$ ]]
export GOTOOLCHAIN=local GOWORK=off GOENV=off GOFLAGS=
expected_go="$(go -C "$root" mod edit -json |
  jq -er 'if (.Toolchain // "") | startswith("go") then .Toolchain else "go" + .Go end')"
if [[ "$(go env GOVERSION)" != "$expected_go" ]]; then
  printf 'The alert publisher build requires %s from go.mod.\n' "$expected_go" >&2
  exit 1
fi
export DOCKER_BUILDKIT=1

packaged="$(mktemp -d "${RUNNER_TEMP:?}/alert-publisher-verify.XXXXXXXX")"
stage="$root/.alert-publisher-release"
mkdir "$stage"
container=
cleanup() {
  if [[ -n "$container" ]]; then docker rm "$container" >/dev/null || true; fi
  rm -r -- "$stage"
}
trap cleanup EXIT

CGO_ENABLED=1 go -C "$root" test -mod=readonly -race -count=1 -timeout=3m ./scripts/alert-publisher
go -C "$root" vet -mod=readonly ./scripts/alert-publisher
export CGO_ENABLED=0 GOOS=linux GOARCH=amd64

# Ship the notices for the modules used by this executable, rather than the
# larger repository module graph.
go -C "$root" list -mod=readonly -deps -f '{{with .Module}}{{if not .Main}}{{.Path}} {{.Dir}}{{end}}{{end}}' ./scripts/alert-publisher |
  sed '/^$/d' | sort -u >"$packaged/linked-modules"
[[ -s "$packaged/linked-modules" ]]
mkdir -p "$stage/licenses/go"
install -m 0444 "$(go env GOROOT)/LICENSE" "$(go env GOROOT)/PATENTS" "$stage/licenses/go/"
while IFS=' ' read -r module directory; do
  destination="$stage/licenses/$module"
  mkdir -p "$destination"
  if [[ -s "$directory/LICENSE" ]]; then
    install -m 0444 "$directory/LICENSE" "$destination/"
  else
    install -m 0444 "$directory/LICENSE.txt" "$destination/"
  fi
  for notice in NOTICE NOTICE.txt; do
    if [[ -s "$directory/$notice" ]]; then install -m 0444 "$directory/$notice" "$destination/"; fi
  done
done <"$packaged/linked-modules"

export ALERT_PUBLISHER_IMAGE="${image%:*}" ALERT_PUBLISHER_TAG="${image##*:}"
(
  cd "$root"
  goreleaser release --snapshot --skip=archive --config scripts/alert-publisher/goreleaser.yaml
)
# GoReleaser appends the single Linux platform to the snapshot tag.
docker image tag "$image-amd64" "$image"
binary="$stage/dist/alert-publisher_linux_amd64_v1/alert-publisher"
test -s "$binary"
docker image inspect "$image" | jq -e 'length == 1 and (.[0] | .Os == "linux" and .Architecture == "amd64" and
  .Config.User == "65532:65532" and .Config.Entrypoint == ["/usr/local/bin/alert-publisher"] and ((.Config.Cmd // []) | length == 0))' >/dev/null
container="$(docker create --platform linux/amd64 "$image")"
docker cp "$container:/usr/local/bin/alert-publisher" "$packaged/alert-publisher"
docker cp "$container:/usr/local/share/licenses/alert-publisher" "$packaged/licenses"
cmp "$binary" "$packaged/alert-publisher"
diff -r "$stage/licenses" "$packaged/licenses"

restrictions=(--rm --platform linux/amd64 --network none --read-only --cap-drop ALL --security-opt no-new-privileges)
disabled="$(docker run "${restrictions[@]}" "$image" 2>&1)"
[[ "$disabled" == 'Publisher is disabled.' ]]
printf '%s\n' '{"route":"mail-drift-check","state":"firing","observedAt":"2026-10-24T20:00:00Z","complete":true}' >"$packaged/observation.json"
chmod 0444 "$packaged/observation.json"
status=0
output="$(docker run "${restrictions[@]}" -v "$packaged/observation.json:/observation.json:ro" "$image" \
  --enabled --state-dir /state --observation-file /observation.json --token-file /missing 2>&1)" || status=$?
[[ $status == 2 && "$output" == 'Publisher credential is unavailable.' ]]

archive="$RUNNER_TEMP/alert-publisher-image.tar"
docker save --output "$archive" "$image"
{
  sha256sum "$archive" | awk '{print "archive_sha=" $1}'
  docker image inspect --format 'image_id={{.Id}}' "$image"
  sha256sum "$packaged/alert-publisher" | awk '{print "binary_sha=" $1}'
} >>"${GITHUB_OUTPUT:?}"
