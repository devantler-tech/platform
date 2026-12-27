#!/usr/bin/env bash
# Only fixed verdicts and reasons reach the workflow logs. A reason never says which contact it is
# about, and what AWS answered is never printed.
set -euo pipefail

refuse() {
  printf '%s\n' 'AWS_ACCOUNT_CONTACTS=REFUSED' >&2
  exit 2
}

# IDENTITY: not signed in as the expected role. NOT_SET: AWS has no such contact. DENIED: the role may
# not read it. FAILED: another error. UNREADABLE: an answer that this script does not understand.
unverified() {
  printf 'AWS_ACCOUNT_CONTACTS=UNVERIFIED reason=%s\n' "$1" >&2
  exit 2
}

[[ $# == 1 && ($1 == --preflight || $1 == --verify) ]] || refuse
[[ ${GITHUB_ACTIONS:-} == true &&
  ${GITHUB_EVENT_NAME:-} == repository_dispatch &&
  ${GITHUB_ACTOR:-} == devantler && ${GITHUB_ACTOR_ID:-} == 26203420 &&
  ${GITHUB_REPOSITORY:-} == devantler-tech/platform &&
  ${GITHUB_REPOSITORY_ID:-} == 494599576 && ${GITHUB_REF_PROTECTED:-} == true &&
  ${GITHUB_REF:-} == refs/heads/main &&
  ${GITHUB_WORKFLOW_REF:-} == devantler-tech/platform/.github/workflows/inspect-aws-account-contacts.yaml@refs/heads/main &&
  ${GITHUB_SHA:-} =~ ^[0-9a-f]{40}$ && ${GITHUB_SHA} == "${GITHUB_WORKFLOW_SHA:-}" &&
  ${GITHUB_RUN_ID:-} =~ ^[1-9][0-9]*$ &&
  ${GITHUB_RUN_ATTEMPT:-} == 1 &&
  ${RUNNER_ENVIRONMENT:-} == github-hosted &&
  -r ${GITHUB_EVENT_PATH:-} ]] || refuse
jq -se 'length == 1 and (.[0] |
    .action == "inspect-aws-account-contacts" and
    .repository.id == 494599576 and .repository.default_branch == "main" and
    .sender.id == 26203420 and .sender.login == "devantler" and
    (has("inputs") | not) and (.client_payload == null or .client_payload == {}))' \
  "$GITHUB_EVENT_PATH" >/dev/null 2>&1 || refuse
[[ $1 == --verify ]] || exit 0

readonly account_id=939001610192
readonly -a aws_options=(--region us-east-1 --output json --no-cli-pager --cli-connect-timeout 8 --cli-read-timeout 12)

aws sts get-caller-identity "${aws_options[@]}" 2>/dev/null |
  jq -se --arg account "$account_id" --arg session "account-contact-inspect-$GITHUB_RUN_ID" '
    length == 1 and (.[0] | .Account == $account and
    .Arn == ("arn:aws:sts::" + $account + ":assumed-role/account-contact-inspection/" + $session))
  ' >/dev/null 2>&1 || unverified IDENTITY

errors=$(mktemp)
trap 'rm -f -- "$errors"' EXIT

# Sets contact to business, subdomain or outside.
classify_contact() {
  local kind=$1 answer
  if ! answer=$(aws account get-alternate-contact --alternate-contact-type "$kind" "${aws_options[@]}" 2>"$errors"); then
    case $(<"$errors") in
      *'(ResourceNotFoundException)'*) unverified NOT_SET ;;
      *'(AccessDeniedException)'*) unverified DENIED ;;
      *) unverified FAILED ;;
    esac
  fi
  contact=$(
    printf '%s' "$answer" | jq -rse --arg kind "$kind" '
      select(length == 1) | .[0].AlternateContact |
      select((.AlternateContactType | ascii_upcase) == $kind) | .EmailAddress |
      select(type == "string" and length <= 254) |
      capture("^[^@\\s]+@(?<domain>[a-zA-Z0-9][a-zA-Z0-9.-]*\\.[a-zA-Z]{2,})$").domain |
      ascii_downcase |
      select(split(".") | all(.[]; test("^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$"))) |
      if . == "devantler.tech" then "business"
      elif endswith(".devantler.tech") then "subdomain"
      else "outside"
      end
    ' 2>/dev/null
  ) || unverified UNREADABLE
}

classify_contact BILLING
billing=$contact
classify_contact SECURITY
security=$contact
if [[ $billing == business && $security == outside ]]; then
  printf '%s\n' 'AWS_ACCOUNT_CONTACTS=MATCH'
else
  printf '%s\n' 'AWS_ACCOUNT_CONTACTS=REVIEW_REQUIRED'
  exit 1
fi
