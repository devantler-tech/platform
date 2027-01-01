#!/usr/bin/env bash
# Offline native check. Point SUBSTRATE_SOURCE at a checkout of
# https://github.com/kagent-dev/substrate tag v1.1.0, including its vendor tree.
set -euo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
fixture="$root/scripts/tests/client-work/testdata/egress/client_work_test.go"
revision=445801a7dd04c63b6556b54045036c011db0d83c
fail() {
  printf 'FAIL: client work egress: %s\n' "$1" >&2
  exit 1
}
for tool in git go kubectl yq jq tar docker; do
  command -v "$tool" >/dev/null || fail "$tool is required"
done
[[ -n "${SUBSTRATE_SOURCE:-}" ]] || fail 'set SUBSTRATE_SOURCE to the local v1.1.0 checkout'
[[ "$(git -C "$SUBSTRATE_SOURCE" rev-parse HEAD)" == "$revision" ]] || fail 'wrong Substrate revision'
work="$(mktemp -d)"
trap 'rm -rf "$work"' EXIT

# Standalone templates inherit no agent, model, or control-plane routes. Only
# the empty grant set has a direct mapping here. Reject any other shape.
kubectl kustomize "$root/scripts/client-work/rehearsal" | yq -o=json -I=0 '.' |
  jq -es '
    if any(.[]; .kind == "EgressPolicy") then error("unexpected egress grant") else . end |
    map(select(.kind == "SandboxTemplate")) |
    if length == 1 and .[0].apiVersion == "api.kagent.dev/v1alpha3"
       and .[0].metadata.namespace == "client-work" and .[0].metadata.name == "client-turn"
       and (.[0].spec | has("workspace") | not) and .[0].spec.egressPolicyRefs == []
    then .[0].spec.egressPolicyRefs else error("expected one closed standalone template") end
  ' >"$work/grants.json" || fail 'rendered guest is not isolated'
image="$(kubectl kustomize "$root/scripts/client-work/rehearsal" |
  yq -N -r 'select(.kind == "SandboxTemplate") | .spec.workload.image')"
[[ "$image" == ghcr.io/kagent-dev/kagent/sandbox-guest@sha256:aa2aca7870655d8825ef7073711b60e44c0c68dec2b4a0cfb5113abc61ece5c4 ]] ||
  fail 'review the image change before running it'

# Compile only committed upstream sources. Use an overlay to reach the worker
# DNS relay's native evaluator without modifying the checkout or our go.mod.
mkdir "$work/src"
GIT_NO_LAZY_FETCH=1 git -C "$SUBSTRATE_SOURCE" archive "$revision" | tar -xf - -C "$work/src"
package=internal/atunnel/dns
jq -n --arg file "$work/src/$package/client_work_test.go" --arg fixture "$fixture" \
  '{Replace:{($file):$fixture}}' >"$work/overlay.json"
GOWORK=off GOPROXY=off GOTOOLCHAIN=local GOFLAGS='' CGO_ENABLED=0 GOOS=linux \
  go -C "$work/src" test -mod=vendor -overlay="$work/overlay.json" -c -o "$work/check" "./$package"

# Use the guest image with just the read-only test binary. This exercises
# Substrate's decisions, without live packets, name lookups or a cluster.
chmod 0555 "$work/check"
docker run --rm --pull=never --network=none --read-only --cap-drop=ALL -i \
  --security-opt=no-new-privileges --mount "type=bind,src=$work/check,dst=/check,readonly" \
  --entrypoint /check "$image" -test.v -test.run '^TestClientWorkEgress$' \
  <"$work/grants.json" | tee "$work/result"
grep -q '^--- PASS: TestClientWorkEgress ' "$work/result" || fail 'native test did not run'
printf 'PASS: client work Substrate HTTP, HTTPS and DNS decisions and positive controls\n'
