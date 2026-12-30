#!/usr/bin/env bash
set -euo pipefail
umask 077
export LC_ALL=C

database=$1
system_id=$2
barrier=$3
confirmation=$4
case "$database" in
  substrate | kagent) ;;
  *) exit 2 ;;
esac
[[ "$system_id" =~ ^[1-9][0-9]{0,19}$ && "$barrier" =~ ^[A-F0-9]{1,8}/[A-F0-9]{1,8}$ ]]
[[ "$confirmation" =~ ^[1-9][0-9]{0,18}:[a-f0-9]{40}:replay$ ]]
readonly backup=/backup/pgdata data=/restore/pgdata
[[ -d "$backup" && ! -L "$backup" && -d /restore && ! -L /restore ]]
[[ ! -e "$data" && ! -L "$data" ]]

printf '%s\n' 'CNPG_STREAM_RESTORE=WAITING_FOR_ISOLATION'
for ((attempt = 0; attempt < 360; attempt++)); do
  if [[ $(</gate/state) == "$confirmation" ]]; then
    break
  fi
  sleep 1
done
[[ $(</gate/state) == "$confirmation" ]]

pg_verifybackup --quiet "$backup"
mkdir -m 0700 -- "$data"
cp -a --reflink=auto -- "$backup/." "$data/"
# This is the disposable replay copy. Do not start it with any production
# configuration, upstream settings, or included files from the backup.
rm -f -- "$data/postgresql.auto.conf" "$data/standby.signal" "$data/recovery.signal"
# Write the copied files to the disk now, not within the time PostgreSQL has to start.
sync -f "$data"
work=$(mktemp -d /run/stream-restore/postgres.XXXXXXXX)
start_attempted=false
cleanup() {
  if [[ "$start_attempted" == true && -f "$data/postmaster.pid" ]]; then
    pg_ctl -w -t 25 -D "$data" stop -m immediate >/dev/null 2>&1 || return 1
  fi
}
trap cleanup EXIT

cat >"$work/postgresql.conf" <<EOF
listen_addresses = ''
port = 55434
unix_socket_directories = '$work'
unix_socket_permissions = 0700
hba_file = '$work/pg_hba.conf'
ident_file = '$work/pg_ident.conf'
ssl = off
archive_mode = off
restore_command = ''
primary_conninfo = ''
shared_buffers = '32MB'
EOF
printf '%s\n' 'local all postgres trust' >"$work/pg_hba.conf"
touch "$work/pg_ident.conf"
start_attempted=true
if ! pg_ctl -w -t 300 -D "$data" -l "$work/restore.log" -o "-c config_file=$work/postgresql.conf" start >/dev/null 2>&1; then
  printf '%s\n' 'CNPG_STREAM_RESTORE=UNVERIFIED stage=isolated-startup' >&2
  exit 1
fi

unset PGHOSTADDR PGDATABASE PGSERVICE PGSERVICEFILE PGOPTIONS PGPASSWORD
export PGHOST="$work" PGPORT=55434 PGUSER=postgres PGCONNECT_TIMEOUT=5 PGPASSFILE=/dev/null
state=$(
  psql --no-psqlrc --no-password --quiet --tuples-only --no-align --set=ON_ERROR_STOP=1 \
    --set=system_id="$system_id" --set=barrier="$barrier" --set=schema="$database" --dbname="$database" 2>/dev/null <<'SQL'
SELECT NOT pg_catalog.pg_is_in_recovery()
  AND (pg_catalog.pg_control_system()).system_identifier::text = :'system_id'
  AND pg_catalog.pg_last_wal_replay_lsn() >= :'barrier'::pg_catalog.pg_lsn
  AND pg_catalog.to_regnamespace(:'schema') IS NOT NULL
  AND pg_catalog.current_setting('listen_addresses') = ''
  AND pg_catalog.current_setting('archive_mode') = 'off'
  AND NOT EXISTS (SELECT FROM pg_catalog.pg_stat_wal_receiver);
SQL
)
[[ "$state" == t ]]
pg_ctl -w -t 25 -D "$data" stop -m fast >/dev/null
start_attempted=false
printf '%s\n' 'CNPG_STREAM_RESTORE=VERIFIED manifest=VERIFIED wal=REPLAYED database=OPEN network=UNUSED'
