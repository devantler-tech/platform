#!/usr/bin/env bash
# Contract for the Umami visitor-statistics retention CronJob (platform#7915).
#
# Starts a disposable PostgreSQL, builds fictional Umami tables (the 3.5.x names
# the CronJob deletes from, plus the definition tables it must never touch),
# seeds one row 13 months old and one 11 months old in each, and runs the
# manifest's real grant and retention scripts against it under POSIX sh and bash.
# It pins what is deleted and kept, the dry run, the batching, the least-privilege
# login, the loud failures and the alert wiring, then runs one negative control
# (a cutoff of 0 months) and requires the same assertions to fail on it.
set -euo pipefail

root_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
readonly root_dir
readonly manifest="${root_dir}/k8s/bases/infrastructure/umami/cron-job-retention.yaml"
readonly umami_kustomization="${root_dir}/k8s/bases/infrastructure/umami/kustomization.yaml"
readonly cluster="${root_dir}/k8s/bases/infrastructure/umami/cluster.yaml"
readonly secret_manifest="${root_dir}/k8s/bases/infrastructure/umami/external-secret-db-retention.yaml"
readonly alert_bundle="${root_dir}/k8s/bases/components/coroot-cronjob-failure-alert"
readonly runbook="${root_dir}/docs/operations/umami.md"
readonly ci_workflow="${root_dir}/.github/workflows/ci.yaml"

fail() {
  printf 'FAIL: %s\n' "$1" >&2
  exit 1
}
pass() { printf 'ok: %s\n' "$1"; }

for tool in yq jq; do
  command -v "$tool" >/dev/null 2>&1 || fail "$tool is required"
done

# ---- PostgreSQL binaries ----------------------------------------------------
pg_bin=''
for candidate in \
  "$(dirname "$(command -v initdb 2>/dev/null || echo /nonexistent/x)")" \
  /usr/lib/postgresql/*/bin \
  /opt/homebrew/opt/postgresql@*/bin \
  /usr/local/opt/postgresql@*/bin; do
  if [ -x "${candidate}/initdb" ] && [ -x "${candidate}/pg_ctl" ] && [ -x "${candidate}/psql" ]; then
    pg_bin="$candidate"
  fi
done
[ -n "$pg_bin" ] || fail 'PostgreSQL server binaries (initdb, pg_ctl, psql) are required'
export PATH="${pg_bin}:${PATH}"
# macOS aborts a postmaster started without a valid locale; C is valid everywhere.
export LC_ALL=C

# ---- Static contract --------------------------------------------------------
pod_path='.spec.jobTemplate.spec.template.spec'
retention_path="${pod_path}.containers[] | select(.name == \"retention\")"
grant_path="${pod_path}.initContainers[] | select(.name == \"grant\")"
retention_script="$(yq eval "(${retention_path}).command[2]" "$manifest")"
grant_script="$(yq eval "(${grant_path}).command[2]" "$manifest")"
[ -n "$retention_script" ] && [ "$retention_script" != null ] || fail 'could not extract the retention script'
[ -n "$grant_script" ] && [ "$grant_script" != null ] || fail 'could not extract the grant script'
retention_env() { yq eval "(${retention_path}).env[] | select(.name == \"$1\") | .value" "$manifest"; }
grant_env() { yq eval "(${grant_path}).env[] | select(.name == \"$1\") | .value" "$manifest"; }

[ "$(yq eval '.metadata.namespace + "/" + .metadata.name' "$manifest")" = umami/umami-retention ] ||
  fail 'the CronJob must be umami/umami-retention'
[ "$(yq eval '.metadata.annotations["kustomize.toolkit.fluxcd.io/substitute"]' "$manifest")" = disabled ] ||
  fail 'Flux substitution must be disabled for the scripts'"'"' shell variables'
[ "$(yq eval '.spec.suspend // false' "$manifest")" = false ] || fail 'the CronJob must not be suspended'
[ "$(yq eval '.spec.concurrencyPolicy' "$manifest")" = Forbid ] || fail 'runs must not overlap'
schedule="$(yq eval '.spec.schedule' "$manifest")"
[ "$schedule" = '30 4 * * *' ] || fail "schedule must be daily at 04:30 UTC, got '${schedule}'"
[ "$(yq eval '.spec.timeZone' "$manifest")" = Etc/UTC ] || fail 'schedule must be pinned to UTC'
# The platform's base backups run at 03:00 and 06:00 UTC; stay clear of both by
# at least an hour.
hour="${schedule#* }"
hour="${hour%% *}"
[ "$hour" = 4 ] || fail 'schedule must stay between the 03:00 and 06:00 UTC backups, clear of both'
pass 'the CronJob is daily at 04:30 UTC, non-overlapping and unsuspended'

