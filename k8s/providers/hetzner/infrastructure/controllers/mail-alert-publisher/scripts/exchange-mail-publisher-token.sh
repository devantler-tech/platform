#!/bin/sh
set +x
set -eu
umask 077

: "$PUBLISHER_WORK" "$BROKER_IDENTITY_FILE"

stage=identity
failed() {
  printf 'MAIL_ALERT_EXCHANGE=UNVERIFIED stage=%s\n' "$stage" >&2
  exit 2
}
work=$(mktemp -d "$PUBLISHER_WORK/exchange.XXXXXXXX") || failed
trap 'rm -r -- "$work"' EXIT
trap 'exit 2' HUP INT TERM

assertion=$(head -c 8193 "$BROKER_IDENTITY_FILE" 2>"$work/error") || failed
case "$assertion" in '' | *[!A-Za-z0-9._-]*) failed ;; esac
[ "${#assertion}" -le 8192 ] || failed
printf 'oauth2-bearer = "%s"\n' "$assertion" >"$work/curl"
unset assertion

stage=exchange
code=$(curl --disable --silent --show-error --noproxy '*' --proto '=https' \
  --connect-timeout 5 --max-time 20 --max-filesize 8192 \
  --get --data-urlencode scope=devantler-tech --data-urlencode identity=platform-alert-publisher \
  --config "$work/curl" --output "$work/response" --write-out '%{http_code}' \
  https://sts.platform.devantler.tech/sts/exchange 2>"$work/error") || failed
[ "$code" = 200 ] || failed

stage=credential
jq -ers '
  if length == 1
  then .[0].token | select(type=="string" and length<=1024 and test("\\Aghs_[A-Za-z0-9._-]{20,}\\z"))
  else empty end
' "$work/response" >"$work/token" 2>"$work/error" || failed
mv -f "$work/token" "$PUBLISHER_WORK/token" || failed
printf '%s\n' 'MAIL_ALERT_EXCHANGE=PASS'
