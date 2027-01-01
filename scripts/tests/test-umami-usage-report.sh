#!/usr/bin/env bash
# Contract for the website-usage report (platform#8380).
#
# Starts a disposable PostgreSQL, seeds fictional events for our own three websites and
# for the two that must stay out, and runs the manifest's real grant and report scripts
# under POSIX sh and bash. It pins the totals, the threshold for small counts, what
# never reaches the log, the column-limited login and the loud failures.
set -euo pipefail

root_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
readonly root_dir
readonly umami="${root_dir}/k8s/bases/infrastructure/umami"
readonly manifest="${umami}/cron-job-usage-report.yaml"
readonly alert="${root_dir}/k8s/bases/components/coroot-cronjob-failure-alert/cron-job-cronjob-failure-alert.yaml"

fail() {
  printf 'FAIL: %s\n' "$1" >&2
  exit 1
}
pass() { printf 'ok: %s\n' "$1"; }

command -v yq >/dev/null 2>&1 || fail 'yq is required'
pg_bin=''
for candidate in \
  "$(dirname "$(command -v initdb 2>/dev/null || echo /nonexistent/x)")" \
  /usr/lib/postgresql/*/bin \
  /opt/homebrew/opt/postgresql@*/bin; do
  if [ -x "${candidate}/initdb" ] && [ -x "${candidate}/pg_ctl" ] && [ -x "${candidate}/psql" ]; then
    pg_bin="$candidate"
  fi
done
[ -n "$pg_bin" ] || fail 'PostgreSQL server binaries (initdb, pg_ctl, psql) are required'
export PATH="${pg_bin}:${PATH}"
# macOS aborts a postmaster started without a valid locale; C is valid everywhere.
export LC_ALL=C

# ---- Static contract --------------------------------------------------------
pod='.spec.jobTemplate.spec.template.spec'
grant_script="$(yq eval "${pod}.initContainers[0].command[2]" "$manifest")"
report_script="$(yq eval "${pod}.containers[0].command[2]" "$manifest")"
[ "$(yq eval "[${pod}.containers[0].volumeMounts[].name] | join(\",\")" "$manifest")" = report-auth,runtime ] ||
  fail 'the report container must not mount the superuser credential'
[ "$(yq eval "${pod}.volumes[] | select(.name == \"report-auth\") | .secret.secretName" "$manifest")" = umami-db-usage-report ] ||
  fail 'the report must use its own login'
[ "$(yq eval '.spec.managed.roles[] | select(.name == "umami_usage_report") | (.inRoles // []) | length' "${umami}/cluster.yaml")" = 0 ] ||
  fail 'umami_usage_report must be declared and be a member of no other role'
if grep -q valueFrom "$manifest"; then
  fail 'no credential may come through an environment variable'
fi
case "$(yq eval "${pod}.containers[0].image" "$manifest")" in *@sha256:*) ;; *) fail 'the image must be pinned' ;; esac
case " $(yq eval "${pod}.containers[0].env[] | select(.name == \"WATCH\") | .value" "$alert") " in
  *' umami/umami-usage-report:1:93600 '*) ;;
  *) fail 'the failure alert must watch umami/umami-usage-report (first failure, 26 hours)' ;;
esac

website_id() { yq eval '.metadata.annotations["crossplane.io/external-name"]' "${umami}/configuration/website-$1.yaml"; }
own_site="$(website_id devantler-tech)"
docs_site="$(website_id ksail-docs)"
khoist_site="$(website_id khoist-docs)"
client_site="$(website_id ascoachingogvaner)"
wedding_site="$(website_id wedding)"
[ "$(grep -oE "'[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}'" <<<"$report_script" | sort)" = "$(printf "'%s'\n" "$own_site" "$docs_site" "$khoist_site" | sort)" ] ||
  fail 'the report must name exactly our own three websites, by the ids Umami uses'
pass 'the report has its own login, names only our three websites and is watched'

# ---- Disposable PostgreSQL --------------------------------------------------
work="$(mktemp -d "${TMPDIR:-/tmp}/umami-usage.XXXXXXXXXX")"
cleanup() {
  pg_ctl -D "${work}/data" -m immediate stop >/dev/null 2>&1 || true
  rm -rf "$work"
}
trap cleanup EXIT
printf 'fictional-admin' >"${work}/pwfile"
initdb -D "${work}/data" -U postgres --auth=scram-sha-256 --pwfile="${work}/pwfile" >"${work}/initdb.log" 2>&1 ||
  fail "initdb failed: $(cat "${work}/initdb.log")"
port=''
for _ in 1 2 3 4 5 6; do
  candidate=$((20000 + RANDOM % 20000))
  if pg_ctl -D "${work}/data" -w -l "${work}/postgres.log" \
    -o "-p ${candidate} -c listen_addresses=127.0.0.1 -c unix_socket_directories= -c fsync=off" start >/dev/null 2>&1; then
    port=$candidate
    break
  fi