[ "$(retention_env RETENTION_MONTHS)" = 12 ] || fail 'retention must be 12 months'
[ "$(retention_env DRY_RUN)" = false ] || fail 'the CronJob must delete by default (DRY_RUN=false)'
[ "$(retention_env PGUSER)" = umami_retention ] || fail 'the retention container must log in as umami_retention'
[ "$(grant_env PGUSER)" = postgres ] || fail 'the grant init container must be the only superuser use'
[ "$(retention_env TABLES)" = "$(grant_env TABLES)" ] || fail 'grant and retention table lists differ'
tables="$(retention_env TABLES)"
for definition in website user team team_user report segment annotation api_key link pixel board share; do
  case " ${tables} " in *" ${definition} "*) fail "TABLES must never contain the definition table ${definition}" ;; esac
done
[ "$(yq eval "(${retention_path}).volumeMounts[].name" "$manifest" | grep -c grant-auth || true)" = 0 ] ||
  fail 'the retention container must not mount the superuser credential'
[ "$(yq eval "[${pod_path}.volumes[] | select(.name == \"grant-auth\") | .secret.secretName] | join(\",\")" "$manifest")" = umami-db-superuser ] ||
  fail 'only the grant init container may use the cluster superuser Secret'
[ "$(yq eval "[${pod_path}.volumes[] | select(.name == \"retention-auth\") | .secret.secretName] | join(\",\")" "$manifest")" = umami-db-retention ] ||
  fail 'the retention container must use the umami-db-retention Secret'
[ "$(yq eval "${pod_path}.automountServiceAccountToken" "$manifest")" = false ] || fail 'the pod needs no Kubernetes token'
if grep -q secretKeyRef "$manifest"; then fail 'no credential may come through an environment variable'; fi
if grep -Eq 'PGPASSWORD|password=' <<<"$retention_script$grant_script"; then fail 'the scripts must not carry a password'; fi
pass 'the superuser credential reaches only the grant init container; no password is in an env var'

[ "$(yq eval '[.spec.managed.roles[] | select(.name == "umami_retention")] | length' "$cluster")" = 1 ] ||
  fail 'cluster.yaml must declare the umami_retention managed role'
[ "$(yq eval '.spec.managed.roles[] | select(.name == "umami_retention") | .passwordSecret.name' "$cluster")" = umami-db-retention ] ||
  fail 'umami_retention must use the umami-db-retention Secret'
[ "$(yq eval '.spec.managed.roles[] | select(.name == "umami_retention") | (.inRoles // []) | length' "$cluster")" = 0 ] ||
  fail 'umami_retention must not be a member of any other role'
[ "$(yq eval '.spec.target.template.type' "$secret_manifest")" = kubernetes.io/basic-auth ] ||
  fail 'the managed role Secret must be kubernetes.io/basic-auth'
[ "$(yq eval '.spec.target.template.metadata.labels["cnpg.io/reload"]' "$secret_manifest")" = true ] ||
  fail 'the managed role Secret must carry cnpg.io/reload so CNPG reacts to it'
for resource in password-db-retention external-secret-db-retention service-account-retention cron-job-retention; do
  grep -Fqx "  - ${resource}.yaml" "$umami_kustomization" || fail "${resource}.yaml is not in the Umami kustomization"
done
pass 'the managed role, its Secret and the CronJob are declared and composed'

[ "$(yq eval '[.rules[] | select(.resources[] == "cronjobs") | .resourceNames[]] | join(",")' "${alert_bundle}/role-cronjob-failure-alert-umami.yaml")" = umami-provision-tenants,umami-retention,umami-usage-report ] ||
  fail 'the failure alert must be able to read umami-retention'
watch="$(yq eval '.spec.jobTemplate.spec.template.spec.containers[0].env[] | select(.name == "WATCH") | .value' "${alert_bundle}/cron-job-cronjob-failure-alert.yaml")"
case " ${watch} " in *' umami/umami-retention:1:93600 '*) ;; *) fail 'the failure alert must watch umami/umami-retention (first failure, 26h)' ;; esac
pass 'a failed or missing run is reported through cronjob-failure-alert'

grep -Fq 'scripts/tests/test-umami-retention.sh' "$ci_workflow" || fail 'the test is not wired into CI'
grep -Fq 'umami-retention' "$runbook" || fail 'the runbook does not describe the retention job'
grep -Fq 'DRY_RUN' "$runbook" || fail 'the runbook does not explain the dry run'
pass 'the test is wired into CI and the runbook covers the job'

# ---- Disposable PostgreSQL --------------------------------------------------
work_root="$(mktemp -d "${TMPDIR:-/tmp}/umami-retention.XXXXXXXXXX")"
cleanup() {
  pg_ctl -D "${work_root}/data" -m immediate stop >/dev/null 2>&1 || true
  rm -rf "$work_root"
}
trap cleanup EXIT

admin_password="admin-$(date +%s)-${RANDOM}"
retention_password="retention-$(date +%s)-${RANDOM}"
printf '%s' "$admin_password" >"${work_root}/pwfile"
initdb -D "${work_root}/data" -U postgres --auth=scram-sha-256 --pwfile="${work_root}/pwfile" >"${work_root}/initdb.log" 2>&1 ||
  fail "initdb failed: $(cat "${work_root}/initdb.log")"
mkdir -p "${work_root}/sock"
port=''
for _ in 1 2 3 4 5 6; do
  candidate=$((20000 + RANDOM % 20000))
  if pg_ctl -D "${work_root}/data" -w -l "${work_root}/postgres.log" \
    -o "-p ${candidate} -c listen_addresses=127.0.0.1 -c unix_socket_directories=${work_root}/sock -c fsync=off" start >/dev/null 2>&1; then
    port=$candidate
    break
  fi
done
[ -n "$port" ] || fail "PostgreSQL did not start: $(cat "${work_root}/postgres.log")"

printf '127.0.0.1:%s:*:postgres:%s\n' "$port" "$admin_password" >"${work_root}/admin.pgpass"
printf '127.0.0.1:%s:umami:umami_retention:%s\n' "$port" "$retention_password" >"${work_root}/retention.pgpass"
printf '127.0.0.1:%s:umami:umami_retention:%s\n' "$port" 'wrong-password' >"${work_root}/wrong.pgpass"
chmod 600 "${work_root}"/*.pgpass

admin_psql() {
  PGPASSFILE="${work_root}/admin.pgpass" psql -X --no-password -v ON_ERROR_STOP=1 -h 127.0.0.1 -p "$port" -U postgres -d "${ADMIN_DB:-umami}" -At "$@"
}
retention_psql() {
  PGPASSFILE="${work_root}/retention.pgpass" psql -X --no-password -v ON_ERROR_STOP=1 -h 127.0.0.1 -p "$port" -U umami_retention -d umami -At "$@"
}

ADMIN_DB=postgres admin_psql -q <<SQL
CREATE ROLE umami NOLOGIN;
CREATE ROLE umami_retention LOGIN PASSWORD '${retention_password}';
CREATE DATABASE umami OWNER umami;
SQL

visitor_tables=(event_data revenue session_data session_link session_replay_saved session_replay heatmap_event error_event website_event session)
definition_tables=(website '"user"' team team_user report segment annotation)
[ "${visitor_tables[*]}" = "$tables" ] || fail "the test's visitor table list differs from the manifest: ${tables}"

# Fictional stand-ins for Umami 3.5.x: the real tables have more columns, but
# the job reads and deletes by `website_id` and `created_at` alone. The owner is
# `umami`, like the real tables, and `marker` carries a fictional value that must
# never be logged. Umami declares created_at nullable (`DateTime?`) on every
# visitor table except heatmap_event and error_event, and the test models that.
site_a=11111111-1111-1111-1111-111111111111
site_b=22222222-2222-2222-2222-222222222222
not_null_tables=' heatmap_event error_event '
{
  printf 'SET ROLE umami;\n'
  for t in "${visitor_tables[@]}"; do
    nullability=''
    case "$not_null_tables" in *" ${t} "*) nullability=' NOT NULL' ;; esac
    printf 'CREATE TABLE %s (id uuid PRIMARY KEY DEFAULT gen_random_uuid(), marker text NOT NULL, website_id uuid NOT NULL, created_at timestamptz%s);\n' "$t" "$nullability"
    printf 'CREATE INDEX ON %s (website_id, created_at);\n' "$t"
  done
  for t in "${definition_tables[@]}"; do
    printf 'CREATE TABLE %s (id uuid PRIMARY KEY DEFAULT gen_random_uuid(), marker text NOT NULL, created_at timestamptz NOT NULL);\n' "$t"
  done
} | admin_psql -q

# Rows a run deletes from a table: the 13-month-old one, plus the untimed one
# where the column is nullable.
old_rows() { case "$not_null_tables" in *" $1 "*) echo 1 ;; *) echo 2 ;; esac }
seed() { # reseed: a 13-month-old and an 11-month-old row everywhere, an untimed one where allowed
  {
    for t in "${visitor_tables[@]}"; do
      printf "TRUNCATE %s;\n" "$t"
      printf "INSERT INTO %s (marker, website_id, created_at) VALUES ('fictional-old-visitor', '%s', now() - interval '13 months'), ('fictional-new-visitor', '%s', now() - interval '11 months');\n" "$t" "$site_a" "$site_a"
      case "$not_null_tables" in *" ${t} "*) ;; *)
        printf "INSERT INTO %s (marker, website_id, created_at) VALUES ('fictional-untimed-visitor', '%s', NULL);\n" "$t" "$site_a"
        ;;
      esac
    done
    for t in "${definition_tables[@]}"; do
      printf "TRUNCATE %s;\n" "$t"
      printf "INSERT INTO %s (marker, created_at) VALUES ('fictional-old-definition', now() - interval '13 months'), ('fictional-new-definition', now() - interval '11 months');\n" "$t"
    done
  } | admin_psql -q
}
count() { admin_psql -c "SELECT count(*) FROM $1${2:+ WHERE $2}"; }

# ---- Running the manifest's real scripts -----------------------------------
env_lines() { # container-path
  yq eval "($1).env[] | .name + \"=\" + .value" "$manifest"
}
run_script() { # kind(grant|retention) shell outfile [VAR=value ...]
  local kind=$1 shell=$2 out=$3 script_text path pgpass
  shift 3
  if [ "$kind" = grant ]; then
    script_text=$grant_script path=$grant_path pgpass=admin.pgpass
  else
    script_text=${SCRIPT_OVERRIDE:-$retention_script} path=$retention_path pgpass=${PGPASS_OVERRIDE:-retention.pgpass}
  fi
  mkdir -p "${work_root}/credentials"
  cp "${work_root}/${pgpass}" "${work_root}/credentials/pgpass"
  printf '%s\n' "${script_text//\/credentials\/pgpass/${work_root}/credentials/pgpass}" >"${work_root}/script.sh"
  local -a env_args=()
  local line
  while IFS= read -r line; do env_args+=("$line"); done < <(env_lines "$path")
  env_args+=(PATH="$PATH" PGHOST=127.0.0.1 PGPORT="$port" PGSSLMODE=disable PGPASSFILE="${work_root}/runtime.pgpass")
  # Later assignments win in env(1), so the harness overrides and the caller's
  # extra VAR=value arguments come last.
  env -i "${env_args[@]}" "$@" "$shell" "${work_root}/script.sh" >"$out" 2>"${out}.err"
}

assert_retention() { # label: every old and untimed row gone, every new and definition row kept
  local t
  for t in "${visitor_tables[@]}"; do
    [ "$(count "$t" "created_at IS NULL OR created_at < now() - interval '12 months'")" = 0 ] || {
      echo "${1}: an old or untimed row survived in ${t}"
      return 1
    }
    [ "$(count "$t" "marker = 'fictional-new-visitor'")" = 1 ] || {
      echo "${1}: the 11-month-old row is gone from ${t}"
      return 1
    }
  done
  for t in "${definition_tables[@]}"; do
    [ "$(count "$t")" = 2 ] || {
      echo "${1}: a definition table lost rows: ${t}"
      return 1
    }
  done
}

run_script grant sh "${work_root}/grant.out" || fail "grant failed: $(cat "${work_root}/grant.out.err")"
run_script grant bash "${work_root}/grant.out" || fail "a second grant run failed: $(cat "${work_root}/grant.out.err")"
pass 'the grant step succeeds and is idempotent'

# Least privilege, tested as the real login with the real grants.
retention_psql -c 'SELECT count(*) FROM website_event' >/dev/null || fail 'umami_retention cannot read a visitor table'
retention_psql -c 'BEGIN; DELETE FROM website_event WHERE false; ROLLBACK' >/dev/null || fail 'umami_retention cannot delete from a visitor table'
for denied in \
  'SELECT count(*) FROM website' \
  'SELECT count(*) FROM "user"' \
  'DELETE FROM website WHERE false' \
  'DELETE FROM report WHERE false' \
  'DELETE FROM team_user WHERE false' \
  "UPDATE website_event SET marker = 'x'" \
  "INSERT INTO website_event (marker, created_at) VALUES ('x', now())" \
  'TRUNCATE website_event' \
  'CREATE TABLE intruder (id int)' \
  'DROP TABLE website_event'; do
  if retention_psql -c "$denied" >/dev/null 2>&1; then fail "umami_retention was allowed: ${denied}"; fi
done
[ "$(admin_psql -c "SELECT has_table_privilege('umami_retention', 'website_event', 'SELECT,DELETE')")" = t ] || fail 'grants missing'
[ "$(admin_psql -c "SELECT count(*) FROM information_schema.role_table_grants WHERE grantee = 'umami_retention' AND privilege_type NOT IN ('SELECT', 'DELETE')")" = 0 ] ||
  fail 'umami_retention holds a privilege beyond SELECT and DELETE'
pass 'the login can only SELECT and DELETE the visitor-data tables; definition tables are out of reach'

shells=(sh bash)
# The image's /bin/sh is dash, which macOS ships too; cover it where present.
command -v dash >/dev/null 2>&1 && shells+=(dash)
for shell in "${shells[@]}"; do
  seed
  run_script retention "$shell" "${work_root}/dry.out" DRY_RUN=true || fail "dry run [${shell}] failed: $(cat "${work_root}/dry.out.err")"
  for t in "${visitor_tables[@]}"; do
    [ "$(count "$t")" = "$(($(old_rows "$t") + 1))" ] || fail "dry run [${shell}] deleted from ${t}"
    grep -Fqx "table=${t} would_delete=$(old_rows "$t")" "${work_root}/dry.out" || fail "dry run [${shell}] did not report ${t}: $(cat "${work_root}/dry.out")"
  done
  grep -Fq 'mode=dry-run' "${work_root}/dry.out" || fail "dry run [${shell}] did not say it was a dry run"
  grep -Fq 'retention done mode=dry-run total=18' "${work_root}/dry.out" || fail "dry run [${shell}] total is wrong: $(cat "${work_root}/dry.out")"
  pass "the dry run reports every table's old rows and deletes nothing [${shell}]"

  run_script retention "$shell" "${work_root}/run.out" || fail "run [${shell}] failed: $(cat "${work_root}/run.out.err")"
  problem="$(assert_retention "run [${shell}]" || true)"
  [ -z "$problem" ] || fail "$problem"
  for t in "${visitor_tables[@]}"; do
    grep -Fqx "table=${t} deleted=$(old_rows "$t") batches=1" "${work_root}/run.out" || fail "run [${shell}] did not report ${t}: $(cat "${work_root}/run.out")"
  done
  if grep -Fq fictional "${work_root}/run.out" "${work_root}/run.out.err" "${work_root}/dry.out"; then fail "run [${shell}] logged row contents"; fi
  pass "rows older than 12 months are gone, newer rows and every definition table are kept [${shell}]"

  run_script retention "$shell" "${work_root}/again.out" || fail "second run [${shell}] failed"
  grep -Fq 'retention done mode=delete total=0' "${work_root}/again.out" || fail "a second run [${shell}] was not a no-op: $(cat "${work_root}/again.out")"
  problem="$(assert_retention "second run [${shell}]" || true)"
  [ -z "$problem" ] || fail "$problem"
done
pass 'a second run deletes nothing more'

# Bounded batches, per website: website A has an old and an untimed row, website
# B gets five old ones. At batch size 3, A takes one batch and B two.
seed
admin_psql -q -c "INSERT INTO website_event (marker, website_id, created_at) SELECT 'fictional-old-visitor', '${site_b}', now() - interval '14 months' FROM generate_series(1, 5)"
run_script retention sh "${work_root}/batch.out" BATCH_SIZE=3 || fail "batched run failed: $(cat "${work_root}/batch.out.err")"
grep -Fqx 'table=website_event deleted=7 batches=3' "${work_root}/batch.out" || fail "seven rows over two websites at batch size 3 must take 3 batches: $(cat "${work_root}/batch.out")"
problem="$(assert_retention 'batched run' || true)"
[ -z "$problem" ] || fail "$problem"
pass 'a large backlog is deleted per website in bounded batches'

# A larger window keeps the 13-month-old row; only untimed rows go regardless.
seed
run_script retention sh "${work_root}/window.out" RETENTION_MONTHS=14 || fail 'a 14-month run failed'
for t in "${visitor_tables[@]}"; do
  [ "$(count "$t" "marker = 'fictional-old-visitor'")" = 1 ] || fail "a 14-month window deleted a 13-month-old row from ${t}"
  [ "$(count "$t" "created_at IS NULL")" = 0 ] || fail "an untimed row survived in ${t}"
done
pass 'the window is the configured number of months; untimed rows are deleted'

# The cutoff is 12 months, not 11 or 13: a row a day past it goes, a row a day
# inside it stays, and an 11-month window takes the 11-month-old row too.
seed
admin_psql -q -c "INSERT INTO website_event (marker, website_id, created_at) VALUES ('fictional-boundary-past', '${site_a}', now() - interval '12 months' - interval '1 day'), ('fictional-boundary-inside', '${site_a}', now() - interval '12 months' + interval '1 day')"
run_script retention sh "${work_root}/boundary.out" || fail 'the boundary run failed'
[ "$(count website_event "marker = 'fictional-boundary-past'")" = 0 ] || fail 'a row 12 months and a day old survived'
[ "$(count website_event "marker = 'fictional-boundary-inside'")" = 1 ] || fail 'a row a day inside 12 months was deleted'
seed
run_script retention sh "${work_root}/eleven.out" RETENTION_MONTHS=11 || fail 'the 11-month run failed'
[ "$(count website_event "marker = 'fictional-new-visitor'")" = 0 ] || fail 'an 11-month window kept a row 11 months old'
pass 'the cutoff sits at exactly 12 months (a day either side, and an 11-month window differs)'

# Silent-zero guards: bad settings and broken reads fail the run, delete nothing.
seed
for bad in RETENTION_MONTHS=0 RETENTION_MONTHS=abc RETENTION_MONTHS= BATCH_SIZE=0 BATCH_SIZE=-1 DRY_RUN=maybe DRY_RUN=; do
  if run_script retention sh "${work_root}/bad.out" "$bad"; then fail "a bad setting was accepted: ${bad}"; fi
done
for t in "${visitor_tables[@]}"; do [ "$(count "$t")" = "$(($(old_rows "$t") + 1))" ] || fail "a refused run deleted from ${t}"; done
if PGPASS_OVERRIDE=wrong.pgpass run_script retention sh "${work_root}/bad.out"; then fail 'a wrong password was accepted'; fi
admin_psql -q -c 'ALTER TABLE heatmap_event RENAME TO heatmap_event_gone'
if run_script retention sh "${work_root}/bad.out"; then fail 'a missing table did not fail the run'; fi
grep -Fq heatmap_event "${work_root}/bad.out.err" || fail 'the missing table is not named in the error'
admin_psql -q -c 'ALTER TABLE heatmap_event_gone RENAME TO heatmap_event'
pass 'bad settings, a wrong password and a missing table fail the run loudly'

# ---- Negative control -------------------------------------------------------
# Same run, same assertions, but the cutoff is now (0 months). The 11-month-old
# rows must be deleted, so the assertion must fail; if it passes, the test cannot
# tell a correct cutoff from a wrong one.
mutated="${retention_script//\$\{RETENTION_MONTHS\} months/0 months}"
[ "$mutated" != "$retention_script" ] || fail 'the negative control did not change the script'
seed
SCRIPT_OVERRIDE="$mutated" run_script retention sh "${work_root}/control.out" || fail "the mutated script failed to run: $(cat "${work_root}/control.out.err")"
if control_problem="$(assert_retention 'negative control')"; then
  fail 'NEGATIVE CONTROL PASSED: the test accepted a cutoff of 0 months'
fi
printf 'negative control (cutoff 0 months) failed the assertions as it must: %s\n' "$control_problem"
pass 'the negative control (interval 0) is caught'

printf 'PASS: umami retention deletes only rows older than 12 months from the visitor tables, dry-runs, batches, and cannot touch definition tables\n'
