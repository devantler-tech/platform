#!/usr/bin/env bash
# Two made-up hosted projects back up and restore with the manifests that
# scripts/new-hosted-backup.sh writes (#8236). Each has its own bucket and key.
#
#   1. Each database is backed up, changed, and restored in an empty container
#      that holds only the project's own key, up to its last change.
#   2. Neither key can list, read, change or delete anything in the other
#      project's bucket or in the platform's common bucket.
#   3. A key that opens every bucket fails the checks of step 2, so they notice
#      a key that reaches too far.
#
# PostgreSQL and its backup tools are the pinned production image. The object
# store is the pinned local stand-in for R2, so this proves the setup and not
# Cloudflare: docs/TENANTS.md section 10 repeats the refusals with the real key.
# Needs Docker and image pulls. It uses no cluster and no real credential.
set -euo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd -P)"
work="$(mktemp -d)"
run="hosted-backup-test-$$"
fail() {
  printf 'FAIL: %s\n' "$1" >&2
  exit 1
}
# shellcheck disable=SC2317,SC2329 # Invoked by the trap.
cleanup() {
  local containers
  containers="$(docker ps -aq --filter "label=run=$run")"
  # shellcheck disable=SC2086 # One argument per container.
  [[ -z "$containers" ]] || docker rm -fv $containers >/dev/null
  docker network rm "$run" >/dev/null 2>&1 || true
  rm -rf -- "$work"
}
trap cleanup EXIT

postgres="$(yq -er '.spec.imageName' "$root/k8s/bases/apps/customer-identity/cluster.yaml")"
store="$(yq -er '.spec.template.spec.containers[0].image' "$root/k8s/providers/docker/infrastructure/controllers/minio/deployment.yaml")"
readonly projects=(harbour orchard) common=platform-backups
random() { openssl rand -hex 16; }

# The manifests, exactly as an operator gets them.
mkdir -p "$work/repo/k8s/providers/hetzner/apps/openbao"
for project in "${projects[@]}"; do
  bash "$root/scripts/new-hosted-backup.sh" "$project" "$work/repo" >"$work/$project.next"
done
tenants="$work/repo/k8s/providers/hetzner/apps/tenants"

# OpenBao holds one key per project. Each key opens the bucket that the
# operator's instructions declare for that project, and no other.
printf '{}' >"$work/openbao.json"
identities="$(jq -cn --arg id "$(random)" --arg secret "$(random)" \
  '[{name:"wide",credentials:[{accessKey:$id,secretKey:$secret}],actions:["Admin","Read","List","Tagging","Write"]}]')"
for project in "${projects[@]}"; do
  bucket="$(sed -n '/^---$/,/^ *and this/p' "$work/$project.next" | sed '/^ *and this/,$d' | yq -er 'select(.kind == "R2Bucket") | .spec.forProvider.name')"
  id="$(random)" secret="$(random)"
  jq --arg path "apps/$project/backup/r2" --arg id "$id" --arg secret "$secret" \
    '.[$path] = {access_key_id: $id, secret_access_key: $secret}' "$work/openbao.json" >"$work/next.json"
  mv "$work/next.json" "$work/openbao.json"
  identities="$(jq -c --arg name "$project" --arg id "$id" --arg secret "$secret" --arg bucket "$bucket" \
    '. + [{name:$name,credentials:[{accessKey:$id,secretKey:$secret}],actions:(["Read","List","Tagging","Write"] | map(. + ":" + $bucket))}]' <<<"$identities")"
done
jq -n --argjson identities "$identities" '{identities:$identities}' >"$work/s3.json"
chmod 644 "$work/s3.json"

# shellcheck source=/dev/null
source "${root}/scripts/tests/lib/pinned-download.shlib"
docker_download pull --quiet "${postgres}" >/dev/null || fail "${postgres} was not downloaded"
docker_download pull --quiet "${store}" >/dev/null || fail "${store} was not downloaded"
docker network create "$run" >/dev/null
docker create --pull=never --label "run=$run" --network "$run" --network-alias s3 --publish 127.0.0.1::9000 \
  --entrypoint /usr/bin/weed "$store" \
  -logtostderr=true server -dir=/data -filer -s3 -ip=127.0.0.1 -ip.bind=127.0.0.1 -s3.ip.bind=0.0.0.0 \
  -s3.port=9000 -s3.config=/s3.json -s3.iam=false -s3.port.iceberg=0 -s3.port.lance=0 \
  -master.telemetry=false -master.volumeSizeLimitMB=64 -volume.max=20 >"$work/store"
