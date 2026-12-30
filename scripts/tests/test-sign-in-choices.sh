#!/usr/bin/env bash
# Runs the committed setup's "Ways to sign in" step against a fictional API. No cluster,
# credentials or identity accounts are used.
set -euo pipefail

repo_root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
manifest="$repo_root/k8s/bases/apps/customer-identity/cron-job-setup.yaml"
scratch="$(mktemp -d)"
trap 'rm -rf "$scratch"' EXIT

setup_container='.spec.jobTemplate.spec.template.spec.containers[] | select(.name == "setup")'
yq -r "$setup_container | .command[2]" "$manifest" >"$scratch/setup.sh"
awk '/# --- Ways to sign in / { selected=1; print; next } selected && /# --- / { selected=0 } selected' \
  "$scratch/setup.sh" >"$scratch/step.sh"
# The policy helpers the step shares with the rest of the setup, as committed.
awk '/^normalise_policy=/ { selected=1 } selected { print } selected && /disableLoginWithPhone.*}.$/ { selected=0 }' \
  "$scratch/setup.sh" >"$scratch/helpers.sh"
awk '/^policy_from_instance\(\) \{/ { selected=1 } selected { print } selected && /^}$/ { selected=0 }' \
  "$scratch/setup.sh" >>"$scratch/helpers.sh"
[[ -s $scratch/step.sh ]] || {
  echo 'No sign-in step found' >&2
  exit 1
}
if ! grep -q '^policy_from_instance() {' "$scratch/helpers.sh" || ! grep -q '^normalise_policy=' "$scratch/helpers.sh"; then
  echo 'No policy helpers found' >&2
  exit 1
fi

fail() {
  echo "$1" >&2
  exit 1
}
[[ $(yq -r "$setup_container | .env[] | select(.name == \"PORTAL_OPERATOR_GITHUB_ONLY\") | .value" "$manifest") == off ]] ||
  fail 'The committed switch must be off until a run in production confirmed the operator link'

both='["SECOND_FACTOR_TYPE_OTP","SECOND_FACTOR_TYPE_U2F"]'
export instance_policy='{"allowUsernamePassword":true,"allowExternalIdp":true,"forceMfa":true,"ignoreUnknownUsernames":true,
  "defaultRedirectUri":"https://portal.devantler.tech/","passwordCheckLifetime":"900s","externalLoginCheckLifetime":"900s",
  "mfaInitSkipLifetime":"0s","secondFactorCheckLifetime":"900s","multiFactorCheckLifetime":"900s","disableLoginWithPhone":true}'

org_label() { printf 'org[%s]' "$1"; }
api() {
  local method=$1 route=$2 body=${3:-}
  printf '%s %s %s %s\n' "${api_org:-instance}" "$method" "$route" "$body" >>"$scratch/calls"
  case "${api_org:-instance} $method $route" in
    'instance GET /admin/v1/policies/login') cat "$scratch/instance.json" ;;
    'customers GET /management/v1/policies/login') cat "$scratch/customers.json" ;;
    'operators GET /management/v1/policies/login') cat "$scratch/operators.json" ;;
    'instance POST /admin/v1/policies/login/second_factors' | 'customers POST /management/v1/policies/login/second_factors' | \
      'operators DELETE /management/v1/policies/login')
      printf '%s %s %s %s\n' "${api_org:-instance}" "$method" "$route" "$body" >>"$scratch/writes"
      ;;
    *) fail "Unexpected API call: ${api_org:-instance} $method $route" ;;
  esac
}
connect() {
  local body=${2:-}
  printf 'connect %s %s\n' "$1" "$body" >>"$scratch/calls"
  case $1 in
    zitadel.user.v2.UserService/ListUsers)
      jq -e '.queries == [{inUserIdsQuery: {userIds: ["operator-1"]}}]' <<<"$body" >/dev/null || fail 'Wrong operator lookup'
      cat "$scratch/operators-users.json"
      ;;
    zitadel.user.v2.UserService/ListAuthenticationFactors)
      jq -e '.userId == "operator-1" and (.states | length == 2)' <<<"$body" >/dev/null || fail 'Wrong second-step lookup'
      if [[ -s $scratch/writes ]] && grep -q Remove "$scratch/writes"; then cat "$scratch/factors-after.json"; else cat "$scratch/factors.json"; fi
      ;;
    zitadel.user.v2.UserService/ListIDPLinks) cat "$scratch/links.json" ;;
    zitadel.user.v2.UserService/Remove*)
      jq -e '.userId == "operator-1"' <<<"$body" >/dev/null || fail 'A second step was removed from another account'
      printf '%s %s\n' "${1##*/}" "$body" >>"$scratch/writes"
      ;;
    *) fail "Unexpected call: $1" ;;
  esac
}
ensure_login_policy() {
  printf 'policy %s %s %s %s\n' "$1" "$3" "${4:-}" "$2" >>"$scratch/writes"
}

