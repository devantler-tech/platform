#!/usr/bin/env bash
# cspell:ignore Mattermost hostssl scram PGPASSWORD PGCONNECT PGSSLMODE PGSSLROOTCERT
# cspell:ignore addext extfile
# cspell:ignore SQLSETTINGS SERVICESETTINGS SITEURL LISTENADDRESS ENABLELOCALMODE LOCALMODESOCKETLOCATION ENABLEUSERACCESSTOKENS EMAILSETTINGS ENABLESIGNINWITHUSERNAME PLUGINSETTINGS LOGSETTINGS ENABLEFILE
set +x
set -euo pipefail
umask 077

fail() {
  printf '%s\n' "$1" >&2
  exit 1
}

if [[ $# != 3 ]]; then
  fail 'Usage: test-installation.sh MATTERMOST_IMAGE POSTGRES_IMAGE FIXTURE_BINARY'
fi
mattermost_image=$1
postgres_image=$2
[[ $mattermost_image =~ ^docker\.io/mattermost/mattermost-team-edition:11\.7\.18@sha256:[0-9a-f]{64}$ ]] ||
  fail 'Pass a digest-pinned Mattermost Team Edition 11.7.18 image.'
[[ $postgres_image =~ ^docker\.io/library/postgres:18\.7@sha256:[0-9a-f]{64}$ ]] ||
  fail 'Pass a digest-pinned PostgreSQL 18.7 image.'
[[ -f $3 && -r $3 ]] || fail 'Pass the compiled linux/amd64 Mattermost installation test binary.'

scratch=$(mktemp -d "${TMPDIR:-/tmp}/mattermost-install.XXXXXXXX")
database=
runner=
cleanup() {
  local result=$? container
  for container in "$runner" "$database"; do
    if [[ -n $container ]] && ! docker rm --force --volumes "$container" >/dev/null; then
      result=1
    fi
  done
  rm -r -- "$scratch" || result=1
  exit "$result"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

mkdir -- "$scratch/db"
if ! (
  cd -- "$scratch/db" || exit
  openssl req -x509 -newkey rsa:2048 -nodes -days 1 -subj '/CN=Mattermost fixture CA' \
    -addext 'basicConstraints=critical,CA:TRUE' -addext 'keyUsage=critical,keyCertSign,cRLSign' \
    -keyout ca.key -out ca.crt &&
    openssl req -new -newkey rsa:2048 -nodes -subj '/CN=127.0.0.1' -keyout server.key -out server.csr &&
    printf '%s\n' 'subjectAltName=IP:127.0.0.1' 'extendedKeyUsage=serverAuth' >server.ext &&
    openssl x509 -req -days 1 -set_serial 1 -in server.csr -CA ca.crt -CAkey ca.key \
      -extfile server.ext -out server.crt &&
    rm -- ca.key server.csr server.ext
) >/dev/null 2>&1; then
  fail 'Could not generate the PostgreSQL fixture certificates.'
fi
cat >"$scratch/db/pg_hba.conf" <<'EOF'
local   all         all          trust
hostssl mattermost  mattermost   127.0.0.1/32  scram-sha-256
EOF
password=$(openssl rand -hex 24)
printf 'POSTGRES_USER=mattermost\nPOSTGRES_DB=mattermost\nPOSTGRES_PASSWORD=%s\n' "$password" >"$scratch/postgres.env"

# PostgreSQL 18 initializes its versioned data directory in an anonymous volume.
# Copy the private key into the container with ownership PostgreSQL accepts.
database=$(docker create --platform linux/amd64 --network none --user 0:0 \
  --mount "type=bind,source=$scratch/db,target=/fixture,readonly" \
  --tmpfs /run/fixture-db:rw,nosuid,nodev,noexec,mode=0755 \
  --env-file "$scratch/postgres.env" --entrypoint /bin/sh "$postgres_image" -ec '
    install -o postgres -g postgres -m 0600 /fixture/server.key /run/fixture-db/server.key
    install -m 0644 /fixture/server.crt /fixture/ca.crt /fixture/pg_hba.conf /run/fixture-db/
    exec docker-entrypoint.sh postgres -c listen_addresses=127.0.0.1 -c ssl=on \
      -c ssl_cert_file=/run/fixture-db/server.crt -c ssl_key_file=/run/fixture-db/server.key \
      -c hba_file=/run/fixture-db/pg_hba.conf
  ')
docker start "$database" >/dev/null
deadline=$((SECONDS + 60))
until tls=$(PGPASSWORD=$password docker exec --user postgres --env PGPASSWORD --env PGCONNECT_TIMEOUT=2 \
  --env PGSSLMODE=verify-full --env PGSSLROOTCERT=/run/fixture-db/ca.crt "$database" \
  psql --no-psqlrc --no-password --host=127.0.0.1 --username=mattermost --dbname=mattermost \
  --set=ON_ERROR_STOP=1 --tuples-only --no-align \
  --command='SELECT ssl FROM pg_stat_ssl WHERE pid = pg_backend_pid()' 2>/dev/null) && [[ $tls == t ]]; do
  [[ $(docker inspect --format '{{.State.Running}}' "$database") == true ]] ||
    fail 'PostgreSQL stopped before the verified TLS connection was ready.'
  (( SECONDS < deadline )) || fail 'PostgreSQL did not accept a verified TLS connection.'
  sleep 1
done

cat >"$scratch/spec.json" <<'EOF'
{
  "forProvider": {
    "owner": "fixture-owner",
    "employees": [],
    "internal": "internal",
    "announcements": "announcements",
    "bridge": "fixture-bridge",
    "workspaces": "ActivePortalWorkspaces",
    "tokenRevision": 1
  },
  "managementPolicies": ["Observe", "Create", "Update"],
  "writeConnectionSecretToRef": {"name": "example-connection"}
}
EOF
install -m 0555 -- "$3" "$scratch/mattermost.test"
chmod 0444 -- "$scratch/spec.json" "$scratch/db/ca.crt"

# Supply the fixture password through the PostgreSQL client environment.
dsn="postgres://mattermost@127.0.0.1:5432/mattermost?sslmode=verify-full&sslrootcert=/run/db/ca.crt"
cat >"$scratch/mattermost.env" <<EOF
MM_CONFIG=$dsn
MM_SQLSETTINGS_DRIVERNAME=postgres
MM_SQLSETTINGS_DATASOURCE=$dsn
PGPASSWORD=$password
MM_SERVICESETTINGS_SITEURL=http://127.0.0.1:8065
MM_SERVICESETTINGS_LISTENADDRESS=127.0.0.1:8065
MM_SERVICESETTINGS_ENABLELOCALMODE=true
MM_SERVICESETTINGS_LOCALMODESOCKETLOCATION=/var/tmp/mattermost_local.socket
MM_SERVICESETTINGS_ENABLEUSERACCESSTOKENS=true
MM_EMAILSETTINGS_ENABLESIGNINWITHUSERNAME=true
MM_PLUGINSETTINGS_ENABLE=false
MM_LOGSETTINGS_ENABLEFILE=false
EOF

# The Go test starts and restarts Mattermost in the database's loopback-only network namespace.
runner=$(docker create --platform linux/amd64 --network "container:$database" --user 2000:2000 \
  --cap-drop ALL --security-opt no-new-privileges --workdir /mattermost \
  --tmpfs /var/tmp:rw,nosuid,nodev,noexec,mode=1777 \
  --mount "type=bind,source=$scratch/spec.json,target=/spec.json,readonly" \
  --mount "type=bind,source=$scratch/db/ca.crt,target=/run/db/ca.crt,readonly" \
  --mount "type=bind,source=$scratch/mattermost.test,target=/mattermost.test,readonly" \
  --env-file "$scratch/mattermost.env" --entrypoint /mattermost.test "$mattermost_image" \
  -test.run '^TestMattermostInstallation$' -test.v -test.timeout 4m)
docker start --attach "$runner" | tee "$scratch/test.log"
grep -Eq '^--- PASS: TestMattermostInstallation \(' "$scratch/test.log" ||
  fail 'The compiled binary did not pass TestMattermostInstallation.'
