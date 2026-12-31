#!/usr/bin/env bash
# Contract for the job that deletes what kagent keeps of the mail its agent `mail-reader` read (#9178).
#
# Starts a disposable PostgreSQL, creates the tables of the pinned kagent release from its own
# migrations, adds fictional conversations and runs the manifest's real script against them under
# POSIX sh, with a stand-in for kagent's API. KAGENT_SOURCE may name a checkout of that release.
set -euo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
manifest="${root}/k8s/providers/hetzner/infrastructure/agents/mail-reader/cron-job-forget-mail.yaml"
# Print one failure reason and stop.
fail() {
  printf 'FAIL: kagent forget mail: %s\n' "$1" >&2
  exit 1
}
for tool in curl tar yq; do command -v "${tool}" >/dev/null || fail "${tool} is required"; done
for candidate in /usr/lib/postgresql/*/bin /opt/homebrew/opt/postgresql@*/bin; do
  [[ -x "${candidate}/initdb" ]] && export PATH="${candidate}:${PATH}"
done
command -v initdb >/dev/null || fail 'the PostgreSQL server binaries are required'
export LC_ALL=C

work="$(mktemp -d)"
# Stop the database and remove what the test made.
cleanup() {
  as_postgres pg_ctl -D "${work}/data" -m immediate stop >/dev/null 2>&1 || true
  rm -rf "${work}"
}
# PostgreSQL refuses to run as root, which a local container may be.
as_postgres() {
  if [[ "$(id -u)" == 0 ]]; then setpriv --reuid postgres --regid postgres --clear-groups env "PATH=${PATH}" "$@"; else "$@"; fi
}
trap cleanup EXIT
chmod 755 "${work}"

# ---- The tables of the release the platform runs -----------------------------
source="${KAGENT_SOURCE:-}"
if [[ -z "${source}" ]]; then
  revision="$(sed -n 's/^ARG KAGENT_SOURCE_REVISION=//p' "${root}/scripts/kagent-harness/Dockerfile")"
  [[ "${revision}" =~ ^[0-9a-f]{40}$ ]] || fail 'the pinned kagent revision could not be read'
  mkdir "${work}/kagent"
  curl -fsSL --retry 3 --max-time 120 "https://codeload.github.com/kagent-dev/kagent/tar.gz/${revision}" -o "${work}/kagent.tar.gz"
  tar -xzf "${work}/kagent.tar.gz" -C "${work}/kagent" --strip-components=1
  source="${work}/kagent"