docker cp "$work/s3.json" "$(cat "$work/store"):/s3.json" >/dev/null
docker start "$(cat "$work/store")" >/dev/null
endpoint="http://$(docker port "$(cat "$work/store")" 9000/tcp | head -n 1)"

# request <identity> <method> <path and query> [curl options]: prints the HTTP
# status and leaves the answer in $work/answer.
request() {
  local identity="$1" method="$2" target="$3" key
  shift 3
  key="$(jq -er --arg name "$identity" '.identities[] | select(.name == $name).credentials[0] | .accessKey + ":" + .secretKey' "$work/s3.json")"
  curl --silent --max-time 30 --aws-sigv4 'aws:amz:us-east-1:s3' --user "$key" --request "$method" \
    --output "$work/answer" --write-out '%{http_code}' "$@" "$endpoint/$target"
}
for ((attempt = 0; ; attempt++)); do
  [[ "$(request wide PUT "$common" || true)" != 200 ]] || break
  ((attempt < 60)) || {
    docker logs --tail 20 "$(cat "$work/store")" >&2
    fail 'the object store did not start'
  }
  sleep 1
done
[[ "$(request wide PUT "$common/cnpg/umami-db/object" --data-binary common)" == 200 ]] || fail 'could not fill the common bucket'

# load <project>: reads the project's manifests the way the cluster does. The
# database gets the Secret keys its ObjectStore names, from the ExternalSecret
# that writes that Secret, from the OpenBao path it reads.
load() {
  local object="$tenants/$1/object-store.yaml" external="$tenants/$1/external-secret-db-backup.yaml" field variable name path value
  destination="$(yq -er '.spec.configuration.destinationPath' "$object")"
  bucket="${destination#s3://}"
  bucket="${bucket%%/*}"
  [[ "$(yq -er '.spec.configuration.endpointURL' "$object")" == "\${r2_endpoint}" ]] || fail "$1 does not use the platform's endpoint"
  : >"$work/$1.env"
  while read -r field variable; do
    [[ "$(yq -er ".spec.configuration.s3Credentials.$field.name" "$object")" == "$(yq -er '.spec.target.name' "$external")" ]] ||
      fail "the ObjectStore of $1 names another Secret than its ExternalSecret writes"
    name="$(yq -er ".spec.configuration.s3Credentials.$field.key" "$object")"
    [[ "$(NAME="$name" yq -er '.spec.target.template.data[strenv(NAME)]' "$external")" == "{{ .$name }}" ]] ||
      fail "the Secret of $1 does not carry $name"
    path="$(NAME="$name" yq -o=json -I=0 -e '.spec.data[] | select(.secretKey == strenv(NAME)) | .remoteRef' "$external")"
    value="$(jq -er --argjson ref "$path" '.[$ref.key][$ref.property]' "$work/openbao.json")" || fail "OpenBao has no $name for $1"
    printf '%s=%s\n' "$variable" "$value" >>"$work/$1.env"
  done <<'FIELDS'
accessKeyId AWS_ACCESS_KEY_ID
secretAccessKey AWS_SECRET_ACCESS_KEY
FIELDS
  # R2 takes the region "auto". The local store wants a real one.
  name="$(yq -er '.spec.configuration.s3Credentials.region.key' "$object")"
  [[ "$(NAME="$name" yq -er '.spec.target.template.data[strenv(NAME)]' "$external")" == auto ]] || fail "the Secret of $1 carries no region"
  printf 'AWS_DEFAULT_REGION=us-east-1\n' >>"$work/$1.env"
}

