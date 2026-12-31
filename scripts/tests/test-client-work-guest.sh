#!/usr/bin/env bash
# Offline Docker check of the actual tools image and a fresh /data per turn.
# This does not run the kagent controller, gVisor, Cilium or snapshot storage.
set -euo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
work="$(mktemp -d)"
trap 'rm -rf "$work"' EXIT
fail() {
  printf 'FAIL: client guest: %s\n' "$1" >&2
  exit 1
}
kubectl kustomize "$root/scripts/client-work/rehearsal" | yq -o=json -I=0 '.' |
  jq -es 'map(select(.kind == "SandboxTemplate")) |
    if length == 1 and .[0].metadata == {name:"client-turn",namespace:"client-work"}
      and .[0].spec.egressPolicyRefs == [] and (.[0].spec | has("workspace") | not)
    then .[0].spec else error("unrecognized sandbox") end' >"$work/spec"
image="$(jq -er .workload.image "$work/spec")"
[[ "$image" == ghcr.io/kagent-dev/kagent/sandbox-guest@sha256:aa2aca7870655d8825ef7073711b60e44c0c68dec2b4a0cfb5113abc61ece5c4 ]] ||
  fail 'review the image change before running it'
jq -er '.env | if (map(.name) | sort) == ["GIT_CONFIG_NOSYSTEM","GIT_TERMINAL_PROMPT","HOME"]
  and all(.[]; .value | test("^[A-Za-z0-9/_-]+$"))
  then .[] | "\(.name)=\(.value)" else error("unexpected environment") end' "$work/spec" >"$work/env"

# No host mounts or inherited proxy settings. Kill the first shell after it
# leaves both a checkout and log marker. The second must see neither.
for project in project-a project-b; do
  status=0
  docker run --pull=never --rm --init -i --cidfile "$work/$project.cid" \
    --network=none --read-only --cap-drop=ALL --security-opt=no-new-privileges \
    --tmpfs /data:rw,nosuid,nodev,noexec,size=4m,mode=0700,uid=65532,gid=65532 \
    -e HTTP_PROXY= -e HTTPS_PROXY= -e NO_PROXY= -e http_proxy= -e https_proxy= -e no_proxy= \
    --env-file "$work/env" --entrypoint /bin/sh "$image" -eu -s -- "$project" \
    >"$work/$project.out" <<'GUEST' || status=$?
empty() { listing="$(ls -A "$1")" || exit 1; [ -z "$listing" ]; }
[ "$(id -u)" = 65532 ] && [ "$(ls /sys/class/net)" = lo ] || exit 1
[ "$HOME" = /nonexistent ] && [ ! -e "$HOME" ] && empty /home/nonroot || exit 1
[ "$GIT_CONFIG_NOSYSTEM" = 1 ] && [ "$GIT_TERMINAL_PROMPT" = 0 ] || exit 1
for path in /var/run/secrets /run/secrets /var/run/docker.sock; do [ ! -e "$path" ]; done
if env | grep -qvE '^(HOME|GIT_CONFIG_NOSYSTEM|GIT_TERMINAL_PROMPT|HOSTNAME|PATH|PWD|SHLVL)=|^[A-Za-z_]+=$'; then
  exit 1
fi
empty /data
mkdir /data/workspace /data/guest-logs
for file in /data/workspace/README.md /data/guest-logs/process.log; do
  dir=${file%/*}
  empty "$dir"
  printf '%s\n' "$1" >"$file"
  if empty "$dir"; then exit 1; fi
  [ "$(ls -A "$dir")" = "${file##*/}" ] && [ "$(cat "$file")" = "$1" ] || exit 1
done
echo "verified $1"
if [ "$1" = project-a ]; then kill -KILL "$$"; fi
GUEST
  [[ "$(cat "$work/$project.out")" == "verified $project" ]] || fail "$project marker missing"
  expected=0
  if [[ "$project" == project-a ]]; then expected=137; fi
  [[ "$status" == "$expected" ]] || fail "$project exited $status"
  cid="$(cat "$work/$project.cid")"
  [[ "$cid" =~ ^[a-f0-9]{64}$ ]] || fail 'missing container identity'
  remaining="$(docker ps -aq --filter "id=$cid")"
  [[ -z "$remaining" ]] || fail "$project container remains"
done
echo 'PASS: fresh Docker guest after a forced stop, two checkout and log markers discarded'

# Run the SDK and lifecycle checks in the same released image with no
# network. The transport is synthetic and rejects any unexpected endpoint.
CGO_ENABLED=0 GOOS=linux GOPROXY=off go -C "$root" test -mod=readonly -c \
  -o "$work/check" ./scripts/tests/client-work
chmod 0555 "$work/check"
docker run --pull=never --rm --network=none --read-only --cap-drop=ALL \
  --security-opt=no-new-privileges --mount "type=bind,src=$work/check,dst=/check,readonly" \
  --entrypoint /check "$image" -test.v >"$work/results"
for name in TestAdmission TestCheckout TestDraft TestProhibitedEffects TestRenewal TestOneTurn; do
  grep -q "^--- PASS: $name " "$work/results" || fail "missing $name"
done
echo 'PASS: offline checkout, GitHub limits, renewal and cleanup checks inside guest image'
