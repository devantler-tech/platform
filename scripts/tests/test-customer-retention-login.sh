#!/usr/bin/env bash
# Contract for the database login of the website's daily check of closed customer
# sign-ins (platform#8761).
#
# Starts a disposable PostgreSQL with fictional tables and runs the manifest's real
# grant script as the tables' owner, under POSIX sh and bash. It pins the login's
# complete list of rights, takes back rights that were added by hand, and proves that
# the login can neither write nor read anything else. The Secret, the network rule and
# the directory reader are pinned by scripts/tests/portal-customer-directory/.
set -euo pipefail

root_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
readonly root_dir
readonly tenant="${root_dir}/k8s/bases/apps/tenants/business-site"
readonly manifest="${tenant}/cron-job-customer-retention-grants.yaml"
readonly login=portal_customer_retention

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
grant_script="$(yq eval "${pod}.containers[0].command[2]" "$manifest")"
declared="$(LOGIN="$login" yq eval -o=json -I=0 '.spec.managed.roles[] | select(.name == strenv(LOGIN))' "${tenant}/cluster-portal-db.yaml")"
[ "$declared" = '{"name":"portal_customer_retention","ensure":"present","login":true,"inherit":false,"connectionLimit":4,"passwordSecret":{"name":"business-site-portal-db-customer-retention"}}' ] ||
  fail "${login} must be a plain login of its own, without another role or right: ${declared}"
[ "$(yq eval "${pod}.containers | length" "$manifest")" = 1 ] || fail 'the job must run its one script'
[ "$(yq eval '.spec.jobTemplate.spec.template.metadata.labels["app.kubernetes.io/name"]' "$manifest")" = business-site-portal-migration ] ||
  fail 'the job must stay under the network rule of the migration job'
if grep -q 'valueFrom\|envFrom' "$manifest"; then
  fail 'no credential may come through an environment variable'
fi
env_value() { NAME="$1" yq eval "${pod}.containers[0].env[] | select(.name == strenv(NAME)) | .value" "$manifest"; }
[ "$(env_value PGUSER)" = portal_migrator ] || fail "the job must log in as the tables' owner"
[ "$(env_value PGSSLMODE)" = verify-full ] || fail 'the job must verify the database it sends the password to'
case "$(yq eval "${pod}.containers[0].image" "$manifest")" in *@sha256:*) ;; *) fail 'the image must be pinned' ;; esac
pass 'the check has a plain login of its own, and the grants come from one pinned job'

# ---- Disposable PostgreSQL --------------------------------------------------
work="$(mktemp -d "${TMPDIR:-/tmp}/customer-retention.XXXXXXXXXX")"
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

run_sql() { # login password database, SQL on stdin
  PGPASSWORD="$2" psql -X --no-password -v ON_ERROR_STOP=1 -h 127.0.0.1 -p "$port" -U "$1" -d "$3" -Atq
}
admin() { run_sql postgres fictional-admin portal; }
owner() { run_sql portal_migrator fictionalOwner1 portal; }
as_check() { run_sql "$login" fictional-check portal <<<"$1" >/dev/null 2>&1; }

run_sql postgres fictional-admin postgres <<SQL
CREATE ROLE portal_migrator LOGIN PASSWORD 'fictionalOwner1';
CREATE ROLE ${login} LOGIN NOINHERIT PASSWORD 'fictional-check';
CREATE DATABASE portal OWNER portal_migrator;
SQL
# As in production: nobody may create in the schema, and the monitoring extension's view
# belongs to the superuser, so the owner of the tables cannot change its rights.
admin <<'SQL'
REVOKE CREATE ON SCHEMA public FROM PUBLIC;
GRANT CREATE ON SCHEMA public TO portal_migrator;
CREATE VIEW monitoring AS SELECT 1 AS calls;
GRANT SELECT ON monitoring TO PUBLIC;
SQL

run_grants() { # shell
  mkdir -p "${work}/credentials"
  printf 'fictionalOwner1' >"${work}/credentials/password"
  printf '%s\n' "${grant_script//\/credentials\//${work}/credentials/}" >"${work}/script.sh"
  env -i PATH="$PATH" LC_ALL=C PGHOST=127.0.0.1 PGPORT="$port" PGDATABASE=portal PGUSER=portal_migrator \
    PGSSLMODE=disable PGPASSFILE="${work}/pgpass" "$1" "${work}/script.sh" >"${work}/grants.out" 2>&1
}

