#!/usr/bin/env bash
# RED/GREEN coverage for scripts/guard-kustomize-published-sources.sh.
#
# Each RED case is one kustomization root with one source the published artifact
# would not carry, and asserts the guard names that file. The GREEN cases prove the
# extensions KSail does publish pass, and the last case runs the guard on k8s/.

set -euo pipefail

REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
readonly REPO_ROOT
readonly GUARD="$REPO_ROOT/scripts/guard-kustomize-published-sources.sh"

failures=0
fail() {
  printf 'FAIL: %s\n' "$*" >&2
  failures=$((failures + 1))
}
pass() { printf 'ok: %s\n' "$*"; }

WORK="$(mktemp -d)"
trap 'rm -rf "$WORK"' EXIT

# fixture <name> <kustomization body>: one root holding one kustomization.yaml.
fixture() {
  mkdir -p "$WORK/$1"
  printf '%s\n' "$2" >"$WORK/$1/kustomization.yaml"
}

# expect_refused <name> <file the message must name>
expect_refused() {
  local out
  if out="$(KUSTOMIZE_SOURCE_ROOTS="$WORK/$1" bash "$GUARD" 2>&1)"; then
    fail "$1: guard passed"
  elif [[ "$out" != *"names $2,"* ]]; then
    fail "$1: refusal does not name $2: $out"
  else
    pass "$1 refused"
  fi
}

expect_passed() {
  local out
  if out="$(KUSTOMIZE_SOURCE_ROOTS="$WORK/$1" bash "$GUARD" 2>&1)"; then
    pass "$1 passed"
  else
    fail "$1: guard refused: $out"
  fi
}

fixture script-file 'configMapGenerator:
  - name: proof
    files:
      - proof/proof.sh'
expect_refused script-file proof/proof.sh

fixture keyed-file 'configMapGenerator:
  - name: proof
    files:
      - config.yaml
      - probe=proof/probe.md'
expect_refused keyed-file proof/probe.md

fixture secret-envs 'secretGenerator:
  - name: settings
    envs:
      - settings.env'
expect_refused secret-envs settings.env

fixture legacy-env 'configMapGenerator:
  - name: settings
    env: settings.properties'
expect_refused legacy-env settings.properties

fixture patch-file 'patches:
  - path: replicas.patch'
expect_refused patch-file replicas.patch

fixture json6902-file 'patchesJson6902:
  - path: ops.txt'
expect_refused json6902-file ops.txt

fixture published 'resources:
  - deployment.yaml
configMapGenerator:
  - name: data
    files:
      - dashboards.json
      - values.YAML
      - key=settings.yml
    literals:
      - script=echo
patches:
  - path: replicas.yaml
  - patch: |-
      - op: remove
        path: /spec/replicas'
expect_passed published

mkdir -p "$WORK/empty"
if KUSTOMIZE_SOURCE_ROOTS="$WORK/empty" bash "$GUARD" >/dev/null 2>&1; then
  fail "empty root: guard passed without reading a kustomization"
else
  pass "empty root refused"
fi

if out="$(bash "$GUARD" 2>&1)"; then
  pass "k8s/: $out"
else
  fail "k8s/ names a source the artifact does not carry: $out"
fi

if [ "$failures" -ne 0 ]; then
  printf '%d failure(s)\n' "$failures" >&2
  exit 1
fi
