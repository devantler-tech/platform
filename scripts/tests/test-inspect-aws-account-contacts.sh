#!/usr/bin/env bash
set -euo pipefail

root=$(cd -- "$(dirname -- "$0")/../.." && pwd -P)
work=$(mktemp -d)
finished=0
cleanup() {
  local rc=$?
  rm -rf -- "$work"
  if [[ $finished != 1 && $rc == 0 ]]; then
    rc=1
  fi
  exit "$rc"
}
trap cleanup EXIT

cat >"$work/aws" <<'STUB'
#!/usr/bin/env bash
set -euo pipefail
operation="$1 $2"
shift 2
contact=
if [[ $operation == 'account get-alternate-contact' ]]; then
  [[ $1 == --alternate-contact-type ]] || exit 44
  contact=$2
  shift 2
fi
[[ $* == '--region us-east-1 --output json --no-cli-pager --cli-connect-timeout 8 --cli-read-timeout 12' ]] || exit 44
printf '%s\n' "${operation}${contact:+ $contact}" >> "$AWS_CONTACT_TEST_CALLS"
case "$operation" in
  'sts get-caller-identity')
    printf '{"Account":"939001610192","Arn":"arn:aws:sts::939001610192:assumed-role/%s/account-contact-inspect-123"}\n' \
      "${AWS_CONTACT_TEST_ROLE:-account-contact-inspection}"
    ;;
  'account get-alternate-contact')
    if [[ ${AWS_CONTACT_TEST_FAILURE:-} == "$contact" ]]; then
      printf '\nAn error occurred (%s) when calling the GetAlternateContact operation: private-control@fixture.invalid\n' \
        "${AWS_CONTACT_TEST_ERROR:-InternalServerException}" >&2
      exit 254
    fi
    # A warning beside a good answer changes nothing.
    printf 'private-control@fixture.invalid: warning\n' >&2
    case "$contact" in
      BILLING) email="${AWS_CONTACT_TEST_BILLING:-billing@devantler.tech}" ;;
      SECURITY) email="${AWS_CONTACT_TEST_SECURITY:-security@fixture.invalid}" ;;
      *) exit 44 ;;
    esac
    kind=${AWS_CONTACT_TEST_RETURNED_TYPE:-$contact}
    # AWS's own example names the type as Security, its list of values as SECURITY.
    [[ ${AWS_CONTACT_TEST_MIXED_CASE:-} != 1 ]] || kind=${kind:0:1}$(tr '[:upper:]' '[:lower:]' <<<"${kind:1}")
    jq -cn --arg email "$email" --arg kind "$kind" \
      '{AlternateContact:{AlternateContactType:$kind,EmailAddress:$email,Name:"Private fixture record"}}'
    ;;
  *) exit 44 ;;
esac
STUB
chmod +x "$work/aws"
export PATH="$work:$PATH"
export AWS_CONTACT_TEST_CALLS="$work/calls"
export GITHUB_ACTIONS=true GITHUB_EVENT_NAME=repository_dispatch GITHUB_REPOSITORY=devantler-tech/platform
export GITHUB_ACTOR=devantler GITHUB_ACTOR_ID=26203420 GITHUB_REPOSITORY_ID=494599576 GITHUB_REF_PROTECTED=true
export GITHUB_REF=refs/heads/main GITHUB_RUN_ATTEMPT=1 GITHUB_RUN_ID=123 RUNNER_ENVIRONMENT=github-hosted
export GITHUB_WORKFLOW_REF=devantler-tech/platform/.github/workflows/inspect-aws-account-contacts.yaml@refs/heads/main
export GITHUB_SHA=1234567890123456789012345678901234567890
export GITHUB_WORKFLOW_SHA="$GITHUB_SHA"
export GITHUB_EVENT_PATH="$work/dispatch.json"
printf '%s\n' '{"action":"inspect-aws-account-contacts","sender":{"id":26203420,"login":"devantler"},"repository":{"id":494599576,"default_branch":"main"}}' >"$GITHUB_EVENT_PATH"

check() {
  local expected_status=$1 expected_output=$2 expected_calls=$3 command=$4 actual_status=0 actual_output
  shift 4
  : >"$AWS_CONTACT_TEST_CALLS"
  actual_output=$(env "$@" bash "$root/scripts/inspect-aws-account-contacts.sh" "$command" 2>&1) || actual_status=$?
  if [[ $actual_status != "$expected_status" || $actual_output != "$expected_output" ||
    $(cat "$AWS_CONTACT_TEST_CALLS") != "$expected_calls" ]]; then
    printf '%s\n' 'AWS contact inspection returned unexpected evidence or made an unexpected call.' >&2
    exit 1
  fi
}

