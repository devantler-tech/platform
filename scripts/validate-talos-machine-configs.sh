#!/usr/bin/env bash
# Validate the committed production and local Talos configurations offline.
set -euo pipefail

umask 077
out=$(mktemp -d)
trap 'rm -rf -- "$out"' EXIT

patch_variables() {
  local dir=$1 vars name
  vars=$({ grep -rhoE '[$][{][A-Za-z_][A-Za-z_0-9]*[}]' "$dir" || [[ $? == 1 ]]; } |
    sort -u | tr -d '{}$') || return 1
  for name in $vars; do
    if [[ -z ${!name:-} ]]; then
      printf '::error::%s: patch variable %s is unset or empty\n' "$dir" "$name" >&2
      return 1
    fi
    printf '$%s%s%s ' '{' "$name" '}'
  done
}

reject_unexpanded() {
  local file=$1
  if grep -qE '[$][{][A-Za-z_][A-Za-z_0-9]*[}]' "$file"; then
    printf '::error::%s: unresolved patch variable\n' "$(basename "$file")" >&2
    return 1
  else
    [[ $? == 1 ]]
  fi
}

patch_variables talos >/dev/null
ksail --config ksail.prod.yaml --experimental cluster render "$out/prod" --endpoint 192.0.2.1
for role in controlplane worker; do
  reject_unexpanded "$out/prod/$role.yaml"
  talosctl validate -c "$out/prod/$role.yaml" -m cloud >/dev/null
  # Talos accepts a kubelet without these, so a patch that removes the generated document would
  # quietly drop them. The document form always refuses static pod files.
  yq -e -N 'select(.kind == "KubeletConfig" or (.machine.kubelet | has("image"))) |
    (.defaultRuntimeSeccompProfileEnabled == true) or
    (.machine.kubelet.defaultRuntimeSeccompProfileEnabled == true and .machine.kubelet.disableManifestsDirectory == true)' \
    "$out/prod/$role.yaml" >/dev/null || {
    printf '::error::Production %s: the kubelet lost its default seccomp profile or accepts static pod files\n' "$role" >&2
    exit 1
  }
  printf 'Production %s: rendered and validated\n' "$role"
done

# KSail's offline command supports Hetzner. The Docker overlay has no
# Image Factory extensions, so its patches can be applied directly.
if ! yq -e '(.spec.cluster.talos.extensions // []) | length == 0' ksail.yaml >/dev/null; then
  echo '::error::Local Talos validation requires an overlay without Image Factory extensions' >&2
  exit 1
fi

variables=$(patch_variables talos-local)
mkdir "$out/local"
# ksail.yaml names no Talos version. KSail then writes the settings the way its default bootstrap
# release (DefaultHetznerTalosVersion, 1.12) does, and newer Talos releases still accept that.
talosctl gen config ci-validate https://192.0.2.1:6443 --talos-version v1.12 --output-dir "$out/local" >/dev/null

for role in control-planes workers; do
  case "$role" in
    control-planes) base="$out/local/controlplane.yaml" ;;
    workers) base="$out/local/worker.yaml" ;;
  esac
  patches=()
  for patch in talos-local/cluster/*.yaml "talos-local/$role/"*.yaml; do
    [[ -f $patch ]] || continue
    expanded="$out/${patch//\//_}"
    if [[ -n $variables ]]; then
      envsubst "$variables" <"$patch" >"$expanded"
    else
      cp "$patch" "$expanded"
    fi
    reject_unexpanded "$expanded"
    patches+=(--patch "@$expanded")
  done
  rendered="$out/local/$role-patched.yaml"
  if ((${#patches[@]} > 0)); then
    talosctl machineconfig patch "$base" "${patches[@]}" -o "$rendered"
  else
    cp "$base" "$rendered"
  fi
  talosctl validate -c "$rendered" -m container >/dev/null
  printf 'Local %s: rendered and validated\n' "$role"
done
