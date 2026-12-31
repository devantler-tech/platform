#!/usr/bin/env bash
set -euo pipefail
umask 077
export LC_ALL=C

host=$1
address=$2
system_id=$3
confirmation=$4
[[ "$host" =~ ^(substrate-db-ro\.ate-system|kagent-db-ro\.kagent)\.svc$ ]]
[[ "$address" =~ ^([0-9]{1,3}\.){3}[0-9]{1,3}$ && "$system_id" =~ ^[1-9][0-9]{0,19}$ ]]
[[ "$confirmation" =~ ^[1-9][0-9]{0,18}:[a-f0-9]{40}$ ]]
readonly data=/recovery/pgdata
test -d /recovery
test ! -L /recovery
test ! -e "$data"
test ! -L "$data"

printf '%s\n' 'CNPG_STREAM_COPY=WAITING_FOR_ISOLATION'
for ((attempt = 0; attempt < 360; attempt++)); do
  if [[ $(</gate/state) == "$confirmation" ]]; then
    break
  fi
  sleep 1
done
[[ $(</gate/state) == "$confirmation" ]]

client=$(mktemp -d /run/stream-client/credentials.XXXXXXXX)
trap 'rm -rf -- "$client"' EXIT
install -m 0600 /stream-tls/tls.key "$client/client.key"
export PGSSLCERT=/stream-tls/tls.crt PGSSLKEY="$client/client.key" PGSSLROOTCERT=/stream-ca/ca.crt
export PGHOST="$host" PGHOSTADDR="$address" PGPORT=5432 PGUSER=streaming_replica PGSSLMODE=verify-full
export PGCONNECT_TIMEOUT=5 PGAPPNAME=platform-v2-basebackup PGPASSFILE=/dev/null PGGSSENCMODE=disable PGSSLCERTMODE=require
unset PGPASSWORD PGSERVICE PGSERVICEFILE PGDATABASE
# The clusters end a stream whose client is silent for 5 seconds. A client that waits
# for its disk is, so CloudNativePG lifts that limit for its own copies, too. This
# applies to these connections alone and ends with the copy's own limit below.
export PGOPTIONS='-c wal_sender_timeout=10min'

if ! timeout 10m pg_basebackup --no-password --pgdata="$data" --format=plain --wal-method=stream \
  --checkpoint=fast --max-rate=20M --manifest-checksums=SHA256 >/dev/null 2>&1; then
  printf '%s\n' 'CNPG_STREAM_COPY=UNVERIFIED stage=base-backup' >&2
  exit 1
fi
[[ $(<"$data/PG_VERSION") == 18 ]]
actual=$(pg_controldata "$data" | awk -F ': *' '$1 == "Database system identifier" {print $2}')
[[ "$actual" == "$system_id" ]]
if ! pg_verifybackup "$data" >/dev/null 2>&1; then
  printf '%s\n' 'CNPG_STREAM_COPY=UNVERIFIED stage=manifest-and-wal' >&2
  exit 1
fi
printf '%s\n' 'CNPG_STREAM_COPY=VERIFIED format=plain manifest=SHA256 wal=VERIFIED'
