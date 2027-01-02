#!/usr/bin/env bash
set -euo pipefail

# Run the shipped logic against fixture releases. Assert that the version
# and architecture-specific digest substitutions actually took effect.

repo_root=$(git rev-parse --show-toplevel)
script_under_test="${repo_root}/.github/scripts/setup-talosctl.sh"
test_root=$(mktemp -d "${TMPDIR:-/tmp}/test-setup-talosctl.XXXXXX")
trap 'rm -rf "${test_root}"' EXIT

fixture_dir="${test_root}/fixtures"
fake_bin="${test_root}/bin"
runner_temp="${test_root}/runner"
mkdir -p "${fixture_dir}" "${fake_bin}" "${runner_temp}"

test_version='v9.9.9'

printf '#!/usr/bin/env bash\n# amd64 fixture\nexit 0\n' >"${fixture_dir}/talosctl-linux-amd64"
printf '#!/usr/bin/env bash\n# arm64 fixture\nexit 0\n' >"${fixture_dir}/talosctl-linux-arm64"
served_digest=$(sha256sum "${fixture_dir}/talosctl-linux-amd64" | cut -d' ' -f1)
served_arm_digest=$(sha256sum "${fixture_dir}/talosctl-linux-arm64" | cut -d' ' -f1)

# A digest that is syntactically valid and belongs to nothing.
absent_digest=$(printf '%064d' 0)

cat >"${fake_bin}/curl" <<'FAKE_CURL'
#!/usr/bin/env bash
set -euo pipefail
output=''
url=''
retry=0
write_out=''
while [ "$#" -gt 0 ]; do
  case "$1" in
    -o | --output) output=$2; shift 2 ;;
    --retry) retry=$2; shift 2 ;;
    --retry-delay | --retry-max-time | --proto | --proto-redir) shift 2 ;;
    --write-out) write_out=$2; shift 2 ;;
    -*) shift ;;
    *) url=$1; shift ;;
  esac
done
printf '%s %s\n' "${retry}" "${url}" >>"${TEST_RETRY_LOG}"
release_base="https://github.com/siderolabs/talos/releases/download/${TEST_RELEASE_TAG}"
case "${url}" in
  "${release_base}"/talosctl-linux-amd64 | "${release_base}"/talosctl-linux-arm64)
    cp "${TEST_FIXTURE_DIR}/${url##*/}" "${output}"
    [ -z "${write_out}" ] || printf 200
    ;;
  "${release_base}"/sha256sum.txt)
    if [ "${TEST_MANIFEST_REACHABLE}" != '1' ]; then
      exit 22
    fi
    if [ -n "${output}" ]; then
      cp "${TEST_FIXTURE_DIR}/sha256sum.txt" "${output}"
    else
      cat "${TEST_FIXTURE_DIR}/sha256sum.txt"
    fi
    ;;
  *)
    printf 'unexpected URL: %s\n' "${url}" >&2
    exit 2
    ;;
esac
FAKE_CURL

cat >"${fake_bin}/sudo" <<'FAKE_SUDO'
#!/usr/bin/env bash
set -euo pipefail
touch "${TEST_INSTALL_MARKER}"
FAKE_SUDO

cat >"${fake_bin}/talosctl" <<'FAKE_TALOSCTL'
#!/usr/bin/env bash
exit 0
FAKE_TALOSCTL

cat >"${fake_bin}/uname" <<'FAKE_UNAME'
#!/usr/bin/env bash
set -euo pipefail
[[ "$#" == 1 && "$1" == -m ]]
printf '%s\n' "${TEST_MACHINE_ARCH}"
FAKE_UNAME

chmod +x "${fake_bin}/curl" "${fake_bin}/sudo" "${fake_bin}/talosctl" "${fake_bin}/uname"

