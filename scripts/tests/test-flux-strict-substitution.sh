#!/usr/bin/env bash
# Flux builds every layer with strict postBuild substitution: a `${name}` that the
# layer's substitution sources do not define, and that has no default, fails the
# whole layer, and every layer that depends on it waits. A shell variable written
# `${seed}` in a container script did exactly that to production's infrastructure
# layer. This renders each cluster overlay the way Flux applies it and fails on any
# such reference in an object that substitution reads. A shell variable is written
# `$name`, which Flux leaves alone, or `$${name}`, Flux's escape for `${name}`; an
# object that needs neither is annotated `kustomize.toolkit.fluxcd.io/substitute:
# disabled`.

set -euo pipefail

root_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
readonly root_dir
readonly ci_workflow="${root_dir}/.github/workflows/ci.yaml"
# shellcheck source-path=SCRIPTDIR
# shellcheck source=../flux-render.lib.sh
. "${root_dir}/scripts/flux-render.lib.sh"

fail() {
  printf 'FAIL: %s\n' "$1" >&2
  exit 1
}

# The render library stops through `die`.
die() {
  fail "$*"
}

for tool in kubectl yq jq; do
  command -v "${tool}" >/dev/null 2>&1 || fail "${tool} is required to render the cluster overlays"
done

if ! grep -Fq "'scripts/tests/test-flux-strict-substitution.sh'" "${ci_workflow}" ||
  ! grep -Fq 'bash scripts/tests/test-flux-strict-substitution.sh' "${ci_workflow}"; then
  fail 'CI must detect and run the strict substitution check'
fi

# The names a layer's substitution defines: the keys of each ConfigMap and Secret
# its substituteFrom names, found among everything the cluster renders, and its
# inline substitute map. Only key names are read; a Secret's values stay encrypted.
# shellcheck disable=SC2016 # jq program text, not shell expansions
readonly defined_names='. as $all
  | ($flux.metadata.namespace // "") as $ns
  | [ ($flux.spec.postBuild.substituteFrom // [])[] | . as $src
      | $all[] | select(.kind == $src.kind and .metadata.name == $src.name and (.metadata.namespace // "") == $ns)
      | ((.data // {}) + (.stringData // {})) | keys[] ]
  + ($flux.spec.postBuild.substitute // {} | keys)
  | unique'

# One line per reference that strict substitution cannot resolve: `${name}` and
# its pattern forms (`${#name}`, `${name#x}`, `${name:0:1}`, ...) whose name is not
# in $defined. `$${name}` is an escape and `${name:-x}`, `${name:=x}`, `${name-x}`
# and `${name=x}` carry a default. Map keys are read as well as values, since
# Flux substitutes the whole serialized object.
# shellcheck disable=SC2016 # jq program text, not shell expansions
readonly unresolved_references='.[]
  | . as $obj
  | [ (.. | strings), (.. | objects | keys[]) ]
  | map(scan("(?<![$])[$][{](#?)([A-Za-z_][A-Za-z0-9_]*)(:?[-=])?"))
  | map(select(.[0] == "#" or .[2] == null) | .[1])
  | unique - $defined
  | .[]
  | "\($obj.kind)/\($obj.metadata.namespace // "-")/\($obj.metadata.name): ${\(.)}"'

# The check itself must catch the reference that took production down, and pass
# the forms Flux leaves alone.
found="$(
  jq -r --argjson defined '["known"]' "${unresolved_references}" <<'EOF' | sort
[{"kind": "Deployment", "metadata": {"name": "fixture", "namespace": "test"}, "spec": {
  "script": "a=${seed}; b=$seed; c=$${seed}; d=${seed:=x}; e=${seed:-x}; f=${known}; g=${#other}; h=${third#./}; i=${fourth:0:1}",
  "${keyed}": "x"}}]
EOF
)"
expected="$(
  sort <<'EOF'
Deployment/test/fixture: ${fourth}
Deployment/test/fixture: ${keyed}
Deployment/test/fixture: ${other}
Deployment/test/fixture: ${seed}
Deployment/test/fixture: ${third}
EOF
)"
[[ "${found}" == "${expected}" ]] ||
  fail "the reference scan is wrong: expected
${expected}
found
${found}"

scratch="$(mktemp -d)"
trap 'rm -rf "${scratch}"' EXIT
flux_render_init "${scratch}/render"

clusters=0
layers_checked=0
problems=''
for overlay in "${root_dir}"/k8s/clusters/*/; do
  overlay="${overlay%/}"
  flux_render_is_cluster "${overlay}" || continue
  cluster="${overlay##*/}"
  work="${scratch}/${cluster}"
  flux_render_cluster "${root_dir}/k8s" "${overlay}" "${work}"
  clusters=$((clusters + 1))
  while IFS="${flux_render_tab}" read -r doc rendered path; do
    flux_json="$(yq -o=json -I=0 '.' "${doc}")" || fail "cannot read the Flux Kustomization for '${path}'"
    [[ "$(jq -r '.spec.postBuild != null' <<<"${flux_json}")" == true ]] || continue
    names="$(jq -c --argjson flux "${flux_json}" "${defined_names}" "${work}/all.json")" ||
      fail "cannot read the substitution variables of '${path}' in cluster '${cluster}'"
    yq ea -o=json -I=0 '[.] | map(select(. != null))' "${rendered}.input.yaml" >"${rendered}.input.json" ||
      fail "cannot read the objects '${path}' renders in cluster '${cluster}'"
    found="$(jq -r --argjson defined "${names}" "${unresolved_references}" "${rendered}.input.json")" ||
      fail "cannot scan the objects '${path}' renders in cluster '${cluster}'"
    [[ -z "${found}" ]] || problems+="$(awk -v at="  ${cluster} ${path}: " '{ print at $0 }' <<<"${found}")"$'\n'
    layers_checked=$((layers_checked + 1))
  done <"${work}/layers.tsv"
done

[[ "${clusters}" -gt 0 ]] || fail 'no cluster overlay was rendered'
[[ "${layers_checked}" -gt 0 ]] || fail 'no layer with postBuild substitution was checked'
[[ -z "${problems}" ]] ||
  fail "strict substitution would fail on these references; write a shell variable \$name or \$\${name}, or annotate the object kustomize.toolkit.fluxcd.io/substitute: disabled:
${problems}"

printf 'PASS: %d layers in %d clusters resolve every substitution\n' "${layers_checked}" "${clusters}"
