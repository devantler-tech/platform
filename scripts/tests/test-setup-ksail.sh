#!/usr/bin/env bash
set -euo pipefail

repo_root=$(git rev-parse --show-toplevel)
test_root=$(mktemp -d "${TMPDIR:-/tmp}/test-setup-ksail.XXXXXX")
trap 'rm -rf "${test_root}"' EXIT

fixture_dir="${test_root}/fixtures"
fake_bin="${test_root}/bin"
runner_temp="${test_root}/runner"
mkdir -p "${fixture_dir}" "${fake_bin}" "${runner_temp}"

printf '#!/usr/bin/env bash\nexit 0\n' >"${fixture_dir}/ksail"
chmod +x "${fixture_dir}/ksail"
tar -czf "${fixture_dir}/ksail.tar.gz" -C "${fixture_dir}" ksail
digest=$(sha256sum "${fixture_dir}/ksail.tar.gz" | cut -d' ' -f1)

printf '{"assets":[{"name":"ksail_7.178.25_linux_amd64.tar.gz","id":1,"digest":"sha256:%s"},{"name":"ksail_7.178.25_checksums.txt","id":2}]}\n' \
  "${digest}" >"${fixture_dir}/release.json"
printf '%s  ksail_7x178x25_linux_amd64.tar.gz\n' "${digest}" >"${fixture_dir}/checksums.txt"

cat >"${fake_bin}/curl" <<'FAKE_CURL'
#!/usr/bin/env bash
set -euo pipefail

output=''
url=''
retry=0
while [ "$#" -gt 0 ]; do
  case "$1" in
    --retry)
      retry=$2
      shift 2
      ;;
    --retry-delay | --retry-max-time | --proto | --proto-redir | --write-out)
      shift 2
      ;;
    -o | --output)
      output=$2
      shift 2
      ;;
    -H)
      if [ "$2" = 'Authorization: Bearer test-token' ]; then
        touch "${TEST_AUTH_MARKER}"
      fi
      shift 2
      ;;
    -*) shift ;;
    *)
      url=$1
      shift
      ;;
  esac
done

printf '%s %s\n' "${retry}" "${url}" >>"${TEST_RETRY_LOG}"

case "${url}" in
  */ksail_7.178.25_linux_amd64.tar.gz | */releases/assets/1 | */ksail_7.178.25_linux_arm64.tar.gz | */releases/assets/3)
    cp "${TEST_FIXTURE_DIR}/ksail.tar.gz" "${output}"
    ;;
  */releases/tags/v7.178.25)
    cp "${TEST_FIXTURE_DIR}/release.json" "${output}"
    ;;
  */ksail_7.178.25_checksums.txt | */releases/assets/2)
    cp "${TEST_FIXTURE_DIR}/checksums.txt" "${output}"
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

cat >"${fake_bin}/ksail" <<'FAKE_KSAIL'
#!/usr/bin/env bash
exit 0
FAKE_KSAIL

cat >"${fake_bin}/uname" <<'FAKE_UNAME'
#!/usr/bin/env bash
set -euo pipefail
[[ "$#" == 1 && "$1" == -m ]]
printf '%s\n' "${TEST_MACHINE_ARCH}"
FAKE_UNAME
chmod +x "${fake_bin}/uname"

chmod +x \
  "${fake_bin}/curl" \
  "${fake_bin}/sudo" \
  "${fake_bin}/ksail"

run_installer() {
  local machine_arch="${1:-x86_64}"
  if output=$(
    cd "${repo_root}" &&
      PATH="${fake_bin}:${PATH}" \
        RUNNER_TEMP="${runner_temp}" \
        KSAIL_VERSION='7.178.25' \
        GITHUB_TOKEN='test-token' \
        TEST_FIXTURE_DIR="${fixture_dir}" \
        TEST_AUTH_MARKER="${test_root}/authenticated" \
        TEST_INSTALL_MARKER="${test_root}/installed" \
        TEST_RETRY_LOG="${test_root}/retries" \
        TEST_MACHINE_ARCH="${machine_arch}" .github/scripts/setup-ksail.sh 2>&1
  ); then
    status=0
  else
    status=$?
  fi
}

