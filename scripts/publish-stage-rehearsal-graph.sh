#!/usr/bin/env bash
set +x
set -euo pipefail

cd "$(dirname "${BASH_SOURCE[0]}")/.."
# shellcheck source=scripts/stage-rehearsal-workflow.shlib
source scripts/stage-rehearsal-workflow.shlib
if [[ $# != 4 || ! $2 =~ ^(upgrade|fresh)$ || ! $4 =~ ^[a-f0-9]{40}$ ]] ||
  ! require_stage_rehearsal_workflow; then
  echo 'Usage: publish-stage-rehearsal-graph.sh <workspace> <upgrade|fresh> <artifact directory> <revision>' >&2
  exit 1
fi

work=$(cd -- "$1" && pwd -P)
artifact=$(cd -- "$3" && pwd -P)
revision=$4
if [[ $(dirname -- "$artifact") != "$work" || ! -f $artifact/graph.yaml ]] ||
  [[ -n $(find "$artifact" -type l -print -quit) ]]; then
  echo 'Only a rendered graph inside the Stage workspace can be published.' >&2
  exit 1
fi
while IFS= read -r entry; do
  if [[ ! $entry =~ ^(graph.yaml|kustomization.yaml|[a-z0-9-]+/(kustomization|resources)\.yaml)$ ]]; then
    echo 'The Stage artifact contains an unexpected file.' >&2
    exit 1
  fi
done < <(cd -- "$artifact" && find . -type f | sed 's|^\./||')

identity=$(bash scripts/verify-stage-rehearsal-cluster.sh "$work" "$2")
unset HCLOUD_TOKEN
if ! jq -e --argjson actual "$identity" '. == $actual' "$work/cluster.json" >/dev/null; then
  echo 'The Stage cluster changed identity since provisioning.' >&2
  exit 1
fi
cluster_name=$(jq -er '.name' <<<"$identity")
kube=(kubectl --kubeconfig "$work/kubeconfig.yaml" --context "admin@$cluster_name")

umask 077
"${kube[@]}" apply --server-side --field-manager=stage-rehearsal -f - >&2 <<'YAML'
apiVersion: v1
kind: Namespace
metadata:
  name: stage-rehearsal
---
apiVersion: apps/v1
kind: Deployment
metadata:
  name: stage-graph-registry
  namespace: stage-rehearsal
spec:
  replicas: 1
  selector:
    matchLabels:
      app: stage-graph-registry
  template:
    metadata:
      labels:
        app: stage-graph-registry
    spec:
      automountServiceAccountToken: false
      securityContext:
        runAsNonRoot: true
        runAsUser: 10000
        runAsGroup: 10000
        fsGroup: 10000
        seccompProfile:
          type: RuntimeDefault
      containers:
        - name: registry
          image: docker.io/library/registry:3.0.0@sha256:6c5666b861f3505b116bb9aa9b25175e71210414bd010d92035ff64018f9457e
          ports:
            - name: registry
              containerPort: 5000
          securityContext:
            allowPrivilegeEscalation: false
            readOnlyRootFilesystem: true
            capabilities:
              drop: [ALL]
          readinessProbe:
            httpGet:
              path: /v2/
              port: registry
          volumeMounts:
            - name: objects
              mountPath: /var/lib/registry
          resources:
            requests:
              cpu: 20m
              memory: 64Mi
            limits:
              memory: 128Mi
      volumes:
        - name: objects
          emptyDir:
            sizeLimit: 256Mi
---
apiVersion: v1
kind: Service
metadata:
  name: stage-graph-registry
  namespace: stage-rehearsal
spec:
  selector:
    app: stage-graph-registry
  ports:
    - name: registry
      port: 5000
      targetPort: registry
---
apiVersion: networking.k8s.io/v1
kind: NetworkPolicy
metadata:
  name: stage-graph-registry
  namespace: stage-rehearsal
spec:
  podSelector:
    matchLabels:
      app: stage-graph-registry
  policyTypes: [Ingress, Egress]
  ingress:
    - from:
        - namespaceSelector:
            matchLabels:
              kubernetes.io/metadata.name: flux-system
          podSelector:
            matchLabels:
              app: source-controller
      ports:
        - port: 5000
          protocol: TCP
YAML

"${kube[@]}" -n stage-rehearsal rollout status deployment/stage-graph-registry --timeout=3m >&2
"${kube[@]}" -n stage-rehearsal port-forward --address 127.0.0.1 service/stage-graph-registry :5000 \
  >"$work/graph-forward.log" 2>&1 &
forward_pid=$!
trap 'kill "$forward_pid" 2>/dev/null || true; wait "$forward_pid" 2>/dev/null || true' EXIT
port=
for _ in {1..20}; do
  kill -0 "$forward_pid" 2>/dev/null || break
  port=$(awk '/^Forwarding from 127[.]0[.]0[.]1:[0-9]+ -> 5000$/ { sub(/^.*:/, "", $3); print $3 }' "$work/graph-forward.log")
  if [[ $port =~ ^[0-9]{1,5}$ ]]; then break; fi
  sleep 1
done
if [[ ! $port =~ ^[0-9]{1,5}$ ]]; then
  echo 'Could not forward the disposable Stage registry.' >&2
  exit 1
fi

digest=$(flux push artifact "oci://127.0.0.1:$port/flux-graph:$revision" --insecure-registry \
  --path "$artifact" --source https://github.com/devantler-tech/platform --revision "stage@sha1:$revision" --output json |
  jq -er '.digest | select(test("^sha256:[a-f0-9]{64}$"))')
jq -n --arg digest "$digest" '{
  apiVersion:"source.toolkit.fluxcd.io/v1", kind:"OCIRepository",
  metadata:{name:"stage-rehearsal-source",namespace:"flux-system"},
  spec:{url:"oci://stage-graph-registry.stage-rehearsal.svc.cluster.local:5000/flux-graph",
    ref:{digest:$digest}, interval:"1m", insecure:true}
}' | "${kube[@]}" apply --server-side --field-manager=stage-rehearsal -f - >&2
"${kube[@]}" apply --server-side --field-manager=stage-rehearsal -f - >&2 <<'YAML'
apiVersion: kustomize.toolkit.fluxcd.io/v1
kind: Kustomization
metadata:
  name: stage-rehearsal-graph
  namespace: flux-system
spec:
  interval: 1m
  retryInterval: 5s
  timeout: 2m
  sourceRef:
    kind: OCIRepository
    name: stage-rehearsal-source
  path: ./
  prune: true
  wait: false
YAML
jq --arg digest "$digest" --arg revision "$revision" '. + {artifactDigest:$digest, sourceRevision:$revision}' <<<"$identity"
