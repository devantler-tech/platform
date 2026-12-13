#!/bin/bash
set +x
set -euo pipefail
umask 077

operation=WEBSITE_SMTP_SEED
case "${1:-}" in
  --verify-simulator)
    operation=WEBSITE_SMTP_VERIFY
    shift
    ;;
  --verify-simulator-policy)
    operation=WEBSITE_SMTP_POLICY
    shift
    ;;
esac

stage=authentication
fail() {
  printf '%s=UNVERIFIED stage=%s\n' "$operation" "$stage" >&2
  exit 2
}

[[ $# == 3 && "$1" =~ ^http://127\.0\.0\.1:[0-9]{1,5}$ && -f "$2" && ! -L "$2" && -d "$3" ]] || fail
readonly origin=$1 jwt_file=$2
readonly record_path=secret/data/apps/business-site/smtp
work=$(mktemp -d "$3/website-smtp-seed.XXXXXXXX") || fail
: >"$work/headers"
cleanup() {
  if [[ -s "$work/headers" ]]; then
    curl --disable --silent --noproxy '*' --connect-timeout 2 --max-time 4 \
      --header "@$work/headers" --request POST "$origin/v1/auth/token/revoke-self" >/dev/null 2>&1 || true
  fi
  rm -r -- "$work"
}
trap cleanup EXIT
trap 'exit 2' HUP INT TERM

request() {
  local method=$1 path=$2
  shift 2
  status=$(curl --disable --silent --show-error --noproxy '*' \
    --connect-timeout 5 --max-time 20 --max-filesize 1048576 \
    --header "@$work/headers" --header 'Content-Type: application/json' --request "$method" \
    --output "$work/response.json" --write-out '%{http_code}' "$@" "$origin/v1/$path" \
    2>"$work/request-error") || fail
}

[[ $(wc -c <"$jwt_file") -le 16384 ]] || fail
jq -cn --rawfile jwt "$jwt_file" \
  '{role:"business-site-smtp-seed",jwt:($jwt | sub("\n$"; ""))}' >"$work/login.json" 2>"$work/json-error" || fail
request POST auth/kubernetes/login --data-binary "@$work/login.json"
[[ "$status" == 200 ]] || fail
token=$(jq -er '.auth.client_token | select(test("^[A-Za-z0-9._-]+$"))' "$work/response.json" 2>"$work/json-error") || fail
printf 'X-Vault-Token: %s\n' "$token" >"$work/headers"
unset token

complete_record() {
  jq -e 'def credential: type == "string" and length > 0;
    .data.data | (.username | credential) and (.password | credential)' \
    "$work/response.json" >/dev/null 2>"$work/json-error"
}

stage=existing-record
request GET "$record_path"
if [[ "$operation" != WEBSITE_SMTP_SEED ]]; then
  [[ "$status" == 200 ]] || fail
  complete_record || fail
  stage=simulator
  jq -er '
    def credential: type == "string" and length > 0 and length <= 256
      and (explode | all(. > 32 and . < 127)) and test("^[A-Za-z0-9._+/=-]+$");
    .data.data | select((.username | credential) and (.password | credential))
    | "user = " + ((.username + ":" + .password) | @json)
  ' "$work/response.json" >"$work/smtp-config" 2>"$work/json-error" || fail

  readonly sender=no-reply@devantler.tech recipient=success@simulator.amazonses.com
  smtp_submit() {
    local envelope=$1 header=$2
    shift 2
    printf '%s\r\n' "From: $header" "To: $recipient" \
      'Subject: Devantler Tech SMTP verification' 'MIME-Version: 1.0' \
      'Content-Type: text/plain; charset=UTF-8' '' \
      'Synthetic sender verification for the Amazon SES mailbox simulator.' >"$work/smtp-message" || return 2
    curl --disable --silent --show-error --noproxy '*' \
      --proto '=smtp' --ssl-reqd --connect-timeout 5 --max-time 25 \
      --url smtp://email-smtp.eu-central-1.amazonaws.com:587 \
      --mail-from "$envelope" --mail-rcpt "$recipient" \
      --upload-file "$work/smtp-message" "$@" 2>"$work/smtp-error"
  }
  if [[ "$operation" == WEBSITE_SMTP_VERIFY ]]; then
    smtp_submit "$sender" "$sender" --config "$work/smtp-config" >/dev/null || fail
    printf '%s\n' 'WEBSITE_SMTP_VERIFY=PASS state=SIMULATOR_ACCEPTED'
    exit 0
  fi

  # A nonzero curl exit alone could be a transport or credential failure.
  smtp_refuses() {
    local expected=$1 reply status=0
    shift
    reply=$(smtp_submit "$@" --write-out '%{response_code}') || status=$?
    if ((status != 0)) && [[ "$reply" == "$expected" ]]; then
      return 0
    fi
    [[ "$reply" =~ ^[0-9]{3}$ ]] || reply=unavailable
    printf 'WEBSITE_SMTP_POLICY=UNVERIFIED stage=%s smtp=%s curl_exit=%s\n' "$stage" "$reply" "$status" >&2
    exit 2
  }
  readonly alternate=smtp-policy-probe@devantler.tech
  stage=authorized-sender
  reply=$(smtp_submit "$sender" "$sender" --config "$work/smtp-config" --write-out '%{response_code}') || fail
  [[ "$reply" == 250 ]] || fail
  stage=anonymous
  smtp_refuses 530 "$sender" "$sender"
  stage=envelope
  smtp_refuses 554 "$alternate" "$sender" --config "$work/smtp-config"
  stage=header
  smtp_refuses 554 "$sender" "$alternate" --config "$work/smtp-config"
  printf '%s\n' 'WEBSITE_SMTP_POLICY=PASS anonymous=REFUSED envelope=REFUSED header=REFUSED'
  exit 0
fi

case "$status" in
  200)
    complete_record || fail
    printf '%s\n' 'WEBSITE_SMTP_SEED=PASS state=RETAINED'
    exit 0
    ;;
  404) ;;
  *) fail ;;
esac

stage=source
kubectl --context=admin@prod -n aws get secret business-site-smtp-credentials -o json \
  >"$work/source.json" 2>"$work/kube-error" || fail
jq -ce 'def credential: @base64d | select(test("^[A-Za-z0-9._+/=-]+$"));
  .data | {username:(.username | credential),
    password:(."attribute.ses_smtp_password_v4" | credential)}' \
  "$work/source.json" >"$work/pair.json" 2>"$work/json-error" || fail
jq -c '{options:{cas:0},data:.}' "$work/pair.json" >"$work/seed.json" 2>"$work/json-error" || fail

stage=seed
request POST "$record_path" --data-binary "@$work/seed.json"
case "$status" in
  200 | 204) state=CREATED ;;
  400 | 403) state=RETAINED ;;
  *) fail ;;
esac

stage=readback
request GET "$record_path"
[[ "$status" == 200 ]] || fail
complete_record || fail
if [[ "$state" == CREATED ]]; then
  jq -e --slurpfile pair "$work/pair.json" \
    '.data.metadata.version == 1 and .data.data == $pair[0]' \
    "$work/response.json" >/dev/null 2>"$work/json-error" || fail
fi
printf 'WEBSITE_SMTP_SEED=PASS state=%s\n' "$state"