# run <switch>: runs the step the way the setup does, and records its writes and changes.
run() (
  set -euo pipefail
  : >"$scratch/writes"
  : >"$scratch/calls"
  changes=()
  # The values the earlier setup steps leave behind.
  # shellcheck disable=SC2034
  org_id=admins customers_org_id=customers portal_operator_id=operator-1 portal_operators_org='Portal operators'
  if [[ $1 != unset ]]; then export PORTAL_OPERATOR_GITHUB_ONLY=$1; fi
  # shellcheck disable=SC1091
  source "$scratch/helpers.sh"
  # shellcheck disable=SC1091
  source "$scratch/step.sh"
  printf '%s\n' "${#changes[@]}" >"$scratch/changes"
)
refused() {
  if (run "$@") >/dev/null 2>&1; then return 1; fi
}
policy() { jq -nc --argjson p "$1" '{policy: $p}'; }
operator() { jq -nc --arg o "$1" --arg s "${2:-USER_STATE_ACTIVE}" '{result: [{userId: "operator-1", state: $s, details: {resourceOwner: $o}}]}'; }

policy "{\"secondFactors\":$both}" >"$scratch/instance.json"
policy "{\"secondFactors\":$both}" >"$scratch/customers.json"
policy '{"isDefault":true}' >"$scratch/operators.json"
operator operators >"$scratch/operators-users.json"
printf '{"result":[{"state":"AUTH_FACTOR_STATE_READY","u2f":{"id":"key-1","name":"laptop"}}]}\n' >"$scratch/factors.json"
printf '{}\n' >"$scratch/factors-after.json"
export shared_customer_idp=shared-github
export admin_github_id=1001
printf '{"result":[{"idpId":"shared-github","userId":"1001","userName":"someone"}]}\n' >"$scratch/links.json"

# --- The second step after a password ------------------------------------------------
for switch in unset off; do
  run "$switch"
  [[ ! -s $scratch/writes && $(cat "$scratch/changes") == 0 ]] || fail 'A complete setup must be left alone'
  if grep -q 'ListAuthenticationFactors' "$scratch/calls"; then fail 'Off must not look at the operator second steps'; fi
done

