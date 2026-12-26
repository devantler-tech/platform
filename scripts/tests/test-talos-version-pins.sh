#!/usr/bin/env bash
# Every file that names the production Talos version is either moved by Renovate
# or named on the checklist Renovate puts on each Talos pull request (#4746).
#
# Renovate moves the `version:` lines of ksail.prod.yaml and lines carrying a
# `# renovate: … depName=siderolabs/talos` annotation, and its gomod manager moves
# the grouped machinery module. Any other pin is moved by hand, and the person
# adapting the pull request only learns about it from the checklist. A pin that
# is on neither list goes stale silently, or turns a check red a CI cycle later.
# So this fails when a tracked file names the current version on a line Renovate
# does not move and the checklist does not name the file, and when the checklist
# names a file that does not exist.
#
# It also holds the server image at what production runs today (devantler-tech/ksail#9151).
# When the Talos version, the extensions or the kernel arguments change, KSail would delete
# storage servers without waiting for their copies. The fix makes KSail stop there instead, so
# on its own it is not enough. The hold stays until production runs a KSail with that fix and
# every start condition on #8273 is met. The pull request that then updates Talos also removes
# the hold, its cases and its line in the Renovate checklist.

set -euo pipefail

root_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
readonly root_dir

fail() {
  printf 'FAIL: %s\n' "$1" >&2
  exit 1
}

command -v git >/dev/null 2>&1 || fail 'git is required to list tracked files'
command -v jq >/dev/null 2>&1 || fail 'jq is required to read the Renovate policy'
command -v yq >/dev/null 2>&1 || fail 'yq is required to read the Talos pin'