# database <name> <project whose key it holds>: an empty container with one key.
database() {
  docker run --pull=never -d --label "run=$run" --network "$run" --name "$run-$1" --env-file "$work/$2.env" \
    --entrypoint sleep "$postgres" 900 >/dev/null
}
in_database() { docker exec -i "$run-$1" bash -euc "$2"; }
query() { docker exec -i "$run-$1" psql -h /tmp -U postgres -AtXqv ON_ERROR_STOP=1 -c "$2"; }
# shellcheck disable=SC2016 # Expands in the container.
readonly tools='export PATH="$PATH:/usr/lib/postgresql/18/bin"; '
start="$tools"'pg_ctl -D /tmp/data -w -t 90 -l /tmp/log start >/dev/null || { cat /tmp/log >&2; exit 1; }'
readonly start
readonly s3='--endpoint-url http://s3:9000'

for project in "${projects[@]}"; do
  load "$project"
  server="$project-db"
  [[ "$(request wide PUT "$bucket")" == 200 ]] || fail "could not create the bucket $bucket"

  database "$project" "$project"
  in_database "$project" "$tools"'initdb -A trust -D /tmp/data -U postgres >/dev/null
    cat >>/tmp/data/postgresql.conf' <<CONF
listen_addresses = ''
unix_socket_directories = '/tmp'
archive_mode = on
archive_command = 'barman-cloud-wal-archive --gzip $s3 $destination $server %p'
CONF
  in_database "$project" "$start"
  query "$project" "CREATE TABLE orders (item text); INSERT INTO orders VALUES ('$project before the backup')"
  in_database "$project" "barman-cloud-backup --gzip --immediate-checkpoint -h /tmp -U postgres $s3 $destination $server >/tmp/backup 2>&1 || { cat /tmp/backup >&2; exit 1; }"
  query "$project" "INSERT INTO orders VALUES ('$project after the backup')"
  segment="$(query "$project" 'SELECT pg_walfile_name(pg_current_wal_lsn())')"
  query "$project" 'SELECT pg_switch_wal()' >/dev/null
  for ((attempt = 0; ; attempt++)); do
    archived="$(query "$project" 'SELECT last_archived_wal FROM pg_stat_archiver')"
    [[ ! "$archived" < "$segment" ]] && break
    ((attempt < 60)) || fail "$project did not archive its last change"
    sleep 1
  done
  docker rm -fv "$run-$project" >/dev/null
done

# restore <name> <project whose key it holds> <project to restore>
restore() {
  load "$3"
  database "$1" "$2"
  in_database "$1" "barman-cloud-restore $s3 $destination $3-db \"\$(barman-cloud-backup-list --format json $s3 $destination $3-db | sed -n 's/.*\"backup_id\": \"\([^\"]*\)\".*/\1/p' | tail -n 1)\" /tmp/data"
}
for project in "${projects[@]}"; do
  restore "$project-restored" "$project" "$project" || fail "$project could not be restored with its own key"
  in_database "$project-restored" "cat >>/tmp/data/postgresql.conf; touch /tmp/data/recovery.signal" <<CONF
archive_mode = off
restore_command = 'barman-cloud-wal-restore $s3 $destination $project-db %f %p'
recovery_target_timeline = 'latest'
CONF
  in_database "$project-restored" "$start"
  for ((attempt = 0; ; attempt++)); do
    [[ "$(query "$project-restored" 'SELECT pg_is_in_recovery()')" != f ]] || break
    ((attempt < 60)) || fail "the restored $project did not finish its recovery"
    sleep 1
  done
  [[ "$(query "$project-restored" 'SELECT item FROM orders ORDER BY item DESC')" == "$project before the backup"$'\n'"$project after the backup" ]] ||
    fail "the restored $project does not hold its rows"
done
printf 'PASS: each project is restored up to its last change with only its own key\n'

# contents <bucket>: every object with its size, checksum and time of writing.
contents() {
  [[ "$(request wide GET "$1?list-type=2")" == 200 ]] || fail "could not list $1"
  yq -p=xml -o=json '.ListBucketResult' "$work/answer" |
    jq -ec '[.Contents] | flatten | map({Key, Size, ETag, LastModified}) | sort_by(.Key) | select(length > 0 and all(.[]; .Key != null and .ETag != null))' ||
    fail "$1 holds no readable list of objects"
}

