#!/usr/bin/env bash
set -euo pipefail

# The real script pins one version and one digest, so its constants cannot match
# a fixture. Each case runs the SHIPPED logic with those two constants
# substituted, and asserts the substitution actually fired — a silently failed
# rewrite would otherwise leave every case exercising the production pin against
# a fixture and "passing" for the wrong reason.

repo_root=$(git rev-parse --show-toplevel)
script_under_test="${repo_root}/.github/scripts/setup-talosctl.sh"
test_root=$(mktemp -d "${TMPDIR:-/tmp}/test-setup-talosctl.XXXXXX")
trap 'rm -rf "${test_root}"' EXIT

fixture_dir="${test_root}/fixtures"
fake_bin="${test_root}/bin"
runner_temp="${test_root}/runner"
mkdir -p "${fixture_dir}" "${fake_bin}" "${runner_temp}"

test_version='9.9.9'

printf '#!/usr/bin/env bash\nexit 0\n' >"${fixture_dir}/talosctl"
served_digest=$(sha256sum "${fixture_dir}/talosctl" | cut -d' ' -f1)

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
case "${url}" in
  */talosctl-linux-amd64)
    cp "${TEST_FIXTURE_DIR}/talosctl" "${output}"
    [ -z "${write_out}" ] || printf 200
    ;;
  */sha256sum.txt)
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

chmod +x "${fake_bin}/curl" "${fake_bin}/sudo" "${fake_bin}/talosctl"

# Build a copy of the shipped script with the two pinned constants replaced.
make_variant() {
  pinned_digest=$1
  variant="${test_root}/setup-talosctl-variant.sh"
  # The installer sources its download function from beside itself.
  cp "${repo_root}/.github/scripts/release-asset-download.sh" "${test_root}/"
  sed \
    -e "s|^TALOS_VERSION=.*|TALOS_VERSION=\"${test_version}\"|" \
    -e "s|^TALOSCTL_SHA256=.*|TALOSCTL_SHA256=\"${pinned_digest}\"|" \
    "${script_under_test}" >"${variant}"
  chmod +x "${variant}"
  # Assert the substitution fired in BOTH places, or every case below is vacuous.
  grep -qx "TALOS_VERSION=\"${test_version}\"" "${variant}" ||
    {
      printf 'version substitution did not fire\n' >&2
      exit 1
    }
  grep -qx "TALOSCTL_SHA256=\"${pinned_digest}\"" "${variant}" ||
    {
      printf 'digest substitution did not fire\n' >&2
      exit 1
    }
}

run_installer() {
  rm -f "${test_root}/installed"
  if output=$(
    cd "${repo_root}" &&
      PATH="${fake_bin}:${PATH}" \
        RUNNER_TEMP="${runner_temp}" \
        GITHUB_TOKEN="" \
        TEST_FIXTURE_DIR="${fixture_dir}" \
        TEST_INSTALL_MARKER="${test_root}/installed" \
        TEST_MANIFEST_REACHABLE="${manifest_reachable:-1}" \
        TEST_RETRY_LOG="${test_root}/retries" \
        "${test_root}/setup-talosctl-variant.sh" 2>&1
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
assert_rejected_before_install "the pinned talosctl digest is stale for v${test_version}"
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
# Inspect the named step in each caller. The CI path filter and the step that
# runs these tests also reference the installer, so a whole-file match cannot
# establish which code actually installs talosctl.
extract_setup_step() {
  awk -v step_name="$2" '
    /^[[:space:]]*-[[:space:]]*name:/ {
      label = $0
      sub(/^[[:space:]]*-[[:space:]]*name:[[:space:]]*/, "", label)
      sub(/[[:space:]]*$/, "", label)
      if (label == step_name) { in_step = 1; next }
    }
    in_step && /^[[:space:]]*-[[:space:]]*name:/ { in_step = 0 }
    in_step { print }
  ' "$1"
}

# The two assertions answer DIFFERENT questions and both are needed.
#
#   1. Step-scoped: the actual setup or validation step invokes the installer.
#   2. Whole-file: "no call site downloads talosctl directly, ANYWHERE". Scoping
#      this one narrows it: a raw install added as its OWN step, alongside an
#      untouched setup step, satisfies every step-scoped check -- and that is
#      precisely the shape this assertion exists to stop.
#
# Only `talosctl-linux-amd64` is checked whole-file. `curl` cannot be -- these
# workflows use it legitimately elsewhere -- so it stays inside the step, where
# any curl at all is wrong.
#
# Returns non-zero rather than exiting, so the fixtures below can assert that it
# actually fails when it should.
assert_callsite() {
  callsite_path="$1"
  callsite_label="$2"
  step_name="${3:-⚙️ Setup talosctl}"
  step=$(extract_setup_step "${callsite_path}" "${step_name}")
  # Assert the extraction fired: an empty block would make the checks below
  # pass without reading anything.
  if [ -z "${step}" ]; then
    printf 'no "%s" step found in %s\n' "${step_name}" "${callsite_label}" >&2
    return 1
  fi
  if ! grep -Eq '^[[:space:]]*(bash )?(\./)?\.github/scripts/setup-talosctl\.sh([[:space:]]+&&)?[[:space:]]*$' <<<"${step}"; then
    printf 'Step "%s" does not invoke the installer: %s\n' "${step_name}" "${callsite_label}" >&2
    return 1
  fi
  case "${step}" in
    *"curl"* | *"talosctl-linux-amd64"*)
      printf 'Setup talosctl step still downloads talosctl directly: %s\n' "${callsite_label}" >&2
      return 1
      ;;
  esac
  assert_no_raw_download "${callsite_path}" "${callsite_label}"
}

assert_no_raw_download() {
  if grep -q 'talosctl-linux-amd64' "$1"; then
    printf 'call site downloads talosctl directly outside its setup step: %s\n' "$2" >&2
    return 1
  fi
}

assert_callsite \
  "${repo_root}/tests/testkube/workflows/talos.yaml" \
  tests/testkube/workflows/talos.yaml 'Validate Talos machine configurations'
assert_no_raw_download "${repo_root}/.github/workflows/ci.yaml" .github/workflows/ci.yaml

for callsite in \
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