make_variant() {
  local pinned_digest=$1
  local pinned_arm_digest=${2:-"${absent_digest}"}
  local pinned_arm_version=${3:-"${test_version}"}
  local variant="${test_root}/setup-talosctl-variant.sh"
  # The installer sources its download function from beside itself.
  cp "${repo_root}/.github/scripts/release-asset-download.shlib" "${test_root}/"
  sed \
    -e "s|^TALOS_VERSION=.*|TALOS_VERSION=\"${test_version}\"|" \
    -e "s|^TALOSCTL_SHA256=.*|TALOSCTL_SHA256=\"${pinned_digest}\"|" \
    -e "s|^TALOSCTL_ARM64_VERSION=.*|TALOSCTL_ARM64_VERSION=\"${pinned_arm_version}\"|" \
    -e "s|^TALOSCTL_ARM64_SHA256=.*|TALOSCTL_ARM64_SHA256=\"${pinned_arm_digest}\"|" \
    "${script_under_test}" >"${variant}"
  chmod +x "${variant}"
  # Assert each replacement before exercising the installer.
  grep -Fqx "TALOS_VERSION=\"${test_version}\"" "${variant}" ||
    {
      printf 'version substitution did not fire\n' >&2
      exit 1
    }
  grep -qx "TALOSCTL_SHA256=\"${pinned_digest}\"" "${variant}" ||
    {
      printf 'digest substitution did not fire\n' >&2
      exit 1
    }
  grep -Fqx "TALOSCTL_ARM64_VERSION=\"${pinned_arm_version}\"" "${variant}" ||
    {
      printf 'Arm64 version substitution did not fire\n' >&2
      exit 1
    }
  grep -qx "TALOSCTL_ARM64_SHA256=\"${pinned_arm_digest}\"" "${variant}" ||
    {
      printf 'Arm64 digest substitution did not fire\n' >&2
      exit 1
    }
}

run_installer() {
  local machine_arch="${1:-x86_64}"
  if [ "$#" -gt 0 ]; then
    shift
  fi
  rm -f "${test_root}/installed"
  if output=$(
    cd "${repo_root}" &&
      PATH="${fake_bin}:${PATH}" \
        RUNNER_TEMP="${runner_temp}" \
        GITHUB_TOKEN="" \
        TEST_FIXTURE_DIR="${fixture_dir}" \
        TEST_RELEASE_TAG="${test_version}" \
        TEST_INSTALL_MARKER="${test_root}/installed" \
        TEST_MANIFEST_REACHABLE="${manifest_reachable:-1}" \
        TEST_RETRY_LOG="${test_root}/retries" \
        TEST_MACHINE_ARCH="${machine_arch}" "${test_root}/setup-talosctl-variant.sh" "$@" 2>&1
  ); then
    status=0
  else
    status=$?
  fi
}

assert_installed() {
  if [ "${status}" -ne 0 ]; then
    printf 'expected install to succeed, got status %s:\n%s\n' "${status}" "${output}" >&2
    exit 1
  fi
  if [ ! -e "${test_root}/installed" ]; then
    printf 'expected the binary to be installed, but sudo install never ran\n' >&2
    exit 1
  fi
}

assert_rejected_before_install() {
  expected_output=$1
  if [ "${status}" -eq 0 ]; then
    printf 'expected setup-talosctl.sh to reject the download\n%s\n' "${output}" >&2
    exit 1
  fi
  # The exit status alone does not prove the guard held — assert the side effect.
  if [ -e "${test_root}/installed" ]; then
    printf 'setup-talosctl.sh installed the binary despite failing verification\n' >&2
    exit 1
  fi
  case "${output}" in
    *"${expected_output}"*) ;;
    *)
      printf 'unexpected failure output: %s\n' "${output}" >&2
      exit 1
      ;;
  esac
}

# --- Updating only the Arm64 version must fail before contacting the release host.
make_variant "${served_digest}" "${served_arm_digest}" 'v9.9.10'
run_installer
assert_rejected_before_install 'talosctl architecture pins name different release tags'
if [ -e "${test_root}/retries" ]; then
  printf 'setup-talosctl.sh called curl with mismatched architecture version pins\n' >&2
  exit 1
fi

