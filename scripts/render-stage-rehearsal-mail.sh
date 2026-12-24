#!/usr/bin/env bash
set -euo pipefail

if [[ $# != 1 || ! $1 =~ ^(seed|restore)$ || ! ${GITHUB_RUN_ID:-} =~ ^[1-9][0-9]{6,14}$ ]]; then
  echo 'Usage: render-stage-rehearsal-mail.sh <seed|restore>' >&2
  exit 1
fi

cd "$(dirname "${BASH_SOURCE[0]}")/.."
mail=k8s/bases/infrastructure/stalwart
yq -o=json "$mail/encrypted-storage/persistent-volume-claim-1x.yaml" |
  jq -e --arg phase "$1" --arg reservation "stage-mail-$GITHUB_RUN_ID" '
    select(.kind == "PersistentVolumeClaim" and .metadata.name == "email-data-encrypted-1x"
      and .metadata.namespace == "private-mail" and .spec.storageClassName == "email-encrypted-v2"
      and .spec.volumeName == null and .spec.selector == null) |
    del(.metadata.labels["platform.devantler.tech/storage-stage"]) |
    if $phase == "restore" then .spec.selector.matchLabels["velero.io/dynamic-pv-restore"] = $reservation else . end
  ' | yq -P '.'
printf '%s\n' '---'
cat <<'EOF'
apiVersion: v1
kind: ConfigMap
metadata:
  name: stage-mail-datastore
  namespace: private-mail
data:
  config.json: '{"@type":"RocksDb","path":"/var/lib/stalwart/data","bufferSize":33554432,"cacheSize":33554432}'
---
apiVersion: v1
kind: Service
metadata:
  name: stage-mail
  namespace: private-mail
spec:
  clusterIP: None
  selector:
    app: stage-mail
  ports:
    - name: management
      port: 8080
---
apiVersion: networking.k8s.io/v1
kind: NetworkPolicy
metadata:
  name: stage-mail-fixture-isolation
  namespace: private-mail
spec:
  podSelector:
    matchLabels:
      app: stage-mail
  policyTypes: [Ingress, Egress]
---
EOF

# Preserve the actual server image and application security context. Serve only
# the recovery HTTP interface with a generated administrator and synthetic store.
kubectl kustomize k8s/providers/hetzner/infrastructure/stalwart |
  yq -N -o=json -I=0 'select(.kind == "StatefulSet" and .metadata.name == "private-mail")' |
  jq -es '
    select(length == 1) | .[0] |
    [.spec.template.spec.containers[] | select(.name == "private-mail")] as $servers |
    select(($servers | length) == 1) |
    . as $source | $servers[0] as $server |
    select($server.image | test("^ghcr\\.io/devantler-tech/platform-private-mail-bootstrap[^@]*@sha256:[a-f0-9]{64}$")) |
    {
      apiVersion: "apps/v1", kind: "StatefulSet", metadata: {name: "private-mail", namespace: "private-mail"},
      spec: {
        replicas: 1, serviceName: "stage-mail", selector: {matchLabels: {app: "stage-mail"}},
        template: {
          metadata: {labels: {app: "stage-mail"}, annotations: {"backup.velero.io/backup-volumes": "data-1x"}},
          spec: {
            automountServiceAccountToken: false, terminationGracePeriodSeconds: 60,
            securityContext: $source.spec.template.spec.securityContext,
            containers: [{
              name: $server.name, image: $server.image, command: $server.command, args: $server.args,
              securityContext: $server.securityContext,
              env: [
                {name: "STALWART_RECOVERY_MODE", value: "1"},
                {name: "STALWART_RECOVERY_MODE_PORT", value: "8080"},
                {name: "STALWART_RECOVERY_ADMIN", valueFrom: {secretKeyRef: {name: "stage-mail-admin", key: "credential"}}}
              ],
              ports: [{name: "management", containerPort: 8080}],
              readinessProbe: {httpGet: {path: "/healthz/ready", port: "management"}},
              volumeMounts: [$server.volumeMounts[] | select(.name == "datastore" or .name == "data-1x" or .name == "temporary")]
            }],
            volumes: [
              {name: "data-1x", persistentVolumeClaim: {claimName: "email-data-encrypted-1x"}},
              {name: "datastore", configMap: {name: "stage-mail-datastore"}},
              {name: "temporary", emptyDir: {}}
            ]
          }
        }
      }
    }' | yq -P '.'
