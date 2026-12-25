#!/usr/bin/env bash
# Scan one built image for known vulnerabilities and decide whether it may be signed.
#
# The policy: a critical vulnerability with a released fix blocks the image. Everything else is
# counted and does not block. To accept a blocking one, add its ID with a reason and the issue that
# removes it to the `vulnerabilities` list of .trivyignore.yaml, through review.
#
# Public logs carry counts only. Run the printed command to see which packages are affected.
#
# Usage: scan-image.sh <image> [--content-only]
#   --content-only  the image holds files and no software, so a scan that finds no package is right
#
# Exit codes: 0 may be signed · 1 blocked · 2 UNKNOWN (usage, a failed scan, an unusable report,
# or a report that examined nothing). 2 is never "clean".
set -euo pipefail

unknown() {
  printf 'scan-image: UNKNOWN: %s\n' "$1" >&2
  exit 2
}

[[ $# -ge 1 && $# -le 2 && -n "$1" && "$1" != -* ]] || unknown 'usage: scan-image.sh <image> [--content-only]'
image="$1"
content_only=0
if [[ $# -eq 2 ]]; then
  [[ "$2" == --content-only ]] || unknown "unknown option: $2"
  content_only=1
fi
root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
ignore="${root}/.trivyignore.yaml"
[[ -f "${ignore}" ]] || unknown "${ignore} is missing"
work="$(mktemp -d)" || unknown 'no work directory'
trap 'rm -rf "${work}"' EXIT
report="${work}/report.json"

# Trivy's own exit code stays out of the verdict, so a failed scan cannot look like a finding.
trivy image --quiet --scanners vuln --list-all-pkgs --format json --exit-code 0 \
  --ignorefile "${ignore}" --output "${report}" "${image}" || unknown 'the scan failed'
counts="$(jq -ers '
  select(length == 1) | .[0]
  | select(type == "object" and (.ArtifactName | type == "string"))
  | [.Results[]?] as $results
  | [$results[] | .Vulnerabilities[]?] as $found
  | def fixed: (.FixedVersion // "") != "";
    [([$results[] | .Packages[]?] | length),
     ([$found[] | select(.Severity == "CRITICAL" and fixed)] | length),
     ([$found[] | select(.Severity == "CRITICAL" and (fixed | not))] | length),
     ([$found[] | select(.Severity == "HIGH" and fixed)] | length),
     ($found | length)]
  | join(" ")
' "${report}" 2>/dev/null)" || unknown 'the scan report is not usable'
read -r packages blocking unfixed high total <<<"${counts}"
[[ "${packages}" -gt 0 || "${content_only}" -eq 1 ]] || unknown 'the scan found no package to examine'

printf 'scan-image: %s packages, %s vulnerabilities: %s critical with a fix, %s critical without one, %s high with a fix\n' \
  "${packages}" "${total}" "${blocking}" "${unfixed}" "${high}"
if [[ "${blocking}" -gt 0 ]]; then
  printf 'scan-image: BLOCKED. List them with: trivy image --scanners vuln --severity CRITICAL --ignore-unfixed --ignorefile .trivyignore.yaml %s\n' "${image}" >&2
  exit 1
fi
