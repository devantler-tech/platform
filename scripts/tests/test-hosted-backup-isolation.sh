#!/usr/bin/env bash
# Every hosted project backs up its database to its own bucket with its own key,
# so one project can never reach another project's backups (#8236). The common
# backup key opens every shared consumer's backups. That key and every other
# project's key must stay out of a project's directory. No cluster policy covers this: the platform applies these
# directories itself, and platform-applied secrets may read any path.
#
# The bucket deletes every object 29 days after it was written, for running
# projects too. So the database keeps a recovery window of 1 to 21 days: its
# oldest needed backup is then about a week from deletion, which is the time left
# to repair failing backups (#7926).
set -euo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd -P)"
work="$(mktemp -d)"
trap 'rm -rf -- "$work"' EXIT

# backup_findings <directory>: prints one line per rule a project under any
# apps/tenants/ breaks. Returns 2 if a manifest cannot be read, so an error never
# counts as "no findings".
backup_findings() {
  local file project documents files
  files="$(find "$1" -type f -path '*/apps/tenants/*/*' \( -name '*.yaml' -o -name '*.yml' \))" || return 2
  [[ -n "$files" ]] || return 0
  while IFS= read -r file; do
    project="${file##*/apps/tenants/}"
    project="${project%%/*}"
    # Devantler Tech's own portal, not a customer's project.
    [[ "$project" != business-site ]] || continue
    documents="$(yq -o=json -I=0 '.' "$file")" || return 2
    jq -r --arg project "$project" '
      # A list is a patch file, held to the same rules.
      (if type == "array" then {patch: .} else . end)
      | select(type == "object")
      | (.metadata.name // "") as $name
      # Every text value, so that inline patches count too.
      | [.. | strings] as $texts
      | [$texts[] | select(test("(^|\\n)[^#\\n]*retentionPolicy"))] as $patchedWindows
      | (
          select(
            ($texts | any(test("infrastructure/backup(/|\\b)|r2_recovery_credential")))
            or (.kind == "ExternalSecret" and ($texts | any(test("(^|/)infrastructure/?$"))))
          )
          | "\($project)/\($name): reads the common backup key, want apps/\($project)/backup/r2"
        ),
        (
          (if .kind == "ExternalSecret" then "apps/([^/\\s]+)" else "apps/([^/\\s]+)/backup" end) as $path
          | [$texts[] | scan($path)[0] | select(. != $project)]
          | unique[]
          | "\($project)/\($name): reads secrets of \(.), want apps/\($project)/"
        ),
        (
          # The Wedding bucket predates the naming rule and deletes nothing by age.
          (if $project == "wedding-app" then "wedding-db-backups" else "\($project)-db-backups" end) as $bucket
          | [$texts[] | scan("s3://([^/\\s\"\u0027]*)")[0] | select(. != $bucket)]
          | unique[]
          | "\($project)/\($name): backs up to the bucket \"\(.)\", want \($bucket)"
        ),
        (
          select($patchedWindows != [])
          | "\($project)/\($name): sets retentionPolicy in a patch, want it in the ObjectStore"
        ),
        (
          select(.kind == "ObjectStore" and $project != "wedding-app")
          | (
              select((.spec.configuration.destinationPath // "") | startswith("s3://") | not)
              | "\($project)/\($name): names no bucket, want s3://\($project)-db-backups/"
            ),
            (
              (.spec.retentionPolicy // "") as $window
              | select(($window | test("^[1-9][0-9]{0,2}d$") | not) or ($window | rtrimstr("d") | tonumber) > 21)
              | "\($project)/\($name): retentionPolicy is \"\($window)\", want 1d to 21d"
            )
        )
    ' <<<"$documents" || return 2
  done <<<"$files"
}

findings="$(backup_findings "$root/k8s")" || {
  printf 'FAIL: a manifest of a hosted project cannot be read\n' >&2
  exit 1
}
if [[ -n "$findings" ]]; then
  printf 'FAIL: hosted projects must back up on their own (docs/TENANTS.md, section 10):\n%s\n' "$findings" >&2
  exit 1
fi
printf 'PASS: every hosted project backs up with its own bucket, key and window\n'

# expect <refused|allowed|error> <description> <project>, with the manifest on stdin
expect() {
  local got=allowed out
  rm -rf -- "$work/k8s"
  mkdir -p "$work/k8s/bases/apps/tenants/$3"
  cat >"$work/k8s/bases/apps/tenants/$3/case.yaml"
  out="$(backup_findings "$work/k8s" 2>/dev/null)" || got=error
  [[ "$got" == error || -z "$out" ]] || got=refused
  if [[ "$got" != "$1" ]]; then
    printf 'FAIL: %s: got %s, want %s\n' "$2" "$got" "$1" >&2
    exit 1
  fi
}
store() { # <destination> <line under spec>
  printf 'kind: ObjectStore\nmetadata: {name: db}\nspec:\n  %s\n  configuration:\n    destinationPath: %s\n' "$2" "$1"
}
secret() { # <OpenBao path>
  printf 'kind: ExternalSecret\nmetadata: {name: backup}\nspec:\n  data:\n    - remoteRef: {key: "%s", property: access_key_id}\n' "$1"
}

own=s3://case-db-backups/case-db
store "$own" 'retentionPolicy: 21d' | expect allowed 'its own bucket and the longest window' case
store "$own" 'retentionPolicy: 7d' | expect allowed 'a short window' case
store "$own" 'retentionPolicy: 22d' | expect refused 'one day too long' case
store "$own" 'serverName: case' | expect refused 'no window' case
store "$own" 'retentionPolicy: 0d' | expect refused 'no days' case
store "$own" 'retentionPolicy: 4w' | expect refused 'a window in weeks' case
# shellcheck disable=SC2016 # Flux fills in the bucket name, not this script.
store 's3://${r2_bucket}/hosted-projects/case' 'retentionPolicy: 21d' | expect refused 'the common bucket' case
store s3://other-db-backups/case 'retentionPolicy: 21d' | expect refused "another project's bucket" case
store s3://case-db-backups-2/case 'retentionPolicy: 21d' | expect refused 'a longer bucket name' case
store s3://wedding-db-backups/cnpg/wedding-db 'retentionPolicy: 30d' | expect allowed 'the Wedding bucket' wedding-app
store s3://wedding-db-backups/cnpg/wedding-db 'retentionPolicy: 30d' | expect refused 'the Wedding bucket for another project' case

secret apps/case/backup/r2 | expect allowed 'its own key' case
printf 'kind: Kustomization\nspec:\n  dependsOn:\n    - name: infrastructure\n' | expect allowed 'a dependency on the platform' case
secret infrastructure/backup/r2 | expect refused 'the common key' case
secret apps/other/backup/r2 | expect refused "another project's key" case
secret secret/data/apps/other/backup/r2 | expect refused "another project's key by its full path" case
secret apps/case-2/backup/r2 | expect refused "a longer project name's key" case
secret apps/wedding-app/backup/r2 | expect refused 'the Wedding key left in a copied manifest' case
secret secret/data/infrastructure/backup/r2 | expect refused 'the common key by its full path' case
secret infrastructure | expect refused 'every platform secret' case
# shellcheck disable=SC2016 # As above.
secret '${r2_recovery_credential}' | expect refused 'the common key through its Flux variable' case
secret infrastructure/backup/r2 | expect refused 'the common key for Wedding' wedding-app
secret infrastructure/backup/r2 | expect allowed "Devantler Tech's own portal" business-site
{
  secret apps/case/backup/r2
  printf -- '---\n'
  secret infrastructure/backup/r2
} | expect refused 'the common key in a later document' case
patch() { # <value set by an inline patch> [field]
  printf 'kind: Kustomization\npatches:\n  - target: {kind: ExternalSecret}\n    patch: |\n      - op: replace\n        path: %s\n        value: %s\n' "${2:-/spec/value}" "$1"
}
patch apps/case/backup/r2 | expect allowed 'a patch to its own key' case
patch s3://case-db-backups/case-db | expect allowed 'a patch to its own bucket' case
patch infrastructure/backup/r2 | expect refused 'a patch to the common key' case
patch apps/other/backup/r2 | expect refused "a patch to another project's key" case
patch s3://other-db-backups/case | expect refused "a patch to another project's bucket" case
patch 30d /spec/retentionPolicy | expect refused 'a patched window' case
printf -- '- op: replace\n  path: /x\n  value: s3://other-db-backups/case\n' | expect refused "a patch file to another project's bucket" case
printf -- '- op: replace\n  path: /spec/retentionPolicy\n  value: 60d\n' | expect refused 'a patch file with a longer window' case
printf 'kind: ObjectStore\nmetadata: {name: db}\nspec: {retentionPolicy: 7d}\n' | expect refused 'no bucket' case
printf 'kind: ObjectStore\n  bad: [\n' | expect error 'an unreadable manifest' case
printf 'PASS: shared buckets, shared keys and windows the bucket would cut short are refused\n'

# setup_findings <repository root>: prints what is missing before the databases
# of the hosted projects make backups. Without any one of these a database runs,
# and nobody notices that it has none, or that server maintenance now refuses to
# start. It reads what production applies, so a file nobody lists and a patch
# count for what they are. Returns 2 if a manifest cannot be read.
setup_findings() {
  local job="$1/k8s/bases/infrastructure/openbao/config/job.yaml" maintenance="$1/scripts/migrate-longhorn-v2/host_reboot.go"
  local files file project rendered applied written policies policy databases database
  files="$(find "$1/k8s" -type f -path '*/apps/tenants/*/*' \( -name '*.yaml' -o -name '*.yml' \))" || return 2
  policies="$(yq -er '.. | select(tag == "!!str")' "$job")" || return 2
  rendered="$(kubectl kustomize "$1/k8s/providers/hetzner/apps")" || return 2
  # A file, since Linux takes no argument of this size.
  applied="$work/applied.json"
  yq -o=json -I=0 'select(. != null)' <<<"$rendered" | jq -s '.' >"$applied" || return 2
  while IFS= read -r project; do
    # Devantler Tech's own portal, and Wedding, whose database is in its own repository.
    [[ -n "$project" && "$project" != business-site && "$project" != wedding-app ]] || continue
    written=''
    while IFS= read -r file; do
      # The local test cluster is not production.
      [[ "$file" == */apps/tenants/"$project"/* && "$file" != */k8s/providers/docker/* ]] || continue
      written+="$(yq -o=json -I=0 'select(. != null)' "$file")"$'\n' || return 2
    done <<<"$files"
    jq -rs --arg project "$project" --slurpfile applied "$applied" '
      .[] | select(type == "object") | select(.kind | IN("Cluster", "ObjectStore", "ExternalSecret", "ScheduledBackup"))
      | . as $object
      | (.metadata.namespace // $project) as $namespace
      | if any($applied[0][]; .kind == $object.kind and .metadata.name == $object.metadata.name and .metadata.namespace == $namespace) | not
        then "\($project): \(.kind) \(.metadata.name) is not applied, so list it in the kustomizations"
        elif .kind == "Cluster" and $namespace != $project
        then "\($project): the database \(.metadata.name) is in the namespace \($namespace), want \($project)"
        else empty end
    ' <<<"$written" || return 2
    databases="$(jq -r --arg project "$project" '
      [.[] | select(.metadata.namespace == $project)
        | if .kind == "Cluster" and ((.apiVersion // "") | startswith("postgresql.cnpg.io/")) then .metadata.name
          elif .kind == "ObjectStore" then (.spec.configuration.destinationPath // "") | split("/") | last // empty
          else empty end] | unique[]' "$applied")" || return 2
    [[ -n "$databases" ]] || continue
    jq -r --arg project "$project" '
      def missing(found; $text): if found then empty else "\($project): \($text)" end;
      "barman-cloud.cloudnative-pg.io" as $plugin
      | "apps/\($project)/backup/r2" as $key
      | . as $everything
      | [.[] | select(.metadata.namespace == $project)] as $all
      | (
          $all[] | select(.kind == "Cluster" and ((.apiVersion // "") | startswith("postgresql.cnpg.io/"))).metadata.name as $database
          | (first($all[] | select(.kind == "Cluster" and .metadata.name == $database)).spec.plugins // []) as $plugins
          | missing(any($plugins[]; .name == $plugin and .isWALArchiver == true and .enabled != false and
                (.parameters.barmanObjectName as $store | any($all[]; .kind == "ObjectStore" and .metadata.name == $store and
                  .spec.configuration.destinationPath == "s3://\($project)-db-backups/\($database)")));
              "the database \($database) does not archive to s3://\($project)-db-backups/\($database) through an ObjectStore"),
            missing(any($all[]; .kind == "ScheduledBackup" and .spec.cluster.name == $database and .spec.suspend != true and
                .spec.method == "plugin" and .spec.pluginConfiguration.name == $plugin);
              "no ScheduledBackup of \($database) through the backup plugin")
        ),
        (
          $all[] | select(.kind == "ObjectStore") | .metadata.name as $store | .spec.configuration.s3Credentials as $used
          | missing(any($all[] | select(.kind == "ExternalSecret");
              .spec.target.name as $secret | .spec as $spec
              | all([$used.accessKeyId, "access_key_id"], [$used.secretAccessKey, "secret_access_key"];
                  . as [$field, $property] | $field.name == $secret and
                  ($spec.target.template.data == null or ($spec.target.template.data[$field.key] // "" | contains($field.key))) and
                  any($spec.data[]?; .secretKey == $field.key and .remoteRef.key == $key and .remoteRef.property == $property)));
            "no ExternalSecret gives the ObjectStore \($store) the key at \($key)")
        ),
        missing(any($everything[]; .kind == "Policy" and .spec.forProvider.name == "app-\($project)-readonly" and
            ((.spec.forProvider.policy // "") | test("path \"secret/data/\($key)\" \\{\\s*capabilities = \\[\"read\"\\]\\s*\\}")));
          "no applied OpenBao policy app-\($project)-readonly lets the platform read \($key)")
    ' "$applied" || return 2
    policy="app-$project-readonly"
    [[ "$policies" == *"path \"sys/policy/$policy\""* && "$policies" == *"path \"sys/policies/acl/$policy\""* ]] ||
      printf '%s: Crossplane may not write the policy %s\n' "$project" "$policy"
    grep -Eq "policies=([^ ]*,)?$policy(,|[[:space:]])" <<<"$(grep -A 6 'auth/kubernetes/role/external-secrets ' <<<"$policies" || true)" ||
      printf '%s: the external-secrets role lacks the policy %s\n' "$project" "$policy"
    while IFS= read -r database; do
      [[ "$database" != "$project" ]] || printf '%s: the database has exactly the name of the project, so it never starts\n' "$project"
      grep -Eq "^[[:space:]]*\"$project/$database\":" "$maintenance" ||
        printf '%s: %s is not in hostDatabases in scripts/migrate-longhorn-v2/host_reboot.go\n' "$project" "$database"
    done <<<"$databases"
  done <<<"$(awk -F '/apps/tenants/' '{split($2, part, "/"); print part[1]}' <<<"$files" | sort -u)"
}

# The isolation rules again, on what is applied: a patch in any format counts.
applied_findings() { # <repository root>, after its setup_findings
  local project
  rm -rf -- "$work/applied"
  while IFS= read -r project; do
    mkdir -p "$work/applied/apps/tenants/$project"
    jq --arg project "$project" '.[] | select(.metadata.namespace == $project)' "$work/applied.json" >"$work/applied/apps/tenants/$project/applied.json" || return 2
    yq -p=json -o=yaml '.' "$work/applied/apps/tenants/$project/applied.json" >"$work/applied/apps/tenants/$project/applied.yaml" || return 2
  done <<<"$(find "$1/k8s" -type d -path '*/apps/tenants/*' | awk -F '/apps/tenants/' '{split($2, part, "/"); print part[1]}' | sort -u)"
  backup_findings "$work/applied"
}

findings="$(setup_findings "$root" && applied_findings "$root")" || {
  printf 'FAIL: the setup of a hosted database cannot be read\n' >&2
  exit 1
}
if [[ -n "$findings" ]]; then
  printf 'FAIL: a hosted database is not set up to make backups (docs/TENANTS.md, section 10):\n%s\n' "$findings" >&2
  exit 1
fi
printf 'PASS: every hosted database is set up to make backups\n'

# A complete made-up project from the generator, then one change at a time.
complete="$work/complete"
apps=k8s/providers/hetzner/apps
tenant=$apps/tenants/case
bao=$apps/openbao
job=k8s/bases/infrastructure/openbao/config/job.yaml
mkdir -p "$complete/$bao" "$complete/${job%/*}" "$complete/scripts/migrate-longhorn-v2"
bash "$root/scripts/new-hosted-backup.sh" case "$complete" >/dev/null
cat >"$complete/$tenant/cluster.yaml" <<'YAML'
apiVersion: postgresql.cnpg.io/v1
kind: Cluster
metadata: {name: case-db, namespace: case}
spec:
  plugins:
    - name: barman-cloud.cloudnative-pg.io
      isWALArchiver: true
      parameters: {barmanObjectName: case-db}
YAML
printf 'resources: [cluster.yaml, external-secret-db-backup.yaml, object-store.yaml, scheduled-backup.yaml]\n' >"$complete/$tenant/kustomization.yaml"
printf 'resources: [case]\n' >"$complete/$apps/tenants/kustomization.yaml"
printf 'resources: [policy-app-case-readonly.yaml]\n' >"$complete/$bao/kustomization.yaml"
printf 'resources: [tenants, openbao]\n' >"$complete/$apps/kustomization.yaml"
cat >"$complete/$job" <<'YAML'
spec:
  args:
    - |
      path "sys/policy/app-case-readonly" {
      }
      path "sys/policies/acl/app-case-readonly" {
      }
      bao write auth/kubernetes/role/external-secrets \
        policies=infra-dns-readonly,app-case-readonly,vault-seed-write \
        ttl=1h
YAML
printf 'var hostDatabases = map[string]int{\n\t"case/case-db": 1,\n}\n' >"$complete/scripts/migrate-longhorn-v2/host_reboot.go"

# setup <expected text, or nothing> <description> <command run in a copy of the complete project>
# Every finding must hold the expected text, so an unrelated one fails the case.
setup() {
  local got
  rm -rf -- "$work/setup"
  cp -R "$complete" "$work/setup"
  (cd "$work/setup" && eval "$3")
  got="$(setup_findings "$work/setup" 2>/dev/null && applied_findings "$work/setup" 2>/dev/null)" || got='cannot be read'
  if [[ -z "$1" && -n "$got" ]] || [[ -n "$1" && -z "$got" ]] || { [[ -n "$1" ]] && grep -vqF -- "$1" <<<"$got"; }; then
    printf 'FAIL: %s: got "%s", want "%s"\n' "$2" "$got" "$1" >&2
    exit 1
  fi
}
drop() { # <file in the project>: removes it and its entry
  printf "rm %s/%s; yq -i '.resources -= [\"%s\"]' %s/kustomization.yaml" "$tenant" "$1" "$1" "$tenant"
}
second="for file in cluster object-store scheduled-backup; do sed 's/case-db\$/case-two-db/; s#/case-db\$#/case-two-db#; s/name: case-db,/name: case-two-db,/; s/barmanObjectName: case-db/barmanObjectName: case-two-db/; s/case-db-daily/case-two-db-daily/' $tenant/\$file.yaml >$tenant/two-\$file.yaml; yq -i \".resources += [\\\"two-\$file.yaml\\\"]\" $tenant/kustomization.yaml; done"
setup '' 'the complete project' ':'
setup '' 'a project without a database' "rm $tenant/*; printf 'resources: []\n' >$tenant/kustomization.yaml"
setup '' 'a database in the project repository' "$(drop cluster.yaml)"
setup '' 'a list of patches beside the manifests' "mkdir $tenant/patches; printf -- '- op: add\n  path: /spec/instances\n  value: 2\n' >$tenant/patches/x.yaml"
setup 'case-two-db is not in hostDatabases' 'a second complete database' "$second"
setup 'does not archive' 'two databases in one place' "$second; sed -i.bak 's#/case-two-db\$#/case-db#' $tenant/two-object-store.yaml; sed -i.bak 's#\"case/case-db\": 1,#&\n\t\"case/case-two-db\": 1,#' scripts/migrate-longhorn-v2/host_reboot.go"
setup 'is not applied' 'a project nobody lists' "printf 'resources: []\n' >$apps/tenants/kustomization.yaml"
setup 'is not applied' 'an unlisted manifest beside a database in the project repository' "$(drop cluster.yaml); yq -i '.resources -= [\"scheduled-backup.yaml\"]' $tenant/kustomization.yaml"
setup 'want 1d to 21d' 'a longer window from a JSON patch file' "printf '[{\"op\": \"replace\", \"path\": \"/spec/retentionPolicy\", \"value\": \"60d\"}]' >$tenant/x.json; yq -i '.patches = [{\"target\": {\"kind\": \"ObjectStore\"}, \"path\": \"x.json\"}]' $tenant/kustomization.yaml"
setup 'is in the namespace case-dev' 'a database in another namespace' "sed 's/namespace: case}/namespace: case-dev}/' $tenant/cluster.yaml >$tenant/preview.yaml; yq -i '.resources += [\"preview.yaml\"]' $tenant/kustomization.yaml"
setup '' 'a Secret for another namespace' "sed 's/^  namespace: case\$/  namespace: flux-system/' $tenant/external-secret-db-backup.yaml >$tenant/flux.yaml; yq -i '.resources += [\"flux.yaml\"]' $tenant/kustomization.yaml"
setup '' 'a database of the local test cluster' "mkdir -p k8s/providers/docker/apps/tenants/case; sed 's/case-db/local-db/' $tenant/cluster.yaml >k8s/providers/docker/apps/tenants/case/cluster.yaml"
setup 'no ExternalSecret gives' 'a Secret without the key in it' "yq -i 'del(.spec.target.template.data.SECRET_ACCESS_KEY)' $tenant/external-secret-db-backup.yaml"
setup '' 'more manifests than one argument holds' "for i in {1..40}; do printf 'apiVersion: v1\nkind: ConfigMap\nmetadata: {name: big-%s, namespace: case}\ndata: {x: \"%08000d\"}\n---\n' \"\$i\" 0; done >$tenant/big.yaml; yq -i '.resources += [\"big.yaml\"]' $tenant/kustomization.yaml"
setup 'does not archive' 'no backup location' "$(drop object-store.yaml)"
setup 'does not archive' 'no archiving' "yq -i 'del(.spec.plugins)' $tenant/cluster.yaml"
setup 'does not archive' 'archiving switched off' "yq -i '.spec.plugins[0].enabled = false' $tenant/cluster.yaml"
setup 'does not archive' 'archiving to an unknown place' "yq -i '.spec.plugins[0].parameters.barmanObjectName = \"other\"' $tenant/cluster.yaml"
setup 'does not archive' 'archiving removed by a patch' "yq -i '.patches = [{\"target\": {\"kind\": \"Cluster\"}, \"patch\": \"- {op: remove, path: /spec/plugins}\"}]' $tenant/kustomization.yaml"
setup 'exactly the name of the project' 'the name of the project' "sed -i.bak 's/{name: case-db, /{name: case, /' $tenant/cluster.yaml; sed -i.bak 's#s3://case-db-backups/case-db#s3://case-db-backups/case#' $tenant/object-store.yaml; yq -i '.spec.cluster.name = \"case\"' $tenant/scheduled-backup.yaml; sed -i.bak 's#case/case-db#case/case#' scripts/migrate-longhorn-v2/host_reboot.go"
setup 'no ExternalSecret gives' 'no key' "$(drop external-secret-db-backup.yaml)"
setup 'no ExternalSecret gives' 'a Secret nobody writes' "yq -i '.spec.target.name = \"other\"' $tenant/external-secret-db-backup.yaml"
setup 'no ExternalSecret gives' 'half a key' "yq -i '.spec.data[1].remoteRef.key = \"apps/case/other\"' $tenant/external-secret-db-backup.yaml"
setup 'no ScheduledBackup' 'no schedule' "$(drop scheduled-backup.yaml)"
setup 'no ScheduledBackup' 'a schedule for another database' "yq -i '.spec.cluster.name = \"other\"' $tenant/scheduled-backup.yaml"
setup 'no ScheduledBackup' 'a paused schedule' "yq -i '.spec.suspend = true' $tenant/scheduled-backup.yaml"
setup 'no ScheduledBackup' 'a schedule without the plugin' "yq -i 'del(.spec.method)' $tenant/scheduled-backup.yaml"
setup 'no applied OpenBao policy' 'a policy for another path' "sed -i.bak 's#apps/case/backup#apps/other/backup#' $bao/policy-app-case-readonly.yaml"
setup 'no applied OpenBao policy' 'a policy that refuses' "sed -i.bak 's/\"read\"/\"deny\"/' $bao/policy-app-case-readonly.yaml"
setup 'no applied OpenBao policy' 'an unlisted policy' "printf 'resources: []\n' >$bao/kustomization.yaml"
setup 'Crossplane may not write' 'no right to write the policy' "sed -i.bak 's#sys/policies/acl/app-case#sys/policies/acl/app-other#' $job"
setup 'role lacks the policy' 'no right to read the key' "sed -i.bak 's/,app-case-readonly,/,app-case-readonly-2,/' $job"
setup 'not in hostDatabases' 'an unregistered database' "sed -i.bak '/case-db/d' scripts/migrate-longhorn-v2/host_reboot.go"
setup 'cannot be read' 'an unreadable manifest' "printf 'kind: [\n' >$tenant/cluster.yaml"
printf 'PASS: every step a hosted database needs is missed when it is left out\n'

# A name that the manifests use as a word could never be offboarded.
words="$work/words"
mkdir -p "$words/k8s/bases/infrastructure" "$words/k8s/bases/apps/tenants/harbour" "$words/k8s/providers/hetzner/apps/openbao"
printf 'metadata: {name: harbour}\n' >"$words/k8s/bases/apps/tenants/harbour/tenant.yaml"
printf 'labels: {role: berth, zone: harbour-side}\n' >"$words/k8s/bases/infrastructure/other.yaml"
bash "$root/scripts/new-hosted-backup.sh" harbour "$words" >/dev/null ||
  {
    printf 'FAIL: a free name is refused\n' >&2
    exit 1
  }
if output="$(bash "$root/scripts/new-hosted-backup.sh" berth "$words" 2>&1)" || [[ "$output" != *'already use the word "berth"'* ]]; then
  printf 'FAIL: a name that is an ordinary word is accepted\n%s\n' "$output" >&2
  exit 1
fi
printf 'PASS: a name that the manifests already use is refused\n'
