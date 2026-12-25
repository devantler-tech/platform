#!/usr/bin/env bash
# Runs the committed setup's organization domain step against a fictional API. No cluster,
# credentials or identity accounts are used.
set -euo pipefail

repo_root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
scratch="$(mktemp -d)"
trap 'rm -rf "$scratch"' EXIT

yq -r '.spec.jobTemplate.spec.template.spec.containers[] | select(.name == "setup") | .command[2]' \
  "$repo_root/k8s/bases/apps/customer-identity/cron-job-setup.yaml" |
  awk '/# --- Organization domains / { selected=1; print; next } selected && /# --- / { selected=0 } selected' >"$scratch/step.sh"
[[ -s $scratch/step.sh ]] || {
  echo 'No organization domain step found' >&2
  exit 1
}

fail() {
  echo "$1" >&2
  exit 1
}
api() {
  case "$1 $2" in
    'GET /admin/v1/policies/domain') cat "$scratch/answer.json" ;;
    'PUT /admin/v1/policies/domain') printf '%s\n' "$3" >>"$scratch/writes" ;;
    *) fail "Unexpected API call: $1 $2" ;;
  esac
}
# run <answer>: runs the step the way the setup does, and records its writes.
run() (
  set -euo pipefail
  printf '%s\n' "$1" >"$scratch/answer.json"
  : >"$scratch/writes"
  changes=()
  # shellcheck disable=SC1091
  source "$scratch/step.sh"
  printf '%s\n' "${#changes[@]}" >"$scratch/changes"
)

run '{"policy":{"details":{"sequence":"7"},"userLoginMustBeDomain":true,"isDefault":true}}'
[[ $(cat "$scratch/writes") == '{"smtpSenderAddressMatchesInstanceDomain":false,"userLoginMustBeDomain":true,"validateOrgDomains":true}' ]] ||
  fail 'The step must require proof and send every other field back as read'
[[ $(cat "$scratch/changes") == 1 ]] || fail 'The change must be reported once'

run '{"policy":{"validateOrgDomains":true,"smtpSenderAddressMatchesInstanceDomain":true}}'
[[ ! -s $scratch/writes && $(cat "$scratch/changes") == 0 ]] || fail 'A policy that already requires proof is left alone'

for unreadable in '{}' '{"policy":null}' 'no answer'; do
  if (run "$unreadable") >/dev/null 2>&1; then fail "An unreadable policy must stop the setup: $unreadable"; fi
  [[ ! -s $scratch/writes ]] || fail 'An unreadable policy must not be overwritten'
done
echo 'PASS: organizations must prove their domains, and nothing else in the policy changes'