# --- Case 1: the served bytes match the pin -> installs.
printf '%s  talosctl-linux-amd64\n' "${served_digest}" >"${fixture_dir}/sha256sum.txt"
make_variant "${served_digest}"
run_installer
assert_installed

# --- Case 2: pin stale (the Renovate failure) -> names the digest to write.
# The served bytes match the release's published manifest; only the pin is behind.
printf '%s  talosctl-linux-amd64\n' "${served_digest}" >"${fixture_dir}/sha256sum.txt"
make_variant "${absent_digest}"
run_installer
assert_rejected_before_install "the pinned talosctl digest is stale for ${test_version}"
case "${output}" in
  *"${served_digest}"*) ;;
  *)
    printf 'stale-pin error did not name the digest to write: %s\n' "${output}" >&2
    exit 1
    ;;
esac

# --- Case 3: the bytes match neither the pin nor the manifest -> substitution.
printf '%s  talosctl-linux-amd64\n' "$(printf '%064d' 1)" >"${fixture_dir}/sha256sum.txt"
make_variant "${absent_digest}"
run_installer
assert_rejected_before_install 'match neither the pin nor'

# --- Case 4: manifest unreachable and pin mismatched -> still fails closed.
manifest_reachable=0
make_variant "${absent_digest}"
run_installer
assert_rejected_before_install 'could not be read, so whether the pin is stale or the bytes are wrong is undetermined'
manifest_reachable=1

# --- Case 5: every call site routes through the script, and none installs raw.
#
# Scoped to the "⚙️ Setup talosctl" STEP, not the whole file. A whole-file grep
# is vacuous in ci.yaml, which also names the installer in its path filter and
# in the step that runs this very suite — so reverting the real step to a raw
# download still matched, and the check passed over exactly the regression it
# exists to catch.
extract_setup_step() {
  awk '
    /^[[:space:]]*-[[:space:]]*name:[[:space:]]*⚙️ Setup talosctl[[:space:]]*$/ { in_step = 1; next }
    in_step && /^[[:space:]]*-[[:space:]]*name:/ { in_step = 0 }
    in_step { print }
  ' "$1"
}

# The two assertions answer DIFFERENT questions and both are needed.
#
#   1. Step-scoped: "the ⚙️ Setup talosctl step invokes the installer, and does
#      not download talosctl itself". Scoping is what makes this one real --
#      ci.yaml names the installer a second time in the step that lints it, so a
#      whole-file grep passed even with the real setup step deleted.
#   2. Whole-file: "no call site downloads talosctl directly, ANYWHERE". Scoping
#      this one narrows it: a raw install added as its OWN step, alongside an
#      untouched setup step, satisfies every step-scoped check -- and that is
#      precisely the shape this assertion exists to stop.
#
# Both Linux assets are checked whole-file. `curl` cannot be -- these
# workflows use it legitimately elsewhere -- so it stays inside the step, where
# any curl at all is wrong.
#
# Returns non-zero rather than exiting, so the fixtures below can assert that it
# actually fails when it should.
assert_callsite() {
  callsite_path="$1"
  callsite_label="$2"
  step=$(extract_setup_step "${callsite_path}")
  # Assert the extraction fired: an empty block would make the checks below
  # pass without reading anything.
  if [ -z "${step}" ]; then
    printf 'no "Setup talosctl" step found in %s\n' "${callsite_label}" >&2
    return 1
  fi
  case "${step}" in
    *".github/scripts/setup-talosctl.sh"*) ;;
    *)
      printf 'Setup talosctl step does not invoke the installer: %s\n' "${callsite_label}" >&2
      return 1
      ;;
  esac
  case "${step}" in
    *"curl"* | *"talosctl-linux-amd64"* | *"talosctl-linux-arm64"*)
      printf 'Setup talosctl step still downloads talosctl directly: %s\n' "${callsite_label}" >&2
      return 1
      ;;
  esac
  if grep -Eq 'talosctl-linux-(amd64|arm64)' "${callsite_path}"; then
    printf 'call site downloads talosctl directly outside its setup step: %s\n' "${callsite_label}" >&2
    return 1
  fi
}