unverified='AWS_ACCOUNT_CONTACTS=UNVERIFIED reason'
sts_call='sts get-caller-identity'
billing_calls=$'sts get-caller-identity\naccount get-alternate-contact BILLING'
both_calls=$'sts get-caller-identity\naccount get-alternate-contact BILLING\naccount get-alternate-contact SECURITY'
check 0 '' '' --preflight
check 2 'AWS_ACCOUNT_CONTACTS=REFUSED' '' --verify GITHUB_RUN_ATTEMPT=2
check 2 'AWS_ACCOUNT_CONTACTS=REFUSED' '' --verify GITHUB_REF=refs/heads/not-main
check 2 'AWS_ACCOUNT_CONTACTS=REFUSED' '' --verify GITHUB_EVENT_NAME=pull_request
check 2 'AWS_ACCOUNT_CONTACTS=REFUSED' '' --verify GITHUB_WORKFLOW_REF=devantler-tech/platform/.github/workflows/other.yaml@refs/heads/main
check 2 'AWS_ACCOUNT_CONTACTS=REFUSED' '' --verify GITHUB_EVENT_NAME=workflow_dispatch
check 2 'AWS_ACCOUNT_CONTACTS=REFUSED' '' --verify GITHUB_ACTOR_ID=123
check 2 'AWS_ACCOUNT_CONTACTS=REFUSED' '' --verify GITHUB_REPOSITORY_ID=123
check 2 'AWS_ACCOUNT_CONTACTS=REFUSED' '' --verify GITHUB_REF_PROTECTED=false
for bad in '.action="wrong"' '.sender.id=123' '.repository.default_branch="other"' '.client_payload={"extra":"x"}' '.inputs={}'; do
  jq "$bad" "$GITHUB_EVENT_PATH" >"$work/wrong.json"
  check 2 'AWS_ACCOUNT_CONTACTS=REFUSED' '' --verify GITHUB_EVENT_PATH="$work/wrong.json"
done
check 2 "$unverified=IDENTITY" "$sts_call" --verify AWS_CONTACT_TEST_ROLE=wrong-role
check 2 "$unverified=UNREADABLE" "$billing_calls" --verify AWS_CONTACT_TEST_RETURNED_TYPE=OPERATIONS
check 2 "$unverified=UNREADABLE" "$billing_calls" --verify AWS_CONTACT_TEST_BILLING=malformed@@fixture.invalid
check 2 "$unverified=UNREADABLE" "$both_calls" --verify AWS_CONTACT_TEST_SECURITY=security@invalid..example
check 2 "$unverified=UNREADABLE" "$both_calls" --verify AWS_CONTACT_TEST_SECURITY=security@invalid-.example
check 2 "$unverified=FAILED" "$both_calls" --verify AWS_CONTACT_TEST_FAILURE=SECURITY
check 2 "$unverified=NOT_SET" "$billing_calls" --verify AWS_CONTACT_TEST_FAILURE=BILLING AWS_CONTACT_TEST_ERROR=ResourceNotFoundException
check 2 "$unverified=NOT_SET" "$both_calls" --verify AWS_CONTACT_TEST_FAILURE=SECURITY AWS_CONTACT_TEST_ERROR=ResourceNotFoundException
check 2 "$unverified=DENIED" "$both_calls" --verify AWS_CONTACT_TEST_FAILURE=SECURITY AWS_CONTACT_TEST_ERROR=AccessDeniedException
check 1 'AWS_ACCOUNT_CONTACTS=REVIEW_REQUIRED' "$both_calls" --verify AWS_CONTACT_TEST_BILLING=billing@devantler.tech.fixture.invalid
check 1 'AWS_ACCOUNT_CONTACTS=REVIEW_REQUIRED' "$both_calls" --verify AWS_CONTACT_TEST_SECURITY=security@recovery.devantler.tech
check 0 'AWS_ACCOUNT_CONTACTS=MATCH' "$both_calls" --verify AWS_CONTACT_TEST_BILLING=Billing@Devantler.Tech
check 0 'AWS_ACCOUNT_CONTACTS=MATCH' "$both_calls" --verify AWS_CONTACT_TEST_MIXED_CASE=1

# The trust policy must match this workflow and the original repository even
# if a different repository takes over the same name.
workflow="$root/.github/workflows/inspect-aws-account-contacts.yaml"
role="$root/k8s/bases/infrastructure/tenants/aws/role-account-contact-inspection.yaml"
workflow_name=$(yq -r '.name' "$workflow")
yq -o=json '.' "$workflow" |
  jq -e '
    (.on | keys) == ["pull_request", "repository_dispatch"] and
    .on.repository_dispatch.types == ["inspect-aws-account-contacts"] and
    .jobs.inspect.permissions == {"id-token":"write","contents":"read"} and
    .jobs.fixtures.permissions == {"contents":"read"}
  ' >/dev/null
yq -o=json '.spec.forProvider' "$role" |
  jq -e --arg workflow "$workflow_name" '
    (.assumeRolePolicy | fromjson | .Statement) as $trust |
    ($trust | length) == 1 and
    ($trust[0].Condition.StringEquals == {
      "token.actions.githubusercontent.com:aud": "sts.amazonaws.com",
      "token.actions.githubusercontent.com:sub": "repo:devantler-tech/platform:ref:refs/heads/main",
      "token.actions.githubusercontent.com:repository_id": "494599576",
      "token.actions.githubusercontent.com:workflow": $workflow
    }) and
    (.inlinePolicy | length) == 1 and
    (.inlinePolicy[0].policy | fromjson | .Statement |
      length == 1 and .[0].Action == "account:GetAlternateContact" and
      .[0].Condition == {
        "ForAllValues:StringEquals": {"account:AlternateContactTypes":["BILLING","SECURITY"]},
        "Null": {"account:AlternateContactTypes":"false"}
      })
  ' >/dev/null
finished=1
printf '%s\n' 'AWS contact inspection fixtures passed.'
