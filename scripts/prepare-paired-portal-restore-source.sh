#!/usr/bin/env bash
# Produce private logical backups using only a disposable runner network.
set -euo pipefail
umask 077

refuse() {
  printf '%s\n' 'Paired restore source invocation refused.' >&2
  exit 1
}

run_id=${GITHUB_RUN_ID:-}
release_source=${PORTAL_PAIRED_RELEASE_SOURCE:-}
release_version=${PORTAL_PAIRED_RELEASE_VERSION:-}
[[ $# == 0 && ${GITHUB_REPOSITORY:-} == devantler-tech/platform &&
  ${GITHUB_EVENT_NAME:-} == workflow_dispatch && ${GITHUB_REF:-} == refs/heads/main &&
  ${GITHUB_RUN_ATTEMPT:-} == 1 && ${PORTAL_RESTORE_CONFIRM:-} == verify-portal-db-restore &&
  $run_id =~ ^[1-9][0-9]{0,19}$ && ${GITHUB_SHA:-} =~ ^[a-f0-9]{40}$ &&
  $release_source =~ ^[a-f0-9]{40}$ && $release_version =~ ^[0-9]{1,6}\.[0-9]{1,6}\.[0-9]{1,6}$ &&
  ${RUNNER_TEMP:-} == /* && -d $RUNNER_TEMP && -O $RUNNER_TEMP ]] || refuse

runner_root=$(cd -- "$RUNNER_TEMP" && pwd -P)
[[ $runner_root != / ]] || refuse
binary="$runner_root/verify-paired-fixture"
publication="$runner_root/paired-publication.json"
[[ -f $binary && -O $binary && -x $binary && ! -L $binary &&
  -f $publication && -O $publication && ! -L $publication ]] || refuse
portal_image=$(jq -er --arg source "$release_source" --arg version "$release_version" '
  select(.sourceRevision==$source and .version==$version and
    .publisherIdentity==("https://github.com/devantler-tech/business-site/.github/workflows/publish-runtime.yaml@refs/tags/v"+$version) and
    (.ciRunId|test("^[1-9][0-9]+$")) and (.publicationRunId|test("^[1-9][0-9]+$")))
  | .image | select(test("^ghcr[.]io/devantler-tech/business-site@sha256:[a-f0-9]{64}$"))
' "$publication") || refuse
[[ $portal_image =~ ^ghcr[.]io/devantler-tech/business-site@sha256:[a-f0-9]{64}$ ]] || refuse

archives="$runner_root/paired-fixture-archives"
[[ ! -e $archives && ! -L $archives ]] || refuse
scratch=$(mktemp -d "$runner_root/paired-source.XXXXXXXX")
phase=setup
result_owned=false
label="tech.devantler.paired-source=$run_id-${scratch##*.}"
name="paired-source-$run_id-${scratch##*.}"
network="$name"
database="$name-db"
identity="$name-identity"
volume_writer="$name-files"
identity_volume="$name-identity"
portal_volume="$name-portal"
identity_mount=--mount="source=$identity_volume,target=/seed-run"
portal_mount=--mount="source=$portal_volume,target=/portal-run"

# Keep mutable registry configuration and host credentials out of the fixture.
export DOCKER_CONFIG="$scratch/registry"
mkdir -- "$DOCKER_CONFIG"

remove_owned() {
  local kind=$1 found resource list_flags=-q failed=0
  local remove_args=()
  if [[ $kind == container ]]; then
    list_flags=-aq
    remove_args=(-fv)
  fi
  found=$(docker "$kind" ls "$list_flags" --filter "label=$label") || return 1
  while IFS= read -r resource; do
    if [[ -n $resource ]] && ! docker "$kind" rm "${remove_args[@]}" "$resource" >/dev/null 2>&1; then
      failed=1
    fi
  done <<<"$found"
  return "$failed"
}

cleanup() {
  local rc=$? kind
  trap - EXIT
  for kind in container volume network; do
    remove_owned "$kind" || rc=1
  done
  if ! rm -rf -- "$scratch"; then
    rc=1
  fi
  if ((rc != 0)); then
    if "$result_owned"; then
      rm -rf -- "$archives"
    fi
    printf 'Paired restore source failed during %s.\n' "$phase" >&2
  fi
  exit "$rc"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM
mkdir -- "$archives" || refuse
result_owned=true

postgres_image=docker.io/library/postgres@sha256:0115267ab5a509022df9319c77be365cef335adb71556c75f60f5360ee247e71
helper_image=docker.io/library/node@sha256:6bd9ab43c0ec0190ca7b2d193906cb8b7edf6e7f4afa43ddeccd6452710bffb5
identity_image=ghcr.io/zitadel/zitadel@sha256:1b30fea7ed88826dc0a98dacee4e2f2c8b05201fd26f5e4cb5386615b29f7638
database_host="source-db-$run_id"
identity_host="accounts-restore.portal-recovery-$run_id.svc.cluster.local"
guard_host="guard-restore.portal-recovery-$run_id.svc.cluster.local"
guard_edge="$name-guard-edge"
guard_edge_mount=--mount="source=$name-guard-edge,target=/run/fixture-edge"
guard_input_mount=--mount="source=$name-guard-reader,target=/run/fixture-guard"
portal_db="portal_restore_fixture_$run_id"

certificate() {
  local directory=$1 host=$2
  local short_name=${host%%.*}
  mkdir -- "$directory"
  openssl req -x509 -nodes -days 1 -newkey rsa:2048 -subj "/CN=Paired restore CA $short_name" \
    -keyout "$directory/ca.key" -out "$directory/ca.crt" >/dev/null 2>&1
  openssl req -new -nodes -newkey rsa:2048 -subj "/CN=$short_name" \
    -keyout "$directory/tls.key" -out "$directory/leaf.csr" >/dev/null 2>&1
  printf 'subjectAltName=DNS:%s\nextendedKeyUsage=serverAuth\n' "$host" >"$directory/leaf.ext"
  openssl x509 -req -days 1 -set_serial 1 -in "$directory/leaf.csr" -CA "$directory/ca.crt" -CAkey "$directory/ca.key" \
    -extfile "$directory/leaf.ext" -out "$directory/tls.crt" >/dev/null 2>&1
  rm -- "$directory/ca.key" "$directory/leaf.csr" "$directory/leaf.ext"
}

db_admin() {
  docker exec --user postgres -i "$database" psql --username=postgres --no-psqlrc --no-password --set ON_ERROR_STOP=1 "$@"
}

fixture_tool() {
  docker run --rm --interactive --label "$label" --network "$network" --user 1000:1000 --read-only \
    --cap-drop=ALL --security-opt no-new-privileges "$identity_mount" \
    --env "GITHUB_RUN_ID=$run_id" --env "GITHUB_SHA=$GITHUB_SHA" --env GITHUB_REPOSITORY=devantler-tech/platform \
    --env GITHUB_EVENT_NAME=workflow_dispatch --env GITHUB_REF=refs/heads/main --env GITHUB_RUN_ATTEMPT=1 \
    --env PORTAL_RESTORE_CONFIRM=verify-portal-db-restore --env RUNNER_TEMP=/seed-run --env PORTAL_PAIRED_FIXTURE_INSTANCE \
    "$helper_image" /seed-run/verify-paired-fixture "$@"
}

phase=certificates
certificate "$scratch/db-tls" "$database_host"
certificate "$scratch/identity-tls" "$identity_host"
certificate "$scratch/guard-tls" "$guard_host"
pg_password=$(openssl rand -hex 24)
identity_password=$(openssl rand -hex 24)
portal_owner_password=$(openssl rand -hex 24)
portal_runtime_password=$(openssl rand -hex 24)
printf '%s' "$(openssl rand -hex 16)" >"$scratch/identity-master"
printf 'Aa9!%s\n' "$(openssl rand -hex 18)" >"$scratch/customer-password"
initial_human_password="Aa9!$(openssl rand -hex 18)"
token_expiry=$(node -p 'new Date(Date.now() + 3600000).toISOString()')
printf 'POSTGRES_PASSWORD=%s\nPOSTGRES_INITDB_ARGS=--auth-host=scram-sha-256 --auth-local=trust\n' "$pg_password" >"$scratch/db.env"

phase=database
docker network create --internal --label "$label" "$network" >/dev/null
docker create --name "$database" --label "$label" --network "$network" --network-alias "$database_host" \
  --tmpfs /var/lib/postgresql:rw,size=512m --env-file "$scratch/db.env" --entrypoint sh "$postgres_image" -ec '
    chown -R postgres:postgres /run/fixture-tls
    chmod 600 /run/fixture-tls/tls.key
    exec /usr/local/bin/docker-entrypoint.sh postgres -c ssl=on -c ssl_cert_file=/run/fixture-tls/tls.crt -c ssl_key_file=/run/fixture-tls/tls.key
  ' >/dev/null
docker cp "$scratch/db-tls" "$database:/run/fixture-tls"
docker start "$database" >/dev/null
for ((poll = 0; poll < 30; poll++)); do
  if docker exec "$database" pg_isready -h 127.0.0.1 -q; then
    break
  fi
  sleep 1
done
((poll < 30))
{
  printf "CREATE ROLE zitadel LOGIN NOINHERIT PASSWORD '%s';\nCREATE DATABASE zitadel OWNER zitadel;\n" "$identity_password"
  printf "CREATE ROLE portal_migrator LOGIN NOINHERIT PASSWORD '%s';\n" "$portal_owner_password"
  printf "CREATE ROLE portal_runtime LOGIN NOINHERIT PASSWORD '%s';\nCREATE DATABASE %s OWNER portal_migrator;\n" "$portal_runtime_password" "$portal_db"
} | db_admin --quiet postgres >"$scratch/database-init.log" 2>&1

phase=source-inputs
docker volume create --driver local --label "$label" --opt type=tmpfs --opt device=tmpfs --opt o=size=96m,mode=0755 "$identity_volume" >/dev/null
docker volume create --driver local --label "$label" --opt type=tmpfs --opt device=tmpfs --opt o=size=8m,mode=0755 "$portal_volume" >/dev/null
docker volume create --driver local --label "$label" --opt type=tmpfs --opt device=tmpfs --opt o=size=8m,mode=0755 "$name-guard-edge" >/dev/null
docker volume create --driver local --label "$label" --opt type=tmpfs --opt device=tmpfs --opt o=size=8m,mode=0755 "$name-guard-reader" >/dev/null
docker run --detach --name "$volume_writer" --label "$label" --network none \
  "$identity_mount" "$portal_mount" "$guard_edge_mount" "$guard_input_mount" "$helper_image" sleep 300 >/dev/null
docker exec "$volume_writer" sh -ec 'mkdir -m 0750 /seed-run/paired-fixture-seed'
docker cp "$binary" "$volume_writer:/seed-run/verify-paired-fixture"
docker cp "$scratch/identity-tls" "$volume_writer:/seed-run/provider-tls"
docker cp "$scratch/identity-master" "$volume_writer:/seed-run/fixture-master"
docker cp "$scratch/identity-tls/ca.crt" "$volume_writer:/seed-run/paired-fixture-seed/source-ca.crt"
docker cp "$scratch/guard-tls/ca.crt" "$volume_writer:/seed-run/guard-ca.crt"
docker cp "$scratch/customer-password" "$volume_writer:/seed-run/paired-fixture-seed/source-user-password"
docker cp "$scratch/db-tls/ca.crt" "$volume_writer:/seed-run/pg-ca.crt"
docker cp "$scratch/db-tls/ca.crt" "$volume_writer:/portal-run/pg-ca.crt"
printf 'postgresql://portal_migrator:%s@%s:5432/%s?sslmode=verify-full&sslrootcert=/portal-run/pg-ca.crt\n' \
  "$portal_owner_password" "$database_host" "$portal_db" >"$scratch/migration.dsn"
printf '%s:5432:%s:portal_runtime:%s\n' "$database_host" "$portal_db" "$portal_runtime_password" >"$scratch/runtime.pgpass"
docker cp "$scratch/migration.dsn" "$volume_writer:/portal-run/migration.dsn"
docker cp "$scratch/runtime.pgpass" "$volume_writer:/portal-run/runtime.pgpass"
docker exec "$volume_writer" sh -ec '
  chown -R 1000:1000 /seed-run
  chmod 0755 /seed-run/provider-tls /seed-run/verify-paired-fixture
  chmod 0400 /seed-run/fixture-master /seed-run/provider-tls/tls.key /seed-run/paired-fixture-seed/source-user-password
  chmod 0444 /seed-run/provider-tls/tls.crt /seed-run/pg-ca.crt /seed-run/paired-fixture-seed/source-ca.crt
  chmod 0444 /seed-run/guard-ca.crt
  chown root:root /portal-run/pg-ca.crt
  chmod 0444 /portal-run/pg-ca.crt
  chown 1000:1000 /portal-run/migration.dsn /portal-run/runtime.pgpass
  chmod 0400 /portal-run/migration.dsn /portal-run/runtime.pgpass
'

phase=guard-route
fixture_tool --plan-paired-fixture-guard-edge >"$scratch/guard-edge.json"
edge_image=$(jq -er '.image | select(test("^docker[.]io/envoyproxy/envoy:distroless-v[0-9.]+@sha256:[a-f0-9]{64}$"))' "$scratch/guard-edge.json")
jq -e '.config' "$scratch/guard-edge.json" >"$scratch/envoy.json"
docker cp "$scratch/envoy.json" "$volume_writer:/run/fixture-edge/envoy.json"
docker cp "$scratch/guard-tls/tls.crt" "$volume_writer:/run/fixture-edge/tls.crt"
docker cp "$scratch/guard-tls/tls.key" "$volume_writer:/run/fixture-edge/tls.key"
docker exec "$volume_writer" sh -ec 'chown 1000:1000 /run/fixture-edge/* && chmod 0400 /run/fixture-edge/*'
docker run --detach --name "$guard_edge" --label "$label" --network "$network" --network-alias "$guard_host" \
  --user 1000:1000 --read-only --cap-drop=ALL --security-opt no-new-privileges "$guard_edge_mount,readonly" \
  "$edge_image" --config-path /run/fixture-edge/envoy.json --log-level warn >/dev/null
docker network inspect "$network" | jq -e --arg label "${label#*=}" '
  length == 1 and .[0].Internal == true and .[0].Labels["tech.devantler.paired-source"] == $label
' >/dev/null
guard_ip=$(docker container inspect "$guard_edge" | jq -er --arg label "${label#*=}" --arg network "$network" --arg host "$guard_host" '
  .[0] | select(.State.Running and .Config.Labels["tech.devantler.paired-source"] == $label) |
  .NetworkSettings.Networks | select(length == 1) | .[$network] |
  select(.Aliases | index($host)) | .IPAddress | select(length > 0)
')
guard_denylist=$(jq -n --arg address "$guard_ip" '$address' | fixture_tool --plan-paired-fixture-guard-denylist)

phase=identity
cat >"$scratch/identity.env" <<EOF
ZITADEL_PORT=443
ZITADEL_EXTERNALSECURE=true
ZITADEL_EXTERNALDOMAIN=$identity_host
ZITADEL_EXTERNALPORT=443
ZITADEL_DEFAULTINSTANCE_FEATURES_LOGINV2_REQUIRED=false
ZITADEL_TLS_ENABLED=true
ZITADEL_TLS_CERTPATH=/seed-run/provider-tls/tls.crt
ZITADEL_TLS_KEYPATH=/seed-run/provider-tls/tls.key
ZITADEL_DATABASE_POSTGRES_HOST=$database_host
ZITADEL_DATABASE_POSTGRES_PORT=5432
ZITADEL_DATABASE_POSTGRES_DATABASE=zitadel
ZITADEL_DATABASE_POSTGRES_USER_USERNAME=zitadel
ZITADEL_DATABASE_POSTGRES_USER_PASSWORD=$identity_password
ZITADEL_DATABASE_POSTGRES_USER_SSL_MODE=verify-full
ZITADEL_DATABASE_POSTGRES_USER_SSL_ROOTCERT=/seed-run/pg-ca.crt
ZITADEL_DATABASE_POSTGRES_ADMIN_USERNAME=postgres
ZITADEL_DATABASE_POSTGRES_ADMIN_PASSWORD=$pg_password
ZITADEL_DATABASE_POSTGRES_ADMIN_SSL_MODE=verify-full
ZITADEL_DATABASE_POSTGRES_ADMIN_SSL_ROOTCERT=/seed-run/pg-ca.crt
ZITADEL_FIRSTINSTANCE_ORG_NAME=Paired restore fixture $run_id
ZITADEL_FIRSTINSTANCE_ORG_HUMAN_USERNAME=fixture-user
ZITADEL_FIRSTINSTANCE_ORG_HUMAN_PASSWORD=$initial_human_password
ZITADEL_FIRSTINSTANCE_ORG_HUMAN_PASSWORDCHANGEREQUIRED=false
ZITADEL_FIRSTINSTANCE_ORG_MACHINE_MACHINE_USERNAME=fixture-bootstrap
ZITADEL_FIRSTINSTANCE_ORG_MACHINE_MACHINE_NAME=Fixture bootstrap
ZITADEL_FIRSTINSTANCE_ORG_MACHINE_PAT_EXPIRATIONDATE=$token_expiry
ZITADEL_FIRSTINSTANCE_PATPATH=/seed-run/paired-fixture-seed/source-owner.pat
ZITADEL_HTTPCLIENT_DENYLIST=$guard_denylist
ZITADEL_HTTPCLIENT_MAXREDIRECTS=0
SSL_CERT_FILE=/seed-run/guard-ca.crt
EOF
docker run --detach --name "$identity" --label "$label" --network "$network" --network-alias "$identity_host" \
  --user 1000:1000 --read-only --cap-drop=ALL --security-opt no-new-privileges \
  --env-file "$scratch/identity.env" "$identity_mount" "$identity_image" \
  start-from-init --masterkeyFile /seed-run/fixture-master --tlsMode enabled >/dev/null

docker run --rm --label "$label" --network "$network" --user 1000:1000 --read-only \
  --cap-drop=ALL --security-opt no-new-privileges --env "FIXTURE_IDENTITY_HOST=$identity_host" "$identity_mount,readonly" \
  "$helper_image" node -e '
    const fs = require("node:fs");
    const https = require("node:https");
    const host = process.env.FIXTURE_IDENTITY_HOST;
    const ca = fs.readFileSync("/seed-run/paired-fixture-seed/source-ca.crt");
    function discover() {
      return new Promise((resolve, reject) => {
        const request = https.get({hostname: host, port: 443, path: "/.well-known/openid-configuration",
          headers: {host}, ca, timeout: 1000}, response => {
          let data = "";
          response.setEncoding("utf8").on("data", chunk => data += chunk).on("end", () => {
            try { resolve(response.statusCode === 200 && JSON.parse(data).issuer === "https://" + host); }
            catch { resolve(false); }
          });
        });
        request.on("timeout", () => request.destroy(new Error("Discovery timed out"))).on("error", reject);
      });
    }
    (async () => {
      for (let attempt = 0; attempt < 30; attempt++) {
        try {
          if (fs.statSync("/seed-run/paired-fixture-seed/source-owner.pat").size === 0) throw Error();
          if (await discover()) return;
        } catch { }
        await new Promise(resolve => setTimeout(resolve, 1000));
      }
      process.exitCode = 1;
    })();
  ' >/dev/null 2>&1
docker exec "$volume_writer" chmod 0400 /seed-run/paired-fixture-seed/source-owner.pat

phase=fictional-routing
fixture_tool --seed-paired-fixture-users >"$scratch/users.json"
fixture_tool --prepare-paired-fixture-dex-client

phase=guard-authority
instance=$(db_admin -At zitadel -c 'SELECT id FROM projections.instances' 2>"$scratch/guard-authority.log")
[[ $instance =~ ^[1-9][0-9]{0,19}$ ]]
PORTAL_PAIRED_FIXTURE_INSTANCE="$instance" fixture_tool --prepare-paired-fixture-guard \
  <"$scratch/users.json" >"$scratch/guard-authorities.json"
jq -e '.reader' "$scratch/guard-authorities.json" >"$scratch/guard-reader.json"
docker cp "$scratch/guard-reader.json" "$volume_writer:/run/fixture-guard/guard-reader.json"
docker cp "$scratch/identity-tls/ca.crt" "$volume_writer:/run/fixture-guard/provider-ca.crt"
docker exec "$volume_writer" sh -ec 'chown 1000:1000 /run/fixture-guard/* && chmod 0400 /run/fixture-guard/*'
docker run --rm --label "$label" --platform linux/amd64 --network "$network" --user 1000:1000 --read-only \
  --cap-drop=ALL --security-opt no-new-privileges "$guard_input_mount,readonly" \
  --env SSL_CERT_FILE=/run/fixture-guard/provider-ca.crt --entrypoint /app/business-site "$portal_image" \
  --verify-customer-grant-guard-projection /run/fixture-guard/guard-reader.json >"$scratch/guard-verification.log" 2>&1

phase=portal-routing
fixture_tool --plan-paired-fixture-portal-data <"$scratch/users.json" >"$scratch/portal-plan.json"
jq -e --arg db "$portal_db" --arg run "$run_id" '
  .database==$db and .issuer==("https://dex-restore.portal-recovery-"+$run+".svc.cluster.local")
' "$scratch/portal-plan.json" >/dev/null
jq -er '.seedSql | select(length>0)' "$scratch/portal-plan.json" >"$scratch/seed.sql"
jq -er '.verifySql | select(length>0)' "$scratch/portal-plan.json" >"$scratch/verify.sql"

phase=migrate-source
docker run --rm --label "$label" --platform linux/amd64 --network "$network" --user 1000:1000 --read-only \
  --cap-drop=ALL --security-opt no-new-privileges --tmpfs /tmp:rw,noexec,size=16m,uid=1000,gid=1000,mode=0700 \
  "$portal_mount,readonly" --entrypoint /app/business-site "$portal_image" \
  --migrate --migration-database-file /portal-run/migration.dsn --runtime-role portal_runtime >"$scratch/migration.log" 2>&1

phase=seed-source
# Run the seeding in the same constrained migration role and over verified TLS.
printf '%s:5432:%s:portal_migrator:%s\n' "$database_host" "$portal_db" "$portal_owner_password" >"$scratch/migrator.pgpass"
docker cp "$scratch/migrator.pgpass" "$volume_writer:/portal-run/migrator.pgpass"
docker exec "$volume_writer" sh -ec 'chown 1000:1000 /portal-run/migrator.pgpass; chmod 0400 /portal-run/migrator.pgpass'
portal_psql() {
  local role=$1 passfile=$2
  docker run --rm --interactive --label "$label" --network "$network" --user 1000:1000 --read-only \
    --cap-drop=ALL --security-opt no-new-privileges "$portal_mount,readonly" \
    --env "PGPASSFILE=/portal-run/$passfile" --env "PGHOST=$database_host" --env "PGUSER=$role" --env "PGDATABASE=$portal_db" \
    --env PGSSLMODE=verify-full --env PGSSLROOTCERT=/portal-run/pg-ca.crt "$postgres_image" \
    psql --no-password --no-psqlrc --set ON_ERROR_STOP=1 --tuples-only --no-align --quiet
}
portal_psql portal_migrator migrator.pgpass <"$scratch/seed.sql" >"$scratch/seed.log" 2>&1
portal_psql portal_runtime runtime.pgpass <"$scratch/verify.sql" >"$scratch/verify.log" 2>&1
grep -qx 't' "$scratch/verify.log"
fixture_tool --retire-paired-fixture-bootstrap
docker stop "$identity" >/dev/null

phase=archives
for pair in "$portal_db:portal.dump" zitadel:customer-identity.dump; do
  docker exec --user postgres "$database" pg_dump --username=postgres --no-password --format=custom "${pair%%:*}" \
    >"$archives/${pair#*:}" 2>"$scratch/archive.log"
  [[ -s "$archives/${pair#*:}" ]]
  [[ $(head -c 5 "$archives/${pair#*:}") == PGDMP ]]
  [[ $(wc -c <"$archives/${pair#*:}") -le 16777216 ]]
done
cp -- "$scratch/users.json" "$archives/users.json"
cp -- "$scratch/customer-password" "$archives/customer-password"
cp -- "$scratch/identity-master" "$archives/identity-master"
cp -R -- "$scratch/identity-tls" "$archives/identity-tls"
cp -- "$scratch/guard-authorities.json" "$archives/guard-authorities.json"
docker exec "$volume_writer" cat /seed-run/paired-fixture-dex.json >"$archives/dex-client.json"
openssl dgst -sha256 -r "$archives/portal.dump" "$archives/customer-identity.dump" \
  "$archives/dex-client.json" "$archives/guard-authorities.json" "$archives/users.json" | (
  read -r portal_digest _
  read -r identity_digest _
  read -r dex_client_digest _
  read -r guard_digest _
  read -r users_digest _
  jq -n --arg run "$run_id" --arg source "$release_source" --arg image "$portal_image" \
    --arg portal "$portal_digest" --arg identity "$identity_digest" --arg dex_client "$dex_client_digest" \
    --arg guard "$guard_digest" --arg users "$users_digest" \
    '{run:$run, sourceRevision:$source, image:$image, portalSha256:$portal, identitySha256:$identity, dexClientSha256:$dex_client, guardSha256:$guard, usersSha256:$users}'
) >"$archives/receipt.json"
printf '%s\n' 'Prepared both fictional recovery archives and their run-bound receipt.'
