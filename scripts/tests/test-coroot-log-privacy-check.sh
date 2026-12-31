#!/usr/bin/env bash
# Check the suspended workload and the real aggregate view with fictional log lines.
set -euo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
controller="${root}/k8s/bases/infrastructure/controllers/coroot"
cron_job="${controller}/cron-job-log-privacy-check.yaml"
view="${controller}/log-privacy-view.sql"
image='ghcr.io/coroot/clickhouse@sha256:7a7bced745cb7975ce8b249da1e08192faf8adbcc24aae45060ccc6d7c9187a3'
static=false

fail() {
  printf 'FAIL: Coroot log privacy check: %s\n' "$1" >&2
  exit 1
}

if [[ $# == 1 && "$1" == --static ]]; then
  static=true
elif [[ $# == 2 && "$1" == --clickhouse-image ]]; then
  image="$2"
elif [[ $# != 0 ]]; then
  fail 'usage: test-coroot-log-privacy-check.sh [--static | --clickhouse-image IMAGE]'
fi

for tool in jq yq; do
  command -v "${tool}" >/dev/null || fail "${tool} is required"
done
[[ -s "${cron_job}" && -s "${view}" ]] || fail 'the CronJob and its view SQL must both exist'

job="$(yq -o=json -I=0 '.' "${cron_job}")" || fail 'the CronJob could not be read'
jq -e '
  .apiVersion == "batch/v1" and .kind == "CronJob"
  and .metadata.name == "coroot-log-privacy-check"
  and .metadata.namespace == "observability"
  and .spec.schedule == "17 */6 * * *"
  and .spec.timeZone == "Etc/UTC"
  and .spec.suspend == true
' <<<"${job}" >/dev/null || fail 'the check must be a suspended six-hour UTC CronJob in observability'

jq -e '
  .spec.jobTemplate.spec.template.spec as $pod
  | any($pod.containers[]?.volumeMounts[]?;
      .mountPath == "/etc/log-privacy-auth" and .readOnly == true
      and (.name as $name | any($pod.volumes[]?;
        .name == $name and (has("secret") or any(.projected.sources[]?; has("secret"))))))
' <<<"${job}" >/dev/null || fail 'the CronJob needs a read-only credential Secret at /etc/log-privacy-auth'

printf 'PASS: suspended Coroot log privacy CronJob and credential mount\n'

# Execute the workload's actual script with only the fake HTTP client and jq on PATH.
runner="$(jq -er '
  [.spec.jobTemplate.spec.template.spec.containers[] | select(.name == "check")]
  | select(length == 1) | .[0].command
  | select(length == 3 and .[0] == "/bin/sh" and .[1] == "-c")
  | .[2] | select(type == "string" and length > 0)
' <<<"${job}")" || fail 'the CronJob does not have one inline check command'

fixture="$(mktemp -d "${TMPDIR:-/tmp}/coroot-log-privacy-check.XXXXXX")"
trap 'rm -f -- "${fixture}"/{curl,jq,request}; rmdir -- "${fixture}"' EXIT
ln -s "$(command -v jq)" "${fixture}/jq"
cat >"${fixture}/curl" <<'STUB'
#!/bin/sh
set -eu
printf '%s\n' "$@" >"$FIXTURE_REQUEST"
printf '%s' "$FIXTURE_RESPONSE"
exit "$FIXTURE_EXIT"
STUB
chmod 700 "${fixture}/curl"

check_runner() {
  local name="$1" response="$2" curl_exit="$3" expected_exit="$4" expected_output="$5"
  local output status=0
  output="$(env -i "PATH=${fixture}" "FIXTURE_REQUEST=${fixture}/request" \
    "FIXTURE_RESPONSE=${response}" "FIXTURE_EXIT=${curl_exit}" /bin/sh -c "${runner}" 2>&1)" || status=$?
  [[ "${status}" == "${expected_exit}" && "${output}" == "${expected_output}" ]] ||
    fail "the CronJob returned unexpected status or output for ${name}"
}

check_runner 'valid counts' '{"rows":1,"data":[{"application":"mail-app","observed":"2","matches":"1"}]}' 0 0 \
  '[{"application":"mail-app","observed":2,"matches":1}]'
for argument in '/etc/log-privacy-auth/netrc' 'SELECT application, observed, matches FROM log_privacy_counts FORMAT JSON'; do
  grep -Fxq -- "${argument}" "${fixture}/request" || fail 'the CronJob did not request only the aggregate through its credential file'
done
unknown='UNKNOWN: ClickHouse returned no usable log privacy counts.'
raw='sample.person@privacy.example 310299-1234'
check_runner 'an empty result' '{"rows":0,"data":[]}' 0 1 "${unknown}"
check_runner 'non-JSON text' "${raw}" 0 1 "${unknown}"
check_runner 'an unexpected body column' \
  '{"rows":1,"data":[{"application":"mail-app","observed":"2","matches":"1","Body":"sample.person@privacy.example"}]}' 0 1 "${unknown}"
check_runner 'an HTTP failure with raw text' "${raw}" 22 1 'UNKNOWN: could not read log privacy counts from ClickHouse.'
printf 'PASS: Coroot log privacy runner outputs counts or a generic unknown result\n'

if "${static}"; then
  exit 0
fi

[[ "${image}" =~ ^[[:alnum:]][[:alnum:]./:_-]*@sha256:[0-9a-f]{64}$ ]] ||
  fail 'the ClickHouse fixture needs a digest-pinned image'
command -v docker >/dev/null || fail 'Docker is required to exercise the ClickHouse view'

# shellcheck source=/dev/null
source "${root}/scripts/tests/lib/pinned-download.shlib"
docker_download pull --quiet "${image}" >/dev/null || fail "${image} was not downloaded"

fixture_queries() {
  cat <<'SQL'
CREATE DATABASE privacy_fixture ENGINE = Memory;
USE privacy_fixture;
CREATE TABLE otel_logs (ServiceName String, Timestamp DateTime64(3, 'UTC'), Body String) ENGINE = Memory;
SQL
  cat "${view}" || return
  cat <<'SQL'

SELECT count() FROM log_privacy_counts FORMAT TSV;
INSERT INTO otel_logs
WITH toStartOfInterval(now(), INTERVAL 6 HOUR, 'UTC') AS window_end
SELECT line.1, window_end + toIntervalSecond(line.2), line.3
FROM (
    SELECT arrayJoin([
        ('mail-app', -3600, 'reply to sample.person@privacy.example'),
        ('mail-app', -3600, 'delivered a message'),
        ('mail-app', -25200, 'outside the window: sample.person@privacy.example'),
        ('id-app', -3600, 'fictional identifier 310299-1234'),
        ('both-app', -3600, 'sample.person@privacy.example and 310299-1234'),
        ('clean-app', -3600, 'ready'),
        ('stale-app', -25200, 'sample.person@privacy.example'),
        ('current-app', 1, 'sample.person@privacy.example'),
        ('markup<app>', -3600, 'ready')
    ]) AS line
);
SELECT * FROM log_privacy_counts ORDER BY application FORMAT TSVWithNamesAndTypes;
SQL
}

# Selecting every column checks the whole view contract, including that it
# returns no log bodies. Keep engine diagnostics and unexpected rows out of stdout.
queries="$(fixture_queries)" || fail 'the fixture SQL could not be assembled'
actual="$(docker run --pull=never --rm --network none --read-only --workdir /tmp \
  --tmpfs /tmp:rw,nosuid,nodev,mode=1777 --user 65532:65532 \
  --cap-drop ALL --security-opt no-new-privileges --entrypoint clickhouse "${image}" \
  local --multiquery --path /tmp/privacy-fixture --query "${queries}" 2>/dev/null)" ||
  fail 'ClickHouse could not execute the privacy view fixture'

expected=$'0\napplication\tobserved\tmatches\nString\tUInt64\tUInt64\nboth-app\t1\t1\nclean-app\t1\t0\nid-app\t1\t1\nmail-app\t2\t1\nunknown\t1\t0'
[[ "${actual}" == "${expected}" ]] || fail 'the view did not return the exact labels and counts for the fixture'
printf 'PASS: ClickHouse returned only the expected application labels and counts\n'
