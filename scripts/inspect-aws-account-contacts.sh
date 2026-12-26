#!/usr/bin/env bash
# Only fixed verdicts reach the workflow logs.
set -euo pipefail

refuse() {
  printf '%s\n' 'AWS_ACCOUNT_CONTACTS=REFUSED' >&2
  exit 2
}

unverified() {
  printf '%s\n' 'AWS_ACCOUNT_CONTACTS=UNVERIFIED' >&2
  exit 2
}

[[ $# == 1 && ( $1 == --preflight || $1 == --verify ) ]] || refuse
[[ ${GITHUB_ACTIONS:-} == true &&
  ${GITHUB_EVENT_NAME:-} == workflow_dispatch &&
  ${GITHUB_REPOSITORY:-} == devantler-tech/platform &&
  ${GITHUB_REF:-} == refs/heads/main &&
  ${GITHUB_WORKFLOW_REF:-} == devantler-tech/platform/.github/workflows/inspect-aws-account-contacts.yaml@refs/heads/main &&
  ${GITHUB_SHA:-} =~ ^[0-9a-f]{40}$ && ${GITHUB_SHA} == "${GITHUB_WORKFLOW_SHA:-}" &&
  ${GITHUB_RUN_ID:-} =~ ^[1-9][0-9]*$ &&
  ${GITHUB_RUN_ATTEMPT:-} == 1 &&
  ${RUNNER_ENVIRONMENT:-} == github-hosted &&
  ${AWS_CONTACT_CONFIRM:-} == inspect-aws-account-contacts &&
  -r ${GITHUB_EVENT_PATH:-} ]] || refuse
jq -se 'length == 1 and (.[0].inputs | type == "object" and keys == ["confirm"] and .confirm == "inspect-aws-account-contacts")' \
  "$GITHUB_EVENT_PATH" >/dev/null 2>&1 || refuse
[[ $1 == --verify ]] || exit 0

readonly account_id=939001610192
readonly -a aws_options=(--region us-east-1 --output json --no-cli-pager --cli-connect-timeout 8 --cli-read-timeout 12)

aws sts get-caller-identity "${aws_options[@]}" 2>/dev/null |
  jq -se --arg account "$account_id" --arg session "account-contact-inspect-$GITHUB_RUN_ID" '
    length == 1 and (.[0] | .Account == $account and
    .Arn == ("arn:aws:sts::" + $account + ":assumed-role/account-contact-inspection/" + $session))
  ' >/dev/null 2>&1 || unverified

classify_contact() {
  local kind=$1
  aws account get-alternate-contact --alternate-contact-type "$kind" "${aws_options[@]}" 2>/dev/null |
    jq -rse --arg kind "$kind" '
      select(length == 1) | .[0].AlternateContact |
      select(.AlternateContactType == $kind) | .EmailAddress |
      select(type == "string" and length <= 254) |
      capture("^[^@\\s]+@(?<domain>[a-zA-Z0-9][a-zA-Z0-9.-]*\\.[a-zA-Z]{2,})$").domain |
      ascii_downcase |
      select(split(".") | all(.[]; test("^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$"))) |
      if . == "devantler.tech" then "business"
      elif endswith(".devantler.tech") then "subdomain"
      else "outside"
      end
    ' 2>/dev/null
}

billing=$(classify_contact BILLING) || unverified
security=$(classify_contact SECURITY) || unverified
if [[ $billing == business && $security == outside ]]; then
  printf '%s\n' 'AWS_ACCOUNT_CONTACTS=MATCH'
else
  printf '%s\n' 'AWS_ACCOUNT_CONTACTS=REVIEW_REQUIRED'
  exit 1
fi
