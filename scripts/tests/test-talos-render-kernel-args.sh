#!/usr/bin/env bash
# Exercise the CI validator with the pinned KSail renderer and talosctl.
set -euo pipefail

root=$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)
ksail_bin=$(command -v "${KSAIL_BIN:-ksail}")
talos_bin=$(command -v "${TALOSCTL_BIN:-talosctl}")

umask 077
work=$(mktemp -d)
trap 'rm -rf -- "$work"' EXIT
mkdir -p "$work/bin" "$work/base"
cp "$root/ksail.prod.yaml" "$root/ksail.yaml" "$work/base/"
cp -R "$root/k8s" "$root/talos" "$root/talos-local" "$work/base/"
ln -s "$ksail_bin" "$work/bin/ksail"
export REAL_TALOSCTL="$talos_bin"
cat >"$work/bin/talosctl" <<'SH'
#!/usr/bin/env bash
set -euo pipefail
if [[ $1 == validate ]]; then
    # Match the validator's argument order and record the real file it checks.
    [[ $# == 5 && $2 == -c && $4 == -m ]]
    cp "$3" "$OBSERVED/$5-$(basename "$3")"
fi
exec "$REAL_TALOSCTL" "$@"
SH
chmod +x "$work/bin/talosctl"
export PATH="$work/bin:$PATH"

# Production declares kernel arguments the Talos 1.13 way. Talos 1.14 has no field for them:
# they reach a node only through the Image Factory schematic its installer image names.
cat >"$work/base/talos/cluster/zz-fold-proof.yaml" <<'YAML'
machine:
  install:
    grubUseUKICmdline: false
    extraKernelArgs:
      - schematic-proof=unchanged
YAML
proof_schematic=$(
  yq -I4 '.customization.extraKernelArgs += ["schematic-proof=unchanged"]' "$root/talos/factory-schematic.yaml" |
    sha256sum | cut -d' ' -f1
)
# The local cluster has no schematic and keeps the settings as they are written.
cp "$work/base/talos/cluster/zz-fold-proof.yaml" "$work/base/talos-local/cluster/zz-fold-proof.yaml"

validate_fixture() {
  local fixture=$1
  export OBSERVED="$fixture/observed"
  mkdir "$OBSERVED"
  (cd "$fixture" && bash "$root/scripts/validate-talos-machine-configs.sh") >"$fixture/result.log" 2>&1
}

# check_install <file> <end of the image name>: the installer document names it, and no
# legacy installer settings are left beside it.
check_install() {
  local file=$1 image=$2 rendered
  [[ -s $file ]] || return 1
  rendered=$(yq 'select(.kind == "UnattendedInstallConfig") | .installer.image' "$file")
  if [[ $rendered != *"$image" ||
    $(yq 'select(.version == "v1alpha1") | .machine | has("install")' "$file") != false ]]; then
    printf 'FAIL: %s installs %s, expected %s\n' "$(basename "$file")" "${rendered:-nothing}" "$image"
    return 1
  fi
}

# check_local <file>: the kernel arguments are still in the settings themselves.
check_local() {
  [[ $(yq 'select(.version == "v1alpha1") | .machine.install.grubUseUKICmdline' "$1") == false ]] &&
    yq -e 'select(.version == "v1alpha1") | .machine.install.extraKernelArgs |
      contains(["schematic-proof=unchanged"])' "$1" >/dev/null
}

talos_version=$(yq '.spec.cluster.talos.version' "$root/ksail.prod.yaml")
for selection in default blank; do
  fixture="$work/schematic-$selection"
  cp -R "$work/base" "$fixture"
  if [[ $selection == blank ]]; then
    yq -i '.spec.cluster.talos.schematicId = "   "' "$fixture/ksail.prod.yaml"
  fi
  validate_fixture "$fixture" || {
    printf 'FAIL: %s schematic render\n' "$selection"
    tail -n 12 "$fixture/result.log"
    exit 1
  }
  for role in controlplane worker; do
    check_install "$OBSERVED/cloud-$role.yaml" "/$proof_schematic:$talos_version"
  done
  for role in control-planes workers; do
    check_local "$OBSERVED/container-$role-patched.yaml"
  done
  printf 'PASS: %s schematic carries the kernel arguments for both production roles and preserves both local roles\n' "$selection"
done

# A schematic someone else made cannot carry these arguments, so they must not get lost quietly.
fixture="$work/schematic-explicit"
cp -R "$work/base" "$fixture"
yq -i '.spec.cluster.talos.schematicId = " 0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef "' "$fixture/ksail.prod.yaml"
if validate_fixture "$fixture" || ! grep -q 'include custom kernel arguments' "$fixture/result.log"; then
  echo 'FAIL: an explicit schematic dropped the kernel arguments without a refusal'
  tail -n 12 "$fixture/result.log"
  exit 1
fi
echo 'PASS: an explicit schematic is refused while kernel arguments are declared'

for overlay in talos talos-local; do
  for role in control-planes workers; do
    fixture="$work/invalid-$overlay-$role"
    cp -R "$work/base" "$fixture"
    cat >"$fixture/$overlay/$role/zz-invalid-proof.yaml" <<'YAML'
machine:
  type: invalid-machine-type
YAML
    if validate_fixture "$fixture" || ! grep -q 'invalid-machine-type' "$fixture/result.log"; then
      printf 'FAIL: invalid %s/%s patch did not fail as expected\n' "$overlay" "$role"
      tail -n 12 "$fixture/result.log"
      exit 1
    fi
    printf 'PASS: invalid %s/%s patch is rejected\n' "$overlay" "$role"
  done
done

fixture="$work/missing-variable"
cp -R "$work/base" "$fixture"
unset TALOS_RENDER_TEST_UNSET
cat >"$fixture/talos/control-planes/zz-variable-proof.yaml" <<'YAML'
machine:
  install:
    image: ${TALOS_RENDER_TEST_UNSET}
YAML
if validate_fixture "$fixture" || ! grep -q 'patch variable TALOS_RENDER_TEST_UNSET is unset or empty' "$fixture/result.log"; then
  echo 'FAIL: missing patch variable did not fail before rendering'
  exit 1
fi
echo 'PASS: missing patch variable is rejected'