fi
migrations=("${source}"/go/core/pkg/migrations/core/*.sql)
[[ -f "${migrations[0]}" ]] || fail 'the release has no migrations where they are expected'

mkdir "${work}/data" "${work}/sock"
[[ "$(id -u)" != 0 ]] || chown postgres:postgres "${work}/data" "${work}/sock"
as_postgres initdb -D "${work}/data" -U postgres --auth=trust >/dev/null
as_postgres pg_ctl -D "${work}/data" -w -l "${work}/sock/log" \
  -o "-c listen_addresses= -c unix_socket_directories=${work}/sock -c fsync=off" start >/dev/null ||
  fail "PostgreSQL did not start: $(cat "${work}/sock/log")"
# Run SQL as the owner of kagent's tables.
admin() { psql -X -v ON_ERROR_STOP=1 -h "${work}/sock" -U postgres -d kagent -Atq "$@"; }
psql -X -v ON_ERROR_STOP=1 -h "${work}/sock" -U postgres -d postgres -q -c 'CREATE DATABASE kagent'
# The roles and their rights, as k8s/bases/infrastructure/kagent/cluster.yaml sets them up.
admin <<'SQL'
CREATE ROLE kagent_owner NOLOGIN;
CREATE ROLE kagent_readwrite NOLOGIN;
CREATE ROLE kagent_readwrite_user LOGIN NOINHERIT IN ROLE kagent_readwrite;
CREATE SCHEMA kagent AUTHORIZATION kagent_owner;
GRANT USAGE ON SCHEMA kagent TO kagent_readwrite;
ALTER DEFAULT PRIVILEGES FOR ROLE kagent_owner IN SCHEMA kagent GRANT SELECT, INSERT, UPDATE, DELETE ON TABLES TO kagent_readwrite;
SQL
# Each file ends with the way back, which is left out.
for migration in "${migrations[@]}"; do
  { printf 'SET ROLE kagent_owner; SET search_path = kagent;\n' && sed "/^-- +goose Down/,\$d" "${migration}"; } | admin || fail "$(basename "${migration}") did not apply"
done

# ---- Fictional conversations ------------------------------------------------
# add <n> <agent> <runtime state> <task state> <age>: one conversation whose text is kept in a task and an event.
add() {
  admin -v "n=$1" -v "agent=$2" -v "state=$3" -v "task=$4" -v "age=$5" <<'SQL'
SET search_path = kagent;
SELECT format('00000000-0000-4000-8000-%s', lpad(:'n', 12, '0')) AS id, format('00000000-0000-4000-9000-%s', lpad(:'n', 12, '0')) AS history \gset
INSERT INTO a2a_context (id, context_id) VALUES (:'history', :'id');
INSERT INTO runtime_instance (id, kind, user_id, request_id, state) VALUES (:'id', 'agent', 'someone', :'n', :'state');
INSERT INTO session (id, context_id, history_id, data) VALUES (:'id', :'id', :'history',
  -- A Session as kagent stores it: its id, then the Agent's reference inside its provenance.
  '\x0a24'::bytea || :'id'::bytea || '\x1a1f0a1d'::bytea || '\x0a10'::bytea || 'agentic-engineer'::bytea
    || '\x12'::bytea || set_byte('\x00'::bytea, 0, length(:'agent')) || :'agent'::bytea);
INSERT INTO session_task (history_id, id, state, data, created_at) VALUES (:'history', 'task-' || :'n', :'task', 'the text', now() - :'age'::interval);
INSERT INTO session_task_event (history_id, task_id, data, created_at) VALUES (:'history', 'task-' || :'n', 'the text', now() - :'age'::interval);
SQL
}
done_task=TASK_STATE_COMPLETED
add 1 mail-reader RUNTIME_STATE_SUSPENDED "${done_task}" '20 minutes'
add 2 mail-reader RUNTIME_STATE_DELETED "${done_task}" '2 days'
add 3 mail-reader RUNTIME_STATE_READY "${done_task}" '1 minute'
add 4 mail-reader RUNTIME_STATE_READY TASK_STATE_WORKING '20 minutes'
add 5 kturbine-claude-low RUNTIME_STATE_SUSPENDED "${done_task}" '2 days'
add 6 kturbine-claude-low RUNTIME_STATE_DELETED "${done_task}" '2 days'
add 7 mail-reader-2 RUNTIME_STATE_DELETED "${done_task}" '2 days'

# kagent's API: it refuses while a task is at work, and otherwise takes the sandbox down.
mkdir "${work}/bin"
cat >"${work}/bin/grpcurl" <<EOF
#!/usr/bin/env bash
set -eu
[[ "\${*: -2}" == 'kagent-controller.kagent.svc.cluster.local:8083 kagent.api.v1.SessionService/DeleteSession' ]]
request="\$(cat)"
printf '%s\n' "\${request}" >>"${work}/requests"
id="\$(sed -nE 's/^\{"sessionId":"([0-9a-f-]{36})"\}\$/\1/p' <<<"\${request}")"
changed="\$(psql -X -h "${work}/sock" -U postgres -d kagent -Atq -c "UPDATE kagent.runtime_instance r SET state = 'RUNTIME_STATE_DELETED' FROM kagent.session s
  WHERE r.id = '\${id}' AND s.id = r.id AND NOT EXISTS (SELECT 1 FROM kagent.session_task t WHERE t.history_id = s.history_id AND t.state = 'TASK_STATE_WORKING') RETURNING 1")"
[[ "\${changed}" == 1 ]]
EOF
chmod 755 "${work}/bin/grpcurl"

container='.spec.jobTemplate.spec.template.spec.containers[] | select(.name == "forget")'
yq "${container} | .command[2]" "${manifest}" >"${work}/script.sh"
sed -i.bak "s,/credentials/password,${work}/password," "${work}/script.sh"
printf 'unused' >"${work}/password"
# run <file>: the job, with the manifest's own settings and the test's database.
run() {
  local -a settings=()
  while IFS= read -r setting; do settings+=("${setting}"); done < <(yq "${container} | .env[] | .name + \"=\" + .value" "${manifest}")
  env "${settings[@]}" PGHOST="${work}/sock" PGSSLMODE=disable "PATH=${work}/bin:${PATH}" sh "${1}"
}
# Print the conversations that still have a row in each table, as numbers.
left() {
  local table column
  for table in runtime_instance:id session:id a2a_context:id session_task:history_id session_task_event:history_id; do
    column="${table#*:}"
    admin -c "SELECT string_agg(right(${column}::text, 1), '' ORDER BY ${column}) FROM kagent.${table%%:*}"
  done | sort -u
}

output="$(run "${work}/script.sh")" || fail "a normal run failed: ${output}"
[[ "${output}" == 'sessions deleted=1 refused=1; mails forgotten=2, still there too long=0' ]] || fail "unexpected report: ${output}"
[[ "$(left)" == 34567 ]] || fail "want conversations 3 to 7 left in every table, found: $(left | paste -sd ' ' -)"
[[ "$(sort -u "${work}/requests" | grep -c .)" == 2 ]] || fail 'kagent was asked to delete another session'

# A mail that stays is an alert, and nothing else is deleted for it.
admin -c "UPDATE kagent.session_task SET created_at = now() - interval '4 hours' WHERE id = 'task-4'" \
  -c "UPDATE kagent.session_task_event SET created_at = now() - interval '4 hours' WHERE task_id = 'task-4'"
if output="$(run "${work}/script.sh")"; then fail 'a mail that stays for hours did not fail the run'; fi
[[ "${output}" == *'still there too long=1' ]] || fail "unexpected report: ${output}"
[[ "$(left)" == 34567 ]] || fail 'the failing run deleted something'

# A changed table or a refused login must not pass as an empty mailbox.
admin -c 'ALTER TABLE kagent.session RENAME COLUMN history_id TO renamed'
if run "${work}/script.sh" >/dev/null 2>&1; then fail "a change of kagent's tables went unnoticed"; fi
printf 'ok: only the mail of the closed agent is deleted, from every table, and what stays is reported\n'
