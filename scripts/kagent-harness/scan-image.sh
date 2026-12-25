#!/usr/bin/env bash
# Scan one built image for known vulnerabilities and decide whether it may be signed.
#
# The policy: a critical vulnerability with a released fix blocks the image. Every other
# vulnerability Trivy reports is counted and does not block. Trivy finds Alpine packages and Go
# binaries here; it does not recognise the Claude Code and Codex CLIs, so this says nothing about
# them.
#
# To accept a blocking vulnerability, add its ID with a reason and the issue that removes it to the
# `vulnerabilities` list of .trivyignore.yaml, through review. That change is scanned on its pull
# request but publishes nothing: once it is merged, run the publish workflow by hand.
#
# An image stays unpublished after any refused or cancelled publish run, because a later push only
# publishes images whose own files changed. Run the publish workflow by hand then too.
#
# Public logs carry counts only. Run the printed command to see which packages are affected.
#
# Usage: scan-image.sh <image> <build target>
#   The target says what the scan must have examined: Alpine packages and binaries in a harness
#   and in the controller, a binary in the memory service, and nothing in the plugin package,
#   which holds only files.
#
# Exit codes: 0 may be signed · 1 blocked · 2 UNKNOWN (usage, a failed scan, an unusable report,
# or a report that did not examine what the target holds). 2 is never "clean".
set -euo pipefail

unknown() {
  printf 'scan-image: UNKNOWN: %s\n' "$1" >&2
  exit 2
}

[[ $# -eq 2 && -n "$1" && "$1" != -* ]] || unknown 'usage: scan-image.sh <image> <build target>'
image="$1"
case "$2" in
  claude | codex | native | controller) need_os=1 need_binaries=1 ;;
  portfolio-memory) need_os=0 need_binaries=1 ;;
  agent-plugin) need_os=0 need_binaries=0 ;;
  *) unknown "unknown build target: $2" ;;
esac
root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
ignore="${root}/.trivyignore.yaml"
[[ -f "${ignore}" ]] || unknown "${ignore} is missing"
work="$(mktemp -d)" || unknown 'no work directory'
trap 'rm -rf "${work}"' EXIT
report="${work}/report.json"
# An empty configuration keeps a trivy.yaml in the working directory from narrowing the scan.
: >"${work}/trivy.yaml"
# Trivy also reads TRIVY_* variables, and some of them hide findings. Keep only the cache folder.
while read -r name; do
  [[ "${name}" == TRIVY_CACHE_DIR ]] || unset "${name}"
done < <(compgen -e TRIVY_ || true)

# Trivy's own exit code stays out of the verdict, so a failed scan cannot look like a finding.
trivy image --config "${work}/trivy.yaml" --quiet --scanners vuln --pkg-types os,library \
  --severity UNKNOWN,LOW,MEDIUM,HIGH,CRITICAL --list-all-pkgs --format json --exit-code 0 \
  --ignorefile "${ignore}" --output "${report}" "${image}" || unknown 'the scan failed'
counts="$(jq -ers '
  select(length == 1) | .[0]
  | select(type == "object" and (.ArtifactName | type == "string"))
  | [.Results[]?] as $results
  | [$results[] | .Vulnerabilities[]?] as $found
  | def fixed: (.FixedVersion // "") != "";
    def packages($class): [$results[] | select(.Class == $class) | .Packages[]?] | length;
    [packages("os-pkgs"),
     packages("lang-pkgs"),
     ([$found[] | select(.Severity == "CRITICAL" and fixed)] | length),
     ([$found[] | select(.Severity == "CRITICAL" and (fixed | not))] | length),
     ([$found[] | select(.Severity == "HIGH" and fixed)] | length),
     ($found | length)]
  | join(" ")
' "${report}" 2>/dev/null)" || unknown 'the scan report is not usable'
read -r os binaries blocking unfixed high total <<<"${counts}"
[[ "${os}" -ge "${need_os}" ]] || unknown 'the scan examined no operating system package'
[[ "${binaries}" -ge "${need_binaries}" ]] || unknown 'the scan examined no binary'

printf 'scan-image: %s system and %s binary packages, %s vulnerabilities: %s critical with a fix, %s critical without one, %s high with a fix\n' \
  "${os}" "${binaries}" "${total}" "${blocking}" "${unfixed}" "${high}"
if [[ "${blocking}" -gt 0 ]]; then
  printf 'scan-image: BLOCKED. List them with: trivy image --scanners vuln --severity CRITICAL --ignore-unfixed --ignorefile .trivyignore.yaml %s\n' "${image}" >&2
  exit 1
fi