assert_rejected_before_install() {
  expected_output=$1

  if [ "${status}" -eq 0 ]; then
    printf 'expected setup-ksail.sh to reject invalid release evidence\n' >&2
    exit 1
  fi

  if [ -e "${test_root}/installed" ]; then
    printf 'setup-ksail.sh attempted installation before release verification\n' >&2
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

assert_callsite_passes_token() {
  callsite=$1

  if ! awk '
    /GITHUB_TOKEN:.*github\.token/ { token_line = NR }
    /\.github\/scripts\/setup-ksail\.sh/ && token_line && NR - token_line <= 10 { found = 1 }
    END { exit !found }
  ' "${callsite}"; then
    printf 'setup-ksail call site does not pass github.token: %s\n' "${callsite}" >&2
    exit 1
  fi
}

for callsite in \
  .github/actions/deploy-prod/action.yml \
  .github/workflows/ci.yaml \
  .github/workflows/dr-rebuild.yaml \
  .github/workflows/validate-main.yaml; do
  assert_callsite_passes_token "${callsite}"
done

run_installer
assert_rejected_before_install 'no published checksum for ksail_7.178.25_linux_amd64.tar.gz'

if [ ! -e "${test_root}/authenticated" ]; then
  printf 'setup-ksail.sh did not authenticate the release-metadata request\n' >&2
  exit 1
fi

# With a token, both release assets come from the authenticated asset API (#5942).
for asset in ksail_7.178.25_linux_amd64.tar.gz ksail_7.178.25_checksums.txt; do
  case "${output}" in
    *"release-asset asset=${asset} path=authenticated status="*" result=served"*) ;;
    *)
      printf 'setup-ksail.sh did not download %s through the authenticated asset API:\n%s\n' "${asset}" "${output}" >&2
      exit 1
      ;;
  esac
done

# A release that does not list the assets falls back to the public URL, and the
# digest checks still decide the install.
printf '%s  ksail_7.178.25_linux_amd64.tar.gz\n' "${digest}" >"${fixture_dir}/checksums.txt"
printf '{"assets":[{"name":"ksail_7.178.25_linux_amd64.tar.gz","digest":"sha256:%064d"}]}\n' \
  0 >"${fixture_dir}/release.json"

run_installer
assert_rejected_before_install 'release metadata digest mismatch for ksail_7.178.25_linux_amd64.tar.gz'
case "${output}" in
  *'release-asset asset=ksail_7.178.25_linux_amd64.tar.gz path=anonymous status='*' result=served'*) ;;
  *)
    printf 'setup-ksail.sh did not fall back to the public URL for an unlisted asset:\n%s\n' "${output}" >&2
    exit 1
    ;;
esac

# One momentary error from the release host must not fail the job (#4549): every
# download that decides the install asks curl to retry transient failures. Each
# is asserted by URL, so a download that stops retrying, or one that is no longer
# made at all, fails here rather than passing unread.
for url_suffix in \
  /ksail_7.178.25_linux_amd64.tar.gz \
  /ksail_7.178.25_checksums.txt \
  /releases/assets/1 \
  /releases/assets/2 \
  /releases/tags/v7.178.25; do
  verdict=$(awk -v suffix="${url_suffix}" '
    substr($2, length($2) - length(suffix) + 1) == suffix { seen = 1; if ($1 !~ /^[1-9][0-9]*$/) bad = 1 }
    END { print (seen && !bad) ? "retried" : "not-retried" }
  ' "${test_root}/retries")
  case "${verdict}" in
    retried) ;;
    *)
      printf 'setup-ksail.sh does not retry transient failures for: %s\n' "${url_suffix}" >&2
      exit 1
      ;;
  esac
done

for target in x86_64:amd64:1 aarch64:arm64:3; do
  IFS=: read -r machine arch asset_id <<<"${target}"
  asset="ksail_7.178.25_linux_${arch}.tar.gz"
  printf '{"assets":[{"name":"%s","id":%s,"digest":"sha256:%s"},{"name":"ksail_7.178.25_checksums.txt","id":2}]}\n' \
    "${asset}" "${asset_id}" "${digest}" >"${fixture_dir}/release.json"
  printf '%s  %s\n' "${digest}" "${asset}" >"${fixture_dir}/checksums.txt"
  run_installer "${machine}"
  if [ "${status}" -ne 0 ] || [ ! -e "${test_root}/installed" ]; then
    printf 'setup-ksail.sh did not install the verified archive for %s:\n%s\n' "${machine}" "${output}" >&2
    exit 1
  fi
  rm -f "${test_root}/installed"
done

# The Arm64 archive must have its own entry in both sources.
printf '%s  ksail_7.178.25_linux_amd64.tar.gz\n' "${digest}" >"${fixture_dir}/checksums.txt"
run_installer aarch64
assert_rejected_before_install 'no published checksum for ksail_7.178.25_linux_arm64.tar.gz'

rm -f "${test_root}/retries"
run_installer riscv64
assert_rejected_before_install 'unsupported KSail runner architecture: riscv64'
if [ -e "${test_root}/retries" ]; then
  printf 'setup-ksail.sh downloaded release assets for an unsupported architecture\n' >&2
  exit 1
fi

printf 'setup-ksail dual-source verification tests passed\n'