# Every right the login holds on a table, a view or a column, whoever gave it.
rights() {
  admin <<SQL
SELECT format('%s.%s %s%s', c.relname, coalesce(a.attname, '*'), r.privilege_type, CASE WHEN r.is_grantable THEN ' may pass on' END)
FROM pg_class c
JOIN pg_namespace n ON n.oid = c.relnamespace AND n.nspname = 'public'
LEFT JOIN LATERAL (
  SELECT NULL::name AS attname, c.relacl AS acl
  UNION ALL SELECT attname, attacl FROM pg_attribute WHERE attrelid = c.oid
) a ON true
CROSS JOIN LATERAL aclexplode(a.acl) r
WHERE r.grantee = '${login}'::regrole
ORDER BY 1;
SQL
}

if run_grants sh; then fail 'the job must fail while the tables are missing'; fi
[ -z "$(rights)" ] || fail 'a failed run must leave no rights behind'
[ ! -e "${work}/pgpass" ] || fail 'a failed run must not leave the password file behind'
pass 'a run before the tables exist fails and changes nothing'

# Each table has one column more than the check needs.
owner <<'SQL'
CREATE TABLE portal_schema_version (version int, checksum text, private text);
CREATE TABLE portal_customer_deletions (issuer text, subject text, confirmed_at timestamptz, private text);
CREATE TABLE portal_memberships (issuer text, subject text, private text);
CREATE TABLE portal_invitations (issuer text, subject text, role text, client_id text, expires_at timestamptz, revoked boolean, private text);
CREATE TABLE portal_membership_transitions (issuer text, subject text, role text, client_id text, kind text, incarnation int, recorded_at timestamptz, private text);
CREATE TABLE portal_customer_account_closures (membership_event int, closed_at timestamptz, remove_by timestamptz, private text);
CREATE TABLE portal_orders (id int, private text);
SQL
for shell in sh bash; do
  # Rights that someone added by hand, wider than the check accepts.
  owner <<SQL
GRANT ALL ON portal_orders TO ${login};
GRANT SELECT ON portal_memberships TO ${login} WITH GRANT OPTION;
GRANT UPDATE (revoked), SELECT (private) ON portal_invitations TO ${login};
SQL
  run_grants "$shell" || fail "the grants failed [${shell}]: $(cat "${work}/grants.out")"
  [ "$(cat "${work}/grants.out")" = "the check's login can read what it needs" ] ||
    fail "the job printed something else [${shell}]: $(cat "${work}/grants.out")"
  [ ! -e "${work}/pgpass" ] || fail 'the job must remove its password file'
  # The columns that the check itself insists on (business-site
  # server/internal/identity/customer_retention_role.go).
  expected="$(
    while read -r table columns; do
      for column in $columns; do printf '%s.%s SELECT\n' "$table" "$column"; done
    done <<'E2' | sort
portal_schema_version version checksum
portal_customer_deletions issuer subject confirmed_at
portal_memberships issuer subject
portal_invitations issuer subject role client_id expires_at revoked
portal_membership_transitions issuer subject role client_id kind incarnation recorded_at
portal_customer_account_closures membership_event remove_by
E2
  )"
  [ "$(rights | sort)" = "$expected" ] || fail "the login's rights are wrong [${shell}]:
$(diff <(printf '%s\n' "$expected") <(rights | sort) || true)"
done
pass 'the login may read exactly the columns that the check needs, and extra rights are taken back'

for allowed in 'SELECT version, checksum FROM portal_schema_version' \
  'SELECT issuer, subject, confirmed_at FROM portal_customer_deletions' \
  'SELECT membership_event, remove_by FROM portal_customer_account_closures'; do
  as_check "$allowed" || fail "the login cannot do what the check needs: ${allowed}"
done
for denied in 'SELECT * FROM portal_memberships' 'SELECT private FROM portal_invitations' 'SELECT id FROM portal_orders' \
  "INSERT INTO portal_memberships (issuer) VALUES ('x')" "UPDATE portal_invitations SET revoked = true" \
  'DELETE FROM portal_customer_deletions' 'TRUNCATE portal_memberships' 'DROP TABLE portal_orders' \
  'CREATE TABLE intruder (id int)' 'SET ROLE portal_migrator' 'CREATE ROLE intruder'; do
  if as_check "$denied"; then fail "the login was allowed: ${denied}"; fi
done
pass 'the login cannot write, change a table or read anything else'
