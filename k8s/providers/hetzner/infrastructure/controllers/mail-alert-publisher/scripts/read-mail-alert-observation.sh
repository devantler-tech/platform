#!/bin/sh
set +x
set -eu
umask 077

: "$OBSERVATION_WORK" "$MAIL_API_IDENTITY" "$MAIL_OBSERVATION_RULES"
work=$(mktemp -d "$OBSERVATION_WORK/read.XXXXXXXX")
trap 'rm -r -- "$work"' EXIT
trap 'exit 2' HUP INT TERM

token=$(head -c 8193 "$MAIL_API_IDENTITY/token" 2>/dev/null)
case "$token" in '' | *[!A-Za-z0-9._-]*) exit 2 ;; esac
[ "${#token}" -le 8192 ] || exit 2
printf 'oauth2-bearer = "%s"\n' "$token" >"$work/curl"
unset token

read_api() {
  path=$1
  target=$2
  status=$(curl --disable --silent --show-error --noproxy '*' --proto '=https' \
    --connect-timeout 5 --max-time 12 --max-filesize 1048576 \
    --cacert "$MAIL_API_IDENTITY/ca.crt" --config "$work/curl" \
    --output "$target" --write-out '%{http_code}' \
    "https://kubernetes.default.svc/apis/batch/v1/namespaces/private-mail/$path" 2>"$work/error") || status=000
  case "$status" in
    200 | 404) printf '%s\n' "$status" ;;
    *)
      printf 'null\n' >"$target"
      printf '0\n'
      ;;
  esac
}

cron_status=$(read_api cronjobs/private-mail-drift-check "$work/cron")
jobs_status=0
printf 'null\n' >"$work/jobs"
if [ "$cron_status" = 200 ]; then
  jobs_status=$(read_api jobs "$work/jobs")
fi

observed_at=$(date -u +%Y-%m-%dT%H:%M:%SZ)
if ! jq -cn --argjson cron_status "$cron_status" --argjson jobs_status "$jobs_status" \
  --slurpfile cron "$work/cron" --slurpfile jobs "$work/jobs" \
  'def one: if length == 1 then .[0] else null end;
      {cronHTTP:$cron_status,jobsHTTP:$jobs_status,cron:($cron|one),jobs:($jobs|one)}' \
  >"$work/envelope" 2>"$work/error"; then
  printf '{}\n' >"$work/envelope"
fi
jq -ce --arg observed_at "$observed_at" -f "$MAIL_OBSERVATION_RULES" "$work/envelope" >"$work/observation" 2>"$work/error"
mv -f "$work/observation" "$OBSERVATION_WORK/observation.json"
jq -er '"MAIL_ALERT_OBSERVATION=" + .state' "$OBSERVATION_WORK/observation.json"
