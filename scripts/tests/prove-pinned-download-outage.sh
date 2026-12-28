#!/usr/bin/env bash

# Temporary hosted proof for #8781. Let curl reach unrelated URLs used by the
# same jobs. Refuse each pinned URL in the runner before invoking real curl.
set -euo pipefail

: "${RUNNER_TEMP:?this proof runs on a hosted runner}"
: "${GITHUB_PATH:?this proof runs before the three consumer jobs}"
proof_bin="${RUNNER_TEMP}/pinned-download-outage"
mkdir "${proof_bin}"
ln -s "$(command -v curl)" "${proof_bin}/curl-real"
awk '!/^#/ && NF == 2 { print $2 }' scripts/tests/pinned-downloads.txt >"${proof_bin}/addresses"
test -s "${proof_bin}/addresses"

cat >"${proof_bin}/curl" <<'WRAPPER'
#!/usr/bin/env bash
set -euo pipefail
bin_dir=${0%/*}
for arg in "$@"; do
  case "${arg}" in
    https://*)
      if grep -Fqx -- "${arg}" "${bin_dir}/addresses"; then
        printf 'Simulated connection failure for %s\n' "${arg}" >&2
        exit 7
      fi
      ;;
  esac
done
exec "${bin_dir}/curl-real" "$@"
WRAPPER
chmod +x "${proof_bin}/curl"

while IFS= read -r address; do
  status=0
  "${proof_bin}/curl" "${address}" || status=$?
  if [[ ${status} != 7 ]]; then
    printf 'FAIL: expected a simulated connection failure for %s\n' "${address}" >&2
    exit 1
  fi
done <"${proof_bin}/addresses"
"${proof_bin}/curl" --version >/dev/null
printf '%s\n' "${proof_bin}" >>"${GITHUB_PATH}"