# check_root <dir>: prints one line per finding; exits 0 clean, 1 findings, 2 unreadable.
check_root() {
  local dir="$1" version notes paths hits findings=0
  local file line text prev escaped comment

  version="$(yq -e '.spec.cluster.talos.version' "$dir/ksail.prod.yaml" 2>/dev/null)" || {
    echo "cannot read .spec.cluster.talos.version from $dir/ksail.prod.yaml"
    return 2
  }
  [[ "$version" =~ ^v[0-9]+\.[0-9]+\.[0-9]+$ ]] || {
    echo "the Talos pin must be an exact vX.Y.Z version, got: $version"
    return 2
  }

  notes="$(jq -er '
    [.packageRules[] | select((.matchPackageNames // []) | index("siderolabs/talos"))]
    | if length == 1 then .[0].prBodyNotes // [] | join("\n") else error("expected one Talos rule") end
  ' "$dir/.github/renovate.json" 2>/dev/null)" || {
    echo 'the Renovate policy must hold exactly one siderolabs/talos rule'
    return 2
  }
  # File paths the checklist names in backticks; other backticked terms are not files.
  # shellcheck disable=SC2016 # the backticks are literal Markdown, not command substitution
  paths="$(grep -oE '`[A-Za-z0-9_./-]+\.(ya?ml|sh|go|tsv|json|md)`' <<<"$notes" | tr -d '`' | sort -u)"
  [ -n "$paths" ] || {
    echo 'the Talos checklist names no files'
    return 2
  }

  while IFS= read -r file; do
    if ! git -C "$dir" ls-files --error-unmatch -- "$file" >/dev/null 2>&1; then
      echo "the Talos checklist names $file, which is not a tracked file"
      findings=$((findings + 1))
    fi
  done <<<"$paths"

  escaped="${version#v}"
  escaped="${escaped//./\\.}"
  local rc=0
  hits="$(git -C "$dir" grep -I -n -E "(^|[^0-9.])v?${escaped}([^0-9]|$)")" || rc=$?
  if [ "$rc" -gt 1 ]; then
    echo "git grep failed in $dir"
    return 2
  fi
  [ -n "$hits" ] || {
    echo "no tracked file names $version, not even ksail.prod.yaml"
    return 2
  }

  while IFS= read -r hit; do
    file="${hit%%:*}"
    hit="${hit#*:}"
    line="${hit%%:*}"
    text="${hit#*:}"
    # In a Go module file a version belongs to the module named on its line, so a requirement,
    # exclusion, replacement or checksum for another module, or the go directive, does not name
    # Talos even at the same number (#7699). A line naming siderolabs/talos, or a comment that
    # names the version, is still checked below.
    case "$file" in
      go.mod | go.sum | */go.mod | */go.sum)
        comment=''
        [[ "$text" != *//* ]] || comment="${text#*//}"
        if [[ "$text" != *github.com/siderolabs/talos* ]] &&
          ! [[ "$comment" =~ (^|[^0-9.])v?${escaped}([^0-9]|$) ]]; then
          continue
        fi
        ;;
    esac
    # Moved by Renovate: a line its ksail.prod.yaml manager matches, an annotated line, or
    # the grouped machinery module.
    if [ "$file" = ksail.prod.yaml ] && [[ "$text" =~ ^[[:space:]]+version:[[:space:]]*v[0-9.]+([[:space:]]|$) ]]; then
      continue
    fi
    if [ "$line" -gt 1 ]; then
      prev="$(sed -n "$((line - 1))p" "$dir/$file")"
      if [[ "$prev" =~ ^[[:space:]]*#[[:space:]]*renovate:.*depName=siderolabs/talos([[:space:]]|$) ]]; then
        continue
      fi
    fi
    if { [ "$file" = go.mod ] || [ "$file" = go.sum ]; } &&
      [[ "$text" == *github.com/siderolabs/talos/pkg/machinery* ]]; then
      continue
    fi
    if ! grep -qxF -- "$file" <<<"$paths"; then
      echo "$file:$line names Talos $version on a line Renovate does not move, and the Talos checklist does not name $file"
      findings=$((findings + 1))
    fi
  done <<<"$hits"

  [ "$findings" -eq 0 ] || return 1
}

# What production runs today. Do not edit these to get a Talos change through: see check_image_hold.
readonly held_version='v1.13.12'
readonly held_extensions='siderolabs/iscsi-tools
siderolabs/qemu-guest-agent
siderolabs/util-linux-tools'
readonly held_kernel_args='apparmor=1
lsm=yama,apparmor,selinux,loadpin,safesetid,integrity,bpf,lockdown,landlock'
readonly kernel_args_file='talos/cluster/enable-apparmor.yaml'

# check_image_hold <dir>: prints one line per finding; exits 0 held, 1 changed, 2 unreadable.
# These settings decide the image of every server. Extension order does not reach the image,
# but the order of kernel arguments does.
check_image_hold() {
  local dir="$1" config="$1/ksail.prod.yaml" findings=0
  local version schematic patches extensions kernel_args files file rc

  version="$(yq -e '.spec.cluster.talos.version' "$config" 2>/dev/null)" || {
    echo 'cannot read the Talos version from ksail.prod.yaml'
    return 2
  }
  schematic="$(yq '.spec.cluster.talos.schematicId // ""' "$config" 2>/dev/null)" || {
    echo 'cannot read the Talos schematic from ksail.prod.yaml'
    return 2
  }
  patches="$(yq -e '.spec.cluster.distributionConfig' "$config" 2>/dev/null)" || {
    echo 'cannot read the Talos patch folder from ksail.prod.yaml'
    return 2
  }
  extensions="$(yq -e '.spec.cluster.talos.extensions | sort | .[]' "$config" 2>/dev/null)" || {
    echo 'cannot read the Talos extensions from ksail.prod.yaml'
    return 2
  }
  kernel_args="$(yq -e '.machine.install.extraKernelArgs[]' "$dir/$kernel_args_file" 2>/dev/null)" || {
    echo "cannot read the kernel arguments from $kernel_args_file"
    return 2
  }

  if [ "$version" != "$held_version" ]; then
    echo "the Talos version is $version, but production runs $held_version"
    findings=$((findings + 1))
  fi
  if [ -n "$schematic" ]; then
    echo 'ksail.prod.yaml sets a schematicId, which replaces the extensions'
    findings=$((findings + 1))
  fi
  if [ "$patches" != talos ]; then
    echo "KSail reads the Talos patches from $patches, not from talos"
    findings=$((findings + 1))
  fi
  if [ "$extensions" != "$held_extensions" ]; then
    printf 'the Talos extensions differ from production:\n%s\n' "$extensions"
    findings=$((findings + 1))
  fi
  if [ "$kernel_args" != "$held_kernel_args" ]; then
    printf 'the kernel arguments in %s differ from production:\n%s\n' "$kernel_args_file" "$kernel_args"
    findings=$((findings + 1))
  fi

  # Any other patch can add to the install section or delete it, so none may name it.
  rc=0
  files="$(cd "$dir/talos" && grep -rlE \
    '^[^#]*(install["'"'"']?[[:space:]]*:|/install|extraKernelArgs|UnattendedInstallConfig)' \
    cluster control-planes workers)" || rc=$?
  if [ "$rc" -gt 1 ]; then
    echo 'cannot read the Talos patches under talos/'
    return 2
  fi
  while IFS= read -r file; do
    [ -n "$file" ] || continue
    [ "talos/$file" != "$kernel_args_file" ] || continue
    echo "talos/$file changes the install section, which can change the server image"
    findings=$((findings + 1))
  done <<<"$files"

  # KSail also reads any setting from the environment or a flag, over the files above.
  rc=0
  files="$(cd "$dir" && grep -rlE 'KSAIL_SPEC_CLUSTER_(TALOS_|DISTRIBUTIONCONFIG)|--distribution-(version|config)' \
    --exclude-dir=tests .github scripts)" || rc=$?
  if [ "$rc" -gt 1 ]; then
    echo 'cannot search .github and scripts for KSail settings'
    return 2
  fi
  while IFS= read -r file; do
    [ -n "$file" ] || continue
    echo "$file sets a Talos setting through the environment or a flag, which replaces ksail.prod.yaml"
    findings=$((findings + 1))
  done <<<"$files"

  [ "$findings" -eq 0 ] || return 1
}

# The repository as committed.
rc=0
out="$(check_image_hold "$root_dir")" || rc=$?
[ "$rc" -eq 0 ] || fail "$(printf '%s\n' \
  'this changes the Talos image, and KSail would delete storage servers without waiting for their copies.' \
  'Blocked by https://github.com/devantler-tech/ksail/issues/9151. Do not change the held values to get past this.' \
  "$out")"

rc=0
out="$(check_root "$root_dir")" || rc=$?
[ "$rc" -eq 0 ] || fail "$(printf 'the Talos version pins and the checklist disagree:\n%s' "$out")"

# The check must run unconditionally among the repository guards.
guards_job="$(awk '
  /^  validate-repository-guards:$/ { in_guards = 1 }
  in_guards && /^  [[:alnum:]_-]+:$/ && $0 != "  validate-repository-guards:" { exit }
  in_guards { print }
' "$root_dir/.github/workflows/ci.yaml")"
grep -Fq 'bash scripts/tests/test-talos-version-pins.sh' <<<"$guards_job" ||
  fail 'the Talos version pin check must run unconditionally in the repository guards job'

# Negative controls on a small fixture repository: each must be refused for its own reason.
scratch="$(mktemp -d "${TMPDIR:-/tmp}/talos-version-pins.XXXXXX")"
trap 'rm -rf -- "$scratch"' EXIT

fixture() {
  local dir="$scratch/$1"
  mkdir -p "$dir/.github/scripts" "$dir/scripts"
  printf 'spec:\n  cluster:\n    talos:\n      version: v1.2.3\n' >"$dir/ksail.prod.yaml"
  jq -n '{packageRules: [{matchPackageNames: ["siderolabs/talos"],
    prBodyNotes: ["- [ ] `scripts/checked.tsv`, after checking it."]}]}' >"$dir/.github/renovate.json"
  printf '# renovate: datasource=github-releases depName=siderolabs/talos\nTALOS_VERSION="1.2.3"\n' \
    >"$dir/.github/scripts/setup.sh"
  printf 'row\tv1.2.3\n' >"$dir/scripts/checked.tsv"
  printf 'require github.com/siderolabs/talos/pkg/machinery v1.2.3\n' >"$dir/go.mod"
  printf 'unrelated 1.2.30 and 11.2.3\n' >"$dir/scripts/other.txt"
  git -C "$dir" init -q
}

expect() {
  local name="$1" want="$2" reason="$3" got=0 out
  out="$(check_root "$scratch/$name")" || got=$?
  [ "$got" -eq "$want" ] || fail "$name: expected exit $want, got $got: $out"
  [ -z "$reason" ] || grep -Fq -- "$reason" <<<"$out" || fail "$name: expected '$reason', got: $out"
}

fixture covered
git -C "$scratch/covered" add -A
expect covered 0 ''

fixture uncovered
printf '# Keep Talos v1.2.3 here.\n' >"$scratch/uncovered/scripts/stray.yaml"
git -C "$scratch/uncovered" add -A
expect uncovered 1 'scripts/stray.yaml:1 names Talos v1.2.3'

fixture unannotated
printf 'TALOS_VERSION="1.2.3"\n' >"$scratch/unannotated/.github/scripts/setup.sh"
git -C "$scratch/unannotated" add -A
expect unannotated 1 '.github/scripts/setup.sh:1 names Talos v1.2.3'

fixture missing-path
jq '.packageRules[0].prBodyNotes += ["- [ ] `scripts/gone.go`."]' "$scratch/missing-path/.github/renovate.json" \
  >"$scratch/missing-path/renovate.json" && mv "$scratch/missing-path/renovate.json" "$scratch/missing-path/.github/renovate.json"
git -C "$scratch/missing-path" add -A
expect missing-path 1 'names scripts/gone.go, which is not a tracked file'

fixture untracked
printf 'v1.2.3\n' >"$scratch/untracked/scripts/scratch.yaml"
git -C "$scratch/untracked" add -A
git -C "$scratch/untracked" rm -q --cached scripts/scratch.yaml
expect untracked 0 ''

# Another Go module at the Talos version is not a Talos pin, in a nested module too: its
# requirement, its checksums (one carrying `//` inside the hash) and the go directive (#7699).
fixture other-module
mkdir -p "$scratch/other-module/tools"
printf 'module example.com/tools\n\ngo 1.2.3\n\nrequire example.com/sdk v1.2.3 // indirect\n' \
  >"$scratch/other-module/tools/go.mod"
printf 'example.com/sdk v1.2.3 h1:ab//cd=\nexample.com/sdk v1.2.3/go.mod h1:ef//gh=\n' \
  >"$scratch/other-module/tools/go.sum"
git -C "$scratch/other-module" add -A
expect other-module 0 ''

# A comment in a Go module file that names the Talos version is still a hand-moved pin.
fixture module-comment
mkdir -p "$scratch/module-comment/tools"
printf 'module example.com/tools\n\n// Matches Talos v1.2.3.\nrequire example.com/sdk v1.0.0\n' \
  >"$scratch/module-comment/tools/go.mod"
git -C "$scratch/module-comment" add -A
expect module-comment 1 'tools/go.mod:3 names Talos v1.2.3'

fixture no-rule
jq '.packageRules = []' "$scratch/no-rule/.github/renovate.json" >"$scratch/no-rule/renovate.json" &&
  mv "$scratch/no-rule/renovate.json" "$scratch/no-rule/.github/renovate.json"
git -C "$scratch/no-rule" add -A
expect no-rule 2 'exactly one siderolabs/talos rule'

# The image hold, on copies of the files KSail reads. Each case changes one thing.
hold_case() {
  local dir="$scratch/hold-$1"
  mkdir -p "$dir/.github" "$dir/scripts"
  cp "$root_dir/ksail.prod.yaml" "$dir/"
  cp -R "$root_dir/talos" "$dir/talos"
  printf '%s\n' "$dir"
}

expect_hold() {
  local dir="$1" want="$2" reason="$3" got=0 out
  out="$(check_image_hold "$dir" 2>/dev/null)" || got=$?
  [ "$got" -eq "$want" ] || fail "${dir##*/}: expected exit $want, got $got: $out"
  [ -z "$reason" ] || grep -Fq -- "$reason" <<<"$out" || fail "${dir##*/}: expected '$reason', got: $out"
}

# Changes to the image are refused.
dir="$(hold_case patch-release)"
yq -i '.spec.cluster.talos.version = "v1.13.14"' "$dir/ksail.prod.yaml"
expect_hold "$dir" 1 'the Talos version is v1.13.14'

dir="$(hold_case extension-added)"
yq -i '.spec.cluster.talos.extensions += ["siderolabs/gvisor"]' "$dir/ksail.prod.yaml"
expect_hold "$dir" 1 'the Talos extensions differ from production'

dir="$(hold_case extension-removed)"
yq -i 'del(.spec.cluster.talos.extensions[0])' "$dir/ksail.prod.yaml"
expect_hold "$dir" 1 'the Talos extensions differ from production'

dir="$(hold_case schematic)"
yq -i '.spec.cluster.talos.schematicId = "abc"' "$dir/ksail.prod.yaml"
expect_hold "$dir" 1 'sets a schematicId'

dir="$(hold_case other-folder)"
yq -i '.spec.cluster.distributionConfig = "talos-new"' "$dir/ksail.prod.yaml"
expect_hold "$dir" 1 'KSail reads the Talos patches from talos-new'

dir="$(hold_case kernel-argument)"
yq -i '.machine.install.extraKernelArgs[1] |= sub("loadpin,", "")' "$dir/$kernel_args_file"
expect_hold "$dir" 1 "the kernel arguments in $kernel_args_file differ"

dir="$(hold_case kernel-argument-elsewhere)"
printf 'machine:\n  install:\n    extraKernelArgs:\n      - quiet\n' >"$dir/talos/workers/quiet.yaml"
expect_hold "$dir" 1 'talos/workers/quiet.yaml changes the install section'

dir="$(hold_case environment)"
printf 'KSAIL_SPEC_CLUSTER_TALOS_VERSION: v1.13.14\n' >"$dir/.github/deploy.yaml"
expect_hold "$dir" 1 '.github/deploy.yaml sets a Talos setting through the environment'

dir="$(hold_case flag)"
printf 'ksail cluster update --distribution-version v1.13.14\n' >"$dir/scripts/update.sh"
expect_hold "$dir" 1 'scripts/update.sh sets a Talos setting'

# Changes that leave the image alone pass.
dir="$(hold_case unchanged)"
expect_hold "$dir" 0 ''

dir="$(hold_case safe-changes)"
yq -i '.spec.cluster.talos.extensions |= reverse | .spec.cluster.kubernetesVersion = "v1.36.5"' "$dir/ksail.prod.yaml"
printf '# install: extraKernelArgs\nmachine:\n  sysctls:\n    vm.swappiness: "10"\n' >"$dir/talos/workers/swap.yaml"
expect_hold "$dir" 0 ''

# A file that is missing, empty or broken never passes.
dir="$(hold_case no-config)"
rm -- "$dir/ksail.prod.yaml"
expect_hold "$dir" 2 'cannot read the Talos version'

dir="$(hold_case broken-config)"
printf 'spec: [\n' >"$dir/ksail.prod.yaml"
expect_hold "$dir" 2 'cannot read the Talos version'

dir="$(hold_case no-extensions)"
yq -i 'del(.spec.cluster.talos.extensions)' "$dir/ksail.prod.yaml"
expect_hold "$dir" 2 'cannot read the Talos extensions'

dir="$(hold_case no-kernel-arguments)"
rm -- "$dir/$kernel_args_file"
expect_hold "$dir" 2 "cannot read the kernel arguments from $kernel_args_file"

dir="$(hold_case empty-kernel-arguments)"
: >"$dir/$kernel_args_file"
expect_hold "$dir" 2 "cannot read the kernel arguments from $kernel_args_file"

dir="$(hold_case no-patches)"
rm -r -- "$dir/talos/workers"
expect_hold "$dir" 2 'cannot read the Talos patches'

dir="$(hold_case no-workflows)"
rm -r -- "$dir/.github"
expect_hold "$dir" 2 'cannot search .github and scripts'

printf 'PASS: the Talos version, extensions and kernel arguments match production\n'
printf 'PASS: every file naming the Talos version is moved by Renovate or on the Talos checklist\n'
