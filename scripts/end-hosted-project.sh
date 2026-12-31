#!/usr/bin/env bash
# End the hosting of a project (#7926): take it offline and keep all its data.
#
#   scripts/end-hosted-project.sh <project> <last day, YYYY-MM-DD> [<repository root>]
#
# Run it the day after the last day of hosting. It writes a policy that closes the project to
# visitors and stops it from reaching the internet, and an entry in the record of ended
# projects. The database keeps running and keeps its backups. It contacts nothing.
set -euo pipefail

fail() {
  printf 'end-hosted-project: %s\n' "$1" >&2
  exit 1
}

[[ "$#" -ge 2 && "$#" -le 3 ]] || fail 'usage: end-hosted-project.sh <project> <last day> [<repository root>]'
project="$1"
last_day="$2"
root="${3:-$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)}"
[[ "$project" =~ ^[a-z][a-z0-9-]{0,50}[a-z0-9]$ && "$project" != *--* ]] || fail 'that is not the name of a project'
[[ "$last_day" =~ ^20[0-9]{2}-[01][0-9]-[0-3][0-9]$ ]] || fail 'the last day must be a date like 2027-02-28'
tenant="$root/k8s/bases/apps/tenants/$project"
record="$root/scripts/offboard-hosted-project/ended.yaml"
policy="$tenant/cilium-network-policy-hosting-ended.yaml"
work="$(mktemp)"
trap 'rm -f "$work"' EXIT
[[ -f "$tenant/kustomization.yaml" ]] || fail "$project is not a hosted project in $root"
[[ -f "$record" ]] || fail "$record is missing"
[[ ! -e "$policy" ]] || fail "$policy exists already"
! grep -qxF -- "  - project: $project" "$record" || fail "$project is in the record already"

# Where its databases are backed up can no longer be read once the project is out of Git.
bash "$(dirname "${BASH_SOURCE[0]}")/render-hosted-apps.sh" "$root" >"$work"
backups="$(PROJECT="$project" yq -N 'select(.kind == "ObjectStore" and .metadata.namespace == strenv(PROJECT)) | "      - " + .spec.configuration.destinationPath' "$work")"

cat >"$policy" <<YAML
# Hosting has ended. This closes the project to visitors and stops it from reaching the
# internet and the other services in the cluster, mail included, so it sends nothing more. Its data stays until the customer's days are over
# (docs/operations/offboard-hosted-project.md). The database pods are left out: they must
# still reach their backup bucket.
apiVersion: cilium.io/v2
kind: CiliumNetworkPolicy
metadata:
  name: hosting-ended
  namespace: $project
  annotations:
    # Keep the project offline when it leaves Git, until its namespace is deleted.
    kustomize.toolkit.fluxcd.io/prune: disabled
spec:
  endpointSelector:
    matchExpressions:
      - key: cnpg.io/cluster
        operator: DoesNotExist
  # Only deny. What the project's other policies allow stays as it is.
  enableDefaultDeny:
    ingress: false
    egress: false
  ingressDeny:
    - fromEntities:
        - ingress
        - world
  egressDeny:
    - toEntities:
        - world
    # kube-system answers name lookups.
    - toEndpoints:
        - matchExpressions:
            - key: io.kubernetes.pod.namespace
              operator: NotIn
              values: [$project, kube-system]
YAML
updated="$(sed 's/^projects: \[\]$/projects:/' "$record")"
printf '%s\n  - project: %s\n    lastDay: "%s"\n' "$updated" "$project" "$last_day" >"$record"
if [[ -n "$backups" ]]; then
  printf '    backups:\n%s\n' "$backups" >>"$record"
fi

cat <<TEXT
Written:
  $policy
  an entry for $project in $record

Next:
  1. Add cilium-network-policy-hosting-ended.yaml to the resources in
     k8s/bases/apps/tenants/$project/kustomization.yaml.
  2. If present, remove spec.hostedDomain from tenant.yaml or delete
     hosted-domain.yaml. Remove the related entries in kustomization.yaml
     and follow the checklist in docs/operations/offboard-hosted-project.md.
  3. Keep all project data. Merge this as a change of its own.
TEXT