policy '{"secondFactors":["SECOND_FACTOR_TYPE_U2F"]}' >"$scratch/instance.json"
policy '{"secondFactors":["SECOND_FACTOR_TYPE_OTP","SECOND_FACTOR_TYPE_OTP_EMAIL"]}' >"$scratch/customers.json"
run off
[[ $(cat "$scratch/writes") == 'instance POST /admin/v1/policies/login/second_factors {"type":"SECOND_FACTOR_TYPE_OTP"}
customers POST /management/v1/policies/login/second_factors {"type":"SECOND_FACTOR_TYPE_U2F"}' ]] ||
  fail 'A missing choice must be added where it is missing, and nothing else changed'
[[ $(cat "$scratch/changes") == 2 ]] || fail 'Each added choice must be reported once'

policy '{}' >"$scratch/instance.json"
policy '{"isDefault":true,"secondFactors":[]}' >"$scratch/customers.json"
run off
[[ $(cat "$scratch/writes") == 'instance POST /admin/v1/policies/login/second_factors {"type":"SECOND_FACTOR_TYPE_OTP"}
instance POST /admin/v1/policies/login/second_factors {"type":"SECOND_FACTOR_TYPE_U2F"}' ]] ||
  fail 'An organization without its own policy follows the instance and gets no write'

for unreadable in '{}' '{"policy":null}' '{"policy":{"secondFactors":"all"}}' 'no answer'; do
  printf '%s\n' "$unreadable" >"$scratch/instance.json"
  refused off || fail "Unreadable sign-in choices must stop the setup: $unreadable"
  [[ ! -s $scratch/writes ]] || fail 'Unreadable sign-in choices must not be written over'
done
policy "{\"secondFactors\":$both}" >"$scratch/instance.json"
policy "{\"secondFactors\":$both}" >"$scratch/customers.json"

# --- The portal operator: off ---------------------------------------------------------
declared=$(
  # shellcheck disable=SC1091
  source "$scratch/helpers.sh"
  policy_from_instance '{"allowUsernamePassword": false, "passwordlessType": "PASSWORDLESS_TYPE_NOT_ALLOWED",
    "hidePasswordReset": true, "defaultRedirectUri": "https://portal.devantler.tech/"}'
)
jq -e '.allowUsernamePassword == false and .hidePasswordReset == true and .allowRegister == false and .allowExternalIdp == true
  and .forceMfa == true and .forceMfaLocalOnly == true and .passwordlessType == "PASSWORDLESS_TYPE_NOT_ALLOWED"' <<<"$declared" >/dev/null ||
  fail 'The declared operator policy must allow GitHub only'

policy "$(jq -c '. + {allowUsernamePassword: true}' <<<"$declared")" >"$scratch/operators.json"
run off
[[ ! -s $scratch/writes ]] || fail 'Off must leave a policy this step did not declare alone'

policy "$(jq -c --argjson f "$both" '. + {secondFactors: $f, details: {sequence: "9"}}' <<<"$declared")" >"$scratch/operators.json"
run off
[[ $(cat "$scratch/writes") == 'operators DELETE /management/v1/policies/login ' && $(cat "$scratch/changes") == 1 ]] ||
  fail 'Off must reset the policy that on declared, and only that'

printf '{}\n' >"$scratch/operators-users.json"
run off
[[ ! -s $scratch/writes ]] || fail 'Without an operator account there is nothing to do'
refused on || fail 'On needs an operator account'
operator customers >"$scratch/operators-users.json"
refused off || fail 'An operator in the customers organization must stop the setup'
operator admins >"$scratch/operators-users.json"
refused off || fail "An operator in the administrator's organization must stop the setup"
operator operators USER_STATE_LOCKED >"$scratch/operators-users.json"
refused off || fail 'An operator account that is not active must stop the setup'
operator operators >"$scratch/operators-users.json"
refused maybe || fail 'An unknown switch value must stop the setup'
[[ ! -s $scratch/writes ]] || fail 'An unknown switch value must change nothing'

# --- The portal operator: on ----------------------------------------------------------
policy '{"isDefault":true}' >"$scratch/operators.json"
printf '{"result":[{"state":"AUTH_FACTOR_STATE_READY","u2f":{"id":"key-1","name":"laptop"}},{"state":"AUTH_FACTOR_STATE_NOT_READY","otp":{}}]}\n' >"$scratch/factors.json"
run on
[[ $(cat "$scratch/writes") == "policy operators shared-github IDP_OWNER_TYPE_SYSTEM $declared
RemoveU2F {\"userId\":\"operator-1\",\"u2fId\":\"key-1\"}
RemoveTOTP {\"userId\":\"operator-1\"}" ]] ||
  fail 'On must set the GitHub-only policy first and then remove exactly the operator second steps'
[[ $(cat "$scratch/changes") == 1 ]] || fail 'The removal must be reported once'

printf '{}\n' >"$scratch/factors.json"
run on
[[ $(cat "$scratch/writes") == "policy operators shared-github IDP_OWNER_TYPE_SYSTEM $declared" && $(cat "$scratch/changes") == 0 ]] ||
  fail 'On with nothing to remove must only keep the policy'

printf '{"result":[{"state":"AUTH_FACTOR_STATE_READY","u2f":{"id":"key-1"}}]}\n' >"$scratch/factors.json"
cp "$scratch/factors.json" "$scratch/factors-after.json"
refused on || fail 'A second step that is still there must stop the setup'
printf '{}\n' >"$scratch/factors-after.json"
printf '{"result":[{"state":"AUTH_FACTOR_STATE_READY","somethingNew":{}}]}\n' >"$scratch/factors.json"
refused on || fail 'An unknown kind of second step must stop the setup'
if grep -q Remove "$scratch/writes"; then fail 'An unknown kind of second step must not be removed'; fi
printf 'no answer\n' >"$scratch/factors.json"
refused on || fail 'An unreadable list of second steps must stop the setup'
printf '{}\n' >"$scratch/factors.json"
unset shared_customer_idp
refused on || fail 'On needs the shared GitHub provider'
[[ ! -s $scratch/writes ]] || fail 'Without the shared GitHub provider nothing may change'

# --- The portal operator: whose GitHub account it is -----------------------------------
# Each case is checked with a second step present, so a removal would show up in the writes.
printf '{"result":[{"state":"AUTH_FACTOR_STATE_READY","u2f":{"id":"key-1","name":"laptop"}}]}\n' >"$scratch/factors.json"
export shared_customer_idp=shared-github
policy "$(jq -c --argjson f "$both" '. + {secondFactors: $f}' <<<"$declared")" >"$scratch/operators.json"
for case in \
  'a second link|{"result":[{"idpId":"shared-github","userId":"1001"},{"idpId":"shared-github","userId":"2002"}]}' \
  'a link to another provider as well|{"result":[{"idpId":"shared-github","userId":"1001"},{"idpId":"other","userId":"1001"}]}' \
  'another GitHub user ID|{"result":[{"idpId":"shared-github","userId":"2002"}]}' \
  'another provider|{"result":[{"idpId":"other","userId":"1001"}]}' \
  'no link|{"result":[]}' \
  'no link list|{}' \
  'an unreadable link list|no answer'; do
  printf '%s\n' "${case#*|}" >"$scratch/links.json"
  refused on || fail "The setup must stop on ${case%%|*}"
  [[ ! -s $scratch/writes ]] || fail "Nothing may change on ${case%%|*}"
  grep -q 'ListIDPLinks {"userId":"operator-1"}' "$scratch/calls" || fail 'The links of the operator account must be read'
  if grep -q 'ListAuthenticationFactors' "$scratch/calls"; then fail "The second steps must not be touched on ${case%%|*}"; fi
  policy '{"isDefault":true}' >"$scratch/operators.json"
  [[ $(run off) == 'setup: portal operator GitHub link differs, GitHub-only sign-in off' ]] || fail "Off must log ${case%%|*} and go on"
  [[ ! -s $scratch/writes ]] || fail "Off must change nothing on ${case%%|*}"
  policy "$(jq -c --argjson f "$both" '. + {secondFactors: $f}' <<<"$declared")" >"$scratch/operators.json"
done
printf '{"result":[{"idpId":"shared-github","userId":"1001","userName":"someone"}]}\n' >"$scratch/links.json"
(
  unset admin_github_id
  printf '{"result":[{"idpId":"shared-github","userId":""}]}\n' >"$scratch/links.json"
  refused on || fail 'On needs the declared GitHub user ID'
  [[ ! -s $scratch/writes ]] || fail 'Without the declared GitHub user ID nothing may change'
)
printf '{"result":[{"idpId":"shared-github","userId":"1001","userName":"someone"}]}\n' >"$scratch/links.json"
run on
grep -q '^RemoveU2F ' "$scratch/writes" || fail 'With the one declared link the second step is removed'
run off
[[ $(cat "$scratch/writes") == 'operators DELETE /management/v1/policies/login ' ]] || fail 'Off must still reset the policy that on declared'
if grep -q 'ListAuthenticationFactors' "$scratch/calls"; then fail 'Off must not look at the operator second steps'; fi
policy '{"isDefault":true}' >"$scratch/operators.json"
[[ $(run off) == 'setup: portal operator GitHub link confirmed, GitHub-only sign-in off' ]] || fail 'Off must log that the operator link is the declared one'
[[ ! -s $scratch/writes ]] || fail 'Off must change nothing when it confirms the link'

echo 'PASS: both second steps stay on offer, and GitHub is the operator sign-in only for the one declared GitHub account'