for callsite in \
  .github/workflows/ci.yaml \
  .github/workflows/probe-image-signature-enforcement.yaml \
  .github/workflows/validate-image-verifier-liveness.yaml; do
  assert_callsite "${repo_root}/${callsite}" "${callsite}" || exit 1
done

# --- Case 7: the whole-file assertion, exercised against fixtures so it is
# pinned by something that can actually fail. A raw install as its OWN step
# leaves every step-scoped check satisfied.
callsite_fixture="${test_root}/callsite.yaml"

cat >"${callsite_fixture}" <<'FIXTURE'
name: fixture
jobs:
  build:
    steps:
      - name: ⚙️ Setup talosctl
        run: |
          .github/scripts/setup-talosctl.sh
      - name: 🚀 Do the thing
        run: |
          talosctl version --client
FIXTURE
if ! assert_callsite "${callsite_fixture}" 'fixture(clean)'; then
  printf 'a clean call-site fixture must pass\n' >&2
  exit 1
fi

cat >"${callsite_fixture}" <<'FIXTURE'
name: fixture
jobs:
  build:
    steps:
      - name: ⚙️ Setup talosctl
        run: |
          .github/scripts/setup-talosctl.sh
      - name: 😈 Smuggled raw install
        run: |
          curl -fsSL https://example.invalid/talosctl-linux-amd64 -o /tmp/talosctl
          sudo install /tmp/talosctl /usr/local/bin/talosctl
FIXTURE
if assert_callsite "${callsite_fixture}" 'fixture(smuggled)' 2>/dev/null; then
  printf 'a raw talosctl install in a NON-setup step must be rejected\n' >&2
  exit 1
fi
sed 's/talosctl-linux-amd64/talosctl-linux-arm64/' "${callsite_fixture}" >"${test_root}/callsite-arm64.yaml"
if assert_callsite "${test_root}/callsite-arm64.yaml" 'fixture(raw-arm64)' 2>/dev/null; then
  printf 'a direct Arm64 download outside the setup step must be rejected\n' >&2
  exit 1
fi

make_variant "${absent_digest}" "${served_arm_digest}"
run_installer aarch64
assert_installed
run_installer aarch64 --verify-amd64
assert_rejected_before_install 'talosctl digest mismatch'

make_variant "${served_digest}" "${served_digest}"
run_installer aarch64 --verify-amd64
if [ "${status}" -ne 0 ] || [ -e "${test_root}/installed" ] ||
  [[ "${output}" != *"Verified talosctl-linux-amd64 for ${test_version}"* ]]; then
  printf 'the Arm64 runner did not verify the x64 archive without installing it:\n%s\n' "${output}" >&2
  exit 1
fi
printf '%s  talosctl-linux-arm64\n' "${served_arm_digest}" >"${fixture_dir}/sha256sum.txt"
run_installer aarch64
assert_rejected_before_install "Set TALOSCTL_ARM64_SHA256 to ${served_arm_digest}"

run_installer riscv64
assert_rejected_before_install 'unsupported talosctl runner architecture: riscv64'

talos_setup=$(extract_setup_step "${repo_root}/.github/workflows/ci.yaml")
grep -qF '.github/scripts/setup-talosctl.sh --verify-amd64' <<<"${talos_setup}"

# --- Case 8: one momentary error from the release host must not fail the job
# (#4549). Every request for the binary across the cases above asked curl to
# retry transient failures; "seen" guards against passing without reading one.
verdict=$(awk '
  $2 ~ /\/talosctl-linux-amd64$/ { seen = 1; if ($1 !~ /^[1-9][0-9]*$/) bad = 1 }
  END { print (seen && !bad) ? "retried" : "not-retried" }
' "${test_root}/retries")
if [ "${verdict}" != 'retried' ]; then
  printf 'setup-talosctl.sh does not retry transient failures for the talosctl download\n' >&2
  exit 1
fi

printf 'setup-talosctl verification tests passed\n'