# reach <identity> <own bucket> <other bucket> <object in it>: tries everything
# a key could do to the other bucket, and prints each action that is not refused.
# The destructive ones come last, so that every action meets an existing object.
reach() {
  local name method target status
  printf 'planted' >"$work/body"
  printf '<Delete><Object><Key>%s</Key></Object></Delete>' "$4" >"$work/delete.xml"
  while read -r name method target; do
    case "$name" in
      overwrite | add) status="$(request "$1" "$method" "$target" --data-binary "@$work/body")" ;;
      copy-out) status="$(request "$1" "$method" "$target" --header "x-amz-copy-source: /$3/$4")" ;;
      copy-in) status="$(request "$1" "$method" "$target" --header "x-amz-copy-source: /$2/planted")" ;;
      delete-many) status="$(request "$1" "$method" "$target" --data-binary "@$work/delete.xml" \
        --header "content-md5: $(openssl dgst -md5 -binary "$work/delete.xml" | base64)")" ;;
      *) status="$(request "$1" "$method" "$target")" ;;
    esac
    # Only the store's own refusal counts. Any other error proves nothing. A
    # deletion of several objects is refused per object, in an answer with 200.
    [[ "$name" != delete-many || "$status" != 200 ]] || grep -q '<Deleted>' "$work/answer" || status=403
    if [[ "$status" != 403 ]] || ! grep -q AccessDenied "$work/answer"; then
      printf '%s:%s\n' "$name" "$status"
    fi
  done <<ACTIONS
list GET $3?list-type=2
read GET $3/$4
copy-out PUT $2/taken
copy-in PUT $3/planted
add PUT $3/planted
start-upload POST $3/planted?uploads=
overwrite PUT $3/$4
delete DELETE $3/$4
delete-many POST $3?delete=
delete-bucket DELETE $3
ACTIONS
}
readonly actions=10

first_object() { jq -r '[.[].Key | select(endswith("data.tar.gz"))][0] // .[0].Key' <<<"$1"; }
for project in "${projects[@]}"; do
  load "$project"
  own="$bucket"
  # The same key works on its own bucket, so a refusal is not a broken key.
  [[ "$(request "$project" PUT "$own/planted" --data-binary own)" == 200 && "$(request "$project" GET "$own/planted")" == 200 ]] ||
    fail "$project cannot use its own bucket"
  for other in "${projects[@]}" "$common"; do
    [[ "$other" != "$project" ]] || continue
    target="$common"
    if [[ "$other" != "$common" ]]; then
      load "$other"
      target="$bucket"
    fi
    before="$(contents "$target")"
    allowed="$(reach "$project" "$own" "$target" "$(first_object "$before")")"
    [[ -z "$allowed" ]] || fail "the key of $project reaches $target: ${allowed//$'\n'/, }"
    [[ "$(contents "$target")" == "$before" ]] || fail "$target changed under the key of $project"
  done
  [[ "$(request "$project" DELETE "$own/planted")" == 204 ]] || fail "$project cannot delete in its own bucket"
done
if restore stolen "${projects[0]}" "${projects[1]}" >"$work/stolen" 2>&1; then
  fail "${projects[0]} restored the database of ${projects[1]}"
fi
grep -Eqi 'AccessDenied|Access Denied|403|Forbidden' "$work/stolen" || {
  cat "$work/stolen" >&2
  fail 'the refused restore failed for another reason'
}
printf 'PASS: no key can list, read, change or delete the backups of another project or the platform\n'

# The control: with a key for every bucket, no action may count as refused.
load "${projects[1]}"
[[ "$(request wide PUT "$common/planted" --data-binary own)" == 200 ]] || fail 'could not prepare the control'
allowed="$(reach wide "$common" "$bucket" "$(first_object "$(contents "$bucket")")")"
[[ "$(grep -c . <<<"$allowed")" == "$actions" ]] || fail "the check overlooks a key that reaches too far: ${allowed//$'\n'/, }"
printf 'PASS: a key for every bucket is noticed for each of %s actions\n' "$actions"
