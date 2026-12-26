#!/usr/bin/env bash
# Write the database backup manifests of one hosted project (#8236): its own
# bucket and its own key, as docs/TENANTS.md section 10 describes.
#
#   scripts/new-hosted-backup.sh <project> [<repository root>]
#
# The bucket and its expiry rule belong in devantler-tech/cloudflare. They are
# printed, with the steps that are left. The script contacts nothing and handles
# no key. scripts/tests/test-hosted-backup-restore.sh backs up and restores two
# projects with exactly these manifests.
set -euo pipefail

fail() {
  printf 'new-hosted-backup: %s\n' "$1" >&2
  exit 1
}

[[ "$#" -ge 1 && "$#" -le 2 ]] || fail 'usage: new-hosted-backup.sh <project> [<repository root>]'
project="$1"
root="${2:-$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)}"
# A bucket name has at most 63 characters, and "-db-backups" takes 11.
[[ "$project" =~ ^[a-z][a-z0-9-]{0,50}[a-z0-9]$ && "$project" != *--* ]] ||
  fail 'a project name has 2 to 52 lowercase letters, digits and single hyphens, and starts with a letter'
case "$project" in
  business-site | wedding-app) fail "$project already has its own backups" ;;
esac

# The offboarding tool refuses a project that the manifests still name. A name that is also an
# ordinary word in them could never be offboarded.
used="$(grep -rnE "(^|[^A-Za-z0-9-])$project([^A-Za-z0-9-]|\$)" "$root/k8s" | grep -vE "^[^:]*/(tenants|openbao)/" | cut -d: -f1,2 | head -5 || true)"
[[ -z "$used" ]] || fail "the manifests already use the word \"$project\", so choose another name:
$used"
tenant="$root/k8s/providers/hetzner/apps/tenants/$project"
openbao="$root/k8s/providers/hetzner/apps/openbao"
policy="$openbao/policy-app-$project-readonly.yaml"
[[ -d "$openbao" ]] || fail "no OpenBao manifests under $root"
for file in "$tenant"/{external-secret-db-backup,object-store,scheduled-backup}.yaml "$policy"; do
  [[ ! -e "$file" ]] || fail "$file exists already"
done
mkdir -p "$tenant"

cat >"$tenant/external-secret-db-backup.yaml" <<YAML
# The key of this project's own backup bucket, and the only backup key in this
# namespace. No other project's bucket accepts it (docs/TENANTS.md, section 10).
apiVersion: external-secrets.io/v1
kind: ExternalSecret
metadata:
  name: $project-db-backup-r2
  namespace: $project
spec:
  refreshInterval: 1h
  secretStoreRef:
    name: openbao
    kind: ClusterSecretStore
  target:
    name: $project-db-backup-r2
    creationPolicy: Owner
    template:
      # CNPG reloads the database when a rotated key lands here.
      metadata:
        labels:
          cnpg.io/reload: ""
      data:
        ACCESS_KEY_ID: "{{ .ACCESS_KEY_ID }}"
        SECRET_ACCESS_KEY: "{{ .SECRET_ACCESS_KEY }}"
        REGION: "auto"
  data:
    - secretKey: ACCESS_KEY_ID
      remoteRef:
        key: apps/$project/backup/r2
        property: access_key_id
    - secretKey: SECRET_ACCESS_KEY
      remoteRef:
        key: apps/$project/backup/r2
        property: secret_access_key
YAML

cat >"$tenant/object-store.yaml" <<YAML
# The bucket deletes every object 29 days after it was written, so the recovery
# window stays at 21 days or less (docs/TENANTS.md, section 10).
apiVersion: barmancloud.cnpg.io/v1
kind: ObjectStore
metadata:
  name: $project-db
  namespace: $project
spec:
  retentionPolicy: 21d
  configuration:
    destinationPath: s3://$project-db-backups/$project-db
    endpointURL: \${r2_endpoint}
    s3Credentials:
      accessKeyId:
        name: $project-db-backup-r2
        key: ACCESS_KEY_ID
      secretAccessKey:
        name: $project-db-backup-r2
        key: SECRET_ACCESS_KEY
      region:
        name: $project-db-backup-r2
        key: REGION
    wal:
      compression: gzip
    data:
      compression: gzip
YAML

cat >"$tenant/scheduled-backup.yaml" <<YAML
apiVersion: postgresql.cnpg.io/v1
kind: ScheduledBackup
metadata:
  name: $project-db-daily
  namespace: $project
spec:
  # 6-field CNPG cron: 04:15 UTC daily.
  schedule: "0 15 4 * * *"
  immediate: true
  backupOwnerReference: self
  method: plugin
  pluginConfiguration:
    name: barman-cloud.cloudnative-pg.io
  cluster:
    name: $project-db
YAML

cat >"$policy" <<YAML
# Lets the platform read $project's backup key, and nothing else of the project.
apiVersion: vault.vault.m.upbound.io/v1alpha1
kind: Policy
metadata:
  name: app-$project-readonly
  namespace: openbao
  annotations:
    crossplane.io/external-name: app-$project-readonly
spec:
  managementPolicies:
    - Observe
    - Create
    - Update
    - LateInitialize
  forProvider:
    name: app-$project-readonly
    policy: |
      path "secret/data/apps/$project/backup/r2" {
        capabilities = ["read"]
      }
  providerConfigRef:
    kind: ProviderConfig
    name: default
YAML

cat <<TEXT
Wrote the backup manifests of $project. What is left:

1. In devantler-tech/cloudflare, add this to deploy/r2-buckets.yaml:

---
apiVersion: cloudflare.m.crossplane.io/v1alpha1
kind: R2Bucket
metadata:
  name: $project-db-backups
spec:
  managementPolicies: [Observe, Create, Update]
  providerConfigRef:
    kind: ClusterProviderConfig
    name: cloudflare
  forProvider:
    name: $project-db-backups
    jurisdiction: default
    storageClass: Standard

   and this to deploy/r2-bucket-lifecycles.yaml:

---
apiVersion: cloudflare.m.crossplane.io/v1alpha1
kind: R2BucketLifecycle
metadata:
  name: $project-db-backups
spec:
  managementPolicies: [Observe, Create, Update]
  providerConfigRef:
    kind: ClusterProviderConfig
    name: cloudflare
  forProvider:
    bucketName: $project-db-backups
    jurisdiction: default
    rules:
      - id: Default Multipart Abort Rule
        enabled: true
        abortMultipartUploadsTransition:
          condition: {type: Age, maxAge: 604800}
      - id: expire-backups
        enabled: true
        deleteObjectsTransition:
          condition: {type: Age, maxAge: 2505600}

2. Create an R2 key that reads and writes objects in $project-db-backups only, and
   store it in OpenBao at apps/$project/backup/r2.
3. List the three new files in the kustomization.yaml of the project, and the project in
   k8s/providers/hetzner/apps/tenants/kustomization.yaml.
4. Follow docs/TENANTS.md, section 10, from step 4.
TEXT