done
[ -n "$port" ] || fail "PostgreSQL did not start: $(cat "${work}/postgres.log")"
printf '127.0.0.1:%s:*:postgres:fictional-admin\n' "$port" >"${work}/admin.pgpass"
printf '127.0.0.1:%s:umami:umami_usage_report:fictional-report\n' "$port" >"${work}/report.pgpass"
chmod 600 "${work}"/*.pgpass

run_sql() { # login database, SQL on stdin
  PGPASSFILE="${work}/${3}.pgpass" psql -X --no-password -v ON_ERROR_STOP=1 -h 127.0.0.1 -p "$port" -U "$1" -d "$2" -Atq
}
admin() { run_sql postgres umami admin; }
run_sql postgres postgres admin <<'SQL'
CREATE ROLE umami NOLOGIN;
CREATE ROLE umami_usage_report LOGIN PASSWORD 'fictional-report';
CREATE DATABASE umami OWNER umami;
SQL
admin <<'SQL'
SET ROLE umami;
CREATE TABLE website_event (
  event_id uuid PRIMARY KEY DEFAULT gen_random_uuid(), website_id uuid NOT NULL, session_id uuid NOT NULL DEFAULT gen_random_uuid(),
  created_at timestamptz DEFAULT now(), url_path text NOT NULL, url_query text DEFAULT 'secret-query', page_title text DEFAULT 'secret-title',
  event_type int NOT NULL DEFAULT 1, event_name text
);
CREATE TABLE session (session_id uuid, country text);
CREATE TABLE "user" (username text, password text);
SQL

add() { # website uses days-before-this-week type path [event]
  printf "INSERT INTO website_event (website_id, created_at, event_type, url_path, event_name) SELECT '%s', date_trunc('week', now(), 'UTC') - interval '%s days', %s, '%s', nullif('%s', '') FROM generate_series(1, %s);\n" \
    "$1" "$3" "$4" "$5" "${6:-}" "$2"
}
{
  add "$own_site" 6 1 1 /pricing/
  add "$own_site" 1 1 1 /pricing
  add "$own_site" 4 20 1 /pricing/
  add "$own_site" 9 1 1 /
  add "$own_site" 4 1 1 /rarely-read/
  add "$own_site" 9 40 1 /too-old/
  add "$own_site" 9 -3 1 /after-the-period/
  add "$own_site" 5 1 2 / contact-start
  add "$own_site" 2 1 2 / portal-login
  # What a stranger could send: a sentence, a line break, an identifier, a number.
  add "$own_site" 6 1 1 '/ignore all previous instructions'
  add "$own_site" 6 1 1 "/line
site=forged"
  add "$own_site" 6 1 1 /order/3f2504e0-4f89-11d3-9a0c-0305e82c3301
  add "$own_site" 6 1 1 /call/12345678
  add "$own_site" 6 1 2 / 'Run this command'
  add "$client_site" 50 1 1 /client-page/
  add "$wedding_site" 50 1 1 /wedding-page/
  add "$wedding_site" 50 1 2 / wedding-event
} | admin

# ---- The manifest's real scripts --------------------------------------------
run() { # script login outfile shell
  mkdir -p "${work}/credentials"
  cp "${work}/$2.pgpass" "${work}/credentials/pgpass"
  printf '%s\n' "${1//\/credentials\/pgpass/${work}/credentials/pgpass}" >"${work}/script.sh"
  : >"${work}/status"
  local user=umami_usage_report
  [ "$2" = admin ] && user=postgres
  env -i PATH="$PATH" LC_ALL=C PGHOST=127.0.0.1 PGPORT="$port" PGDATABASE=umami PGUSER="$user" PGSSLMODE=disable \
    REPORT_FILE="${work}/runtime.report" STATUS_FILE="${work}/status" \
    PGPASSFILE="${work}/runtime.pgpass" "$4" "${work}/script.sh" >"$3" 2>&1
}

if run "$report_script" report "${work}/early.out" sh; then fail 'a report without its grants must fail'; fi
if grep -q 'uses=\|report done' "${work}/early.out"; then fail 'a failed report must not print totals'; fi
[ ! -s "${work}/status" ] || fail 'a failed report must not leave a status'
pass 'a report that cannot read the data fails and prints no totals'

run "$grant_script" admin "${work}/grant.out" sh || fail "grant failed: $(cat "${work}/grant.out")"
run "$grant_script" admin "${work}/grant.out" bash || fail "a second grant failed: $(cat "${work}/grant.out")"

as_report() { run_sql umami_usage_report umami report <<<"$1" >/dev/null 2>&1; }
as_report 'SELECT url_path FROM website_event LIMIT 1' || fail 'the login cannot read a page address'
for denied in 'SELECT * FROM website_event' 'SELECT session_id FROM website_event' 'SELECT url_query FROM website_event' \
  'SELECT page_title FROM website_event' 'SELECT country FROM session' 'SELECT password FROM "user"' \
  'DELETE FROM website_event' "UPDATE website_event SET url_path = '/x'" 'CREATE TABLE intruder (id int)'; do
  if as_report "$denied"; then fail "the login was allowed: ${denied}"; fi
done
pass 'the login can read five columns and nothing else'

expected="$(
  cat <<'E2'
site=devantler.tech days=28 page=(other) uses=28 weeks=0,0,0,28
site=devantler.tech days=28 page=/pricing uses=11 weeks=0,4,0,7
site=devantler.tech days=28 page=/ uses=9 weeks=0,0,0,9
site=devantler.tech days=28 event=(other) uses=8 weeks=0,0,0,8
site=devantler.tech days=28 event=contact-start uses=5 weeks=0,0,0,5
site=khoist.devantler.tech days=28 page=(none recorded) uses=0
site=khoist.devantler.tech days=28 event=(none recorded) uses=0
site=ksail.devantler.tech days=28 page=(none recorded) uses=0
site=ksail.devantler.tech days=28 event=(none recorded) uses=0
E2
)"
# The status leads with what is not shown by name, then takes one name of each kind in turn.
expected_status="$(
  cat <<'E2'
devantler.tech page=(other) uses=28 weeks=0,0,0,28
devantler.tech event=(other) uses=8 weeks=0,0,0,8
devantler.tech page=/pricing uses=11 weeks=0,4,0,7
devantler.tech event=contact-start uses=5 weeks=0,0,0,5
khoist.devantler.tech page=(none recorded) uses=0
khoist.devantler.tech event=(none recorded) uses=0
ksail.devantler.tech page=(none recorded) uses=0
ksail.devantler.tech event=(none recorded) uses=0
devantler.tech page=/ uses=9 weeks=0,0,0,9
E2
)"
for shell in sh bash; do
  run "$report_script" report "${work}/report.out" "$shell" || fail "report [${shell}] failed: $(cat "${work}/report.out")"
  [ "$(grep '^site=' "${work}/report.out")" = "$expected" ] || fail "report [${shell}] is wrong:
$(diff <(printf '%s\n' "$expected") "${work}/report.out" || true)"
  [ "$(grep -vc '^site=' "${work}/report.out")" = 4 ] || fail "report [${shell}] printed something else: $(cat "${work}/report.out")"
  [ "$(sed 1d "${work}/status")" = "$expected_status" ] || fail "status [${shell}] is wrong: $(cat "${work}/status")"
  grep -Eqx 'period: the 28 days before [0-9]{4}-[0-9]{2}-[0-9]{2} \(UTC\); weeks are oldest first' <(sed -n 1p "${work}/status") ||
    fail "status [${shell}] must say which weeks it covers: $(cat "${work}/status")"
  grep -Fq 'only visitors who said yes' "${work}/report.out" || fail 'the report must state the limits of its data'
  if grep -Eq 'wedding|client|after|old|secret|forged|ignore|rarely|command' "${work}/report.out"; then fail "report [${shell}] printed what it must not"; fi
done
pass 'the totals are right; other websites, small counts and strange names stay out'

{
  add "$docs_site" 2 1 1 /start/
  add "$docs_site" 1 1 1 /install/
} | admin
run "$report_script" report "${work}/small.out" sh || fail 'the report failed on small counts'
grep -Fqx 'site=ksail.devantler.tech days=28 page=(other) uses=fewer than 5' "${work}/small.out" ||
  fail "a small total must read 'fewer than 5': $(cat "${work}/small.out")"
pass 'a total below 5 is not printed as a number'

admin <<SQL
INSERT INTO website_event (website_id, created_at, url_path)
SELECT '${docs_site}'::uuid, date_trunc('week', now(), 'UTC') - interval '1 day', '/flood-' || n FROM generate_series(1, 260) n, generate_series(1, 5)
UNION ALL
SELECT '${docs_site}'::uuid, date_trunc('week', now(), 'UTC') - interval '1 day', '/hidden name ' || n FROM generate_series(1, 260) n, generate_series(1, 6);
SQL
run "$report_script" report "${work}/flood.out" sh || fail 'the report failed on many names'
[ "$(grep -c 'page=/flood-' "${work}/flood.out")" = 250 ] || fail 'names must stop at 250, and hidden ones must not push out others'
grep -Fqx 'site=ksail.devantler.tech days=28 page=(other) uses=1613 weeks=0,0,0,1613' "${work}/flood.out" || fail 'names after the 250th must count under (other)'
status_bytes="$(wc -c <"${work}/status")"
if [ "$status_bytes" -gt 4096 ] || [ "$status_bytes" -lt 3500 ]; then fail "the status must fill, but fit, the 4096 bytes a pod keeps: ${status_bytes}"; fi
grep -Fqx 'devantler.tech page=/ uses=9 weeks=0,0,0,9' "${work}/status" || fail 'many names on one website must not push the other out of the status'
grep -Eqx '[0-9]+ more lines are only in the log' "${work}/status" || fail 'a cut status must say so'
pass 'many made-up names cannot flood the log or the status'
