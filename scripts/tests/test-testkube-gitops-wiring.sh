#!/usr/bin/env bash
set -euo pipefail

cd "$(dirname "${BASH_SOURCE[0]}")/../.."
scratch=$(mktemp -d)
trap 'rm -rf "$scratch"' EXIT

kubectl kustomize k8s/clusters/prod >"$scratch/prod.yaml"
for legacy in k8s/bases/tests k8s/providers/hetzner/tests k8s/clusters/prod/tests; do
  if [[ -d "$legacy" ]]; then
    printf 'Test resources must live under their owning layer, found %s\n' "$legacy" >&2
    exit 1
  fi
done
kubectl kustomize k8s/providers/hetzner/infrastructure/services >"$scratch/runner.yaml"
kubectl kustomize k8s/providers/hetzner/infrastructure >"$scratch/dependencies.yaml"
yq -N -o=json 'select(.kind == "Kustomization" and .metadata.name == "infrastructure")' "$scratch/prod.yaml" |
  jq -es '
    length == 1 and
    (.[0].spec | .dependsOn == [{"name":"infrastructure-controllers"}]
      and .path == "providers/hetzner/infrastructure" and .wait == true)
  ' >/dev/null
yq -N -o=json 'select(.kind == "Kustomization" and .metadata.name == "infrastructure-tenants")' "$scratch/prod.yaml" |
  jq -es '
    length == 1 and
    (.[0].spec | .dependsOn == [{"name":"infrastructure"}] and .path == "providers/hetzner/infrastructure/tenants"
      and .wait == true)
  ' >/dev/null
yq -N -o=json 'select(.kind == "Kustomization" and .metadata.name == "infrastructure-services")' "$scratch/prod.yaml" |
  jq -es '
    length == 1 and
    (.[0].spec | .dependsOn == [{"name":"infrastructure-tenants"}]
      and .path == "providers/hetzner/infrastructure/services" and .wait == true)
  ' >/dev/null
yq -N -o=json 'select(.kind == "Kustomization" and .metadata.name == "apps")' "$scratch/prod.yaml" |
  jq -es '
    length == 1 and
    (.[0].spec | .dependsOn == [{"name":"infrastructure-services"}] and .path == "providers/hetzner/apps" and .wait == true)
  ' >/dev/null
yq -N -o=json 'select(.kind == "Cluster" and .metadata.name == "testkube-db")' "$scratch/dependencies.yaml" |
  jq -es 'length == 1 and .[0].spec.storage.storageClass == "longhorn-v2"' >/dev/null
yq -N -o=json 'select(.kind == "CiliumNetworkPolicy" and .metadata.name == "testkube-image-metadata")' "$scratch/dependencies.yaml" |
  jq -es '
    length == 1 and
    (.[0] | .metadata.namespace == "testkube"
      and .spec.endpointSelector.matchLabels == {
        "k8s:app.kubernetes.io/name":"api-server", "k8s:app.kubernetes.io/instance":"testkube"}
      and any(.spec.egress[]; any(.toFQDNs[]?; .matchName == "index.docker.io")
        and any(.toFQDNs[]?; .matchName == "production.cloudfront.docker.com")
        and any(.toPorts[].ports[]; .port == "443" and .protocol == "TCP")))
  ' >/dev/null || {
  printf '%s\n' 'Testkube API image metadata egress must allow the Docker Hub registry and config CDN over HTTPS' >&2
  exit 1
}
test "$(yq -N 'select(.kind == "ExternalSecret" and .metadata.name == "testkube-storage") | .metadata.namespace' "$scratch/dependencies.yaml")" = testkube
yq -N -o=json 'select(.kind == "Job" and .metadata.name == "testkube-postgres-ready")' "$scratch/dependencies.yaml" |
  jq -es '
    length == 1 and
    (.[0].spec.template.spec | .automountServiceAccountToken == false
      and .securityContext.fsGroup == 10001
      and (.volumes | map(select(.name == "database-auth")) == [{
        "name":"database-auth","secret":{
          "secretName":"testkube-db-app","items":[{"key":"pgpass","path":"pgpass"}],"defaultMode":288
        }
      }])
      and any(.volumes[]; .name == "database-runtime" and .emptyDir.medium == "Memory")
      and (.containers[0] | (.args[0] | contains("SELECT 1"))
        and (.args[0] | contains("umask 077"))
        and (.args[0] | contains("cat /credentials/pgpass"))
        and all(.env[]; .name != "PGPASSWORD" and .valueFrom.secretKeyRef == null)
        and any(.env[]; .name == "PGPASSFILE" and .value == "/runtime/pgpass")
        and .volumeMounts == [
          {"name":"database-auth","mountPath":"/credentials","readOnly":true},
          {"name":"database-runtime","mountPath":"/runtime"}
        ]))
  ' >/dev/null || {
  printf '%s\n' 'The PostgreSQL readiness Job must use a private pgpass file from the generated Secret' >&2
  exit 1
}
test -z "$(yq -N 'select(.kind == "Cluster" and .metadata.namespace == "testkube") | .metadata.name' "$scratch/runner.yaml")"
for overlay in apps infrastructure/tenants; do
  kubectl kustomize "k8s/providers/hetzner/$overlay" >"$scratch/other-owner.yaml"
  test -z "$(yq -N 'select(.kind == "HelmRelease" and .metadata.namespace == "testkube") | .metadata.name' "$scratch/other-owner.yaml")"
done
test -z "$(yq -N 'select(.kind == "HelmRelease" and .metadata.namespace == "testkube") | .metadata.name' "$scratch/dependencies.yaml")"
yq -N -o=json 'select(.kind == "HelmRelease" and .metadata.name == "testkube")' "$scratch/runner.yaml" |
  jq -es '
    length == 1 and
    (.[0].metadata | .namespace == "testkube" and .annotations["kustomize.toolkit.fluxcd.io/prune"] == "disabled") and
    (.[0].spec | .install.crds == "Create" and .install.remediation.retries == -1
      and .upgrade.crds == "CreateReplace" and .upgrade.remediation.retries == -1
      and .upgrade.remediation.remediateLastFailure == true and .driftDetection.mode == "enabled"
      and (.values["testkube-api"] | .skipDBCreation == true and .postgresql.secretName == "testkube-db-app"))
  ' >/dev/null || {
  printf '%s\n' 'The protected Testkube HelmRelease must be managed by infrastructure-services' >&2
  exit 1
}

test_path=providers/hetzner/apps/tests
yq -N -o=json '
  select(.apiVersion == "kustomize.toolkit.fluxcd.io/v1" and (.metadata.name | test("-tests$")))
' "$scratch/prod.yaml" | jq -es --arg path "$test_path" '
  length == 4 and
  (map({key:.metadata.name, value:.spec.path}) | from_entries) == {
    "bootstrap-tests":"clusters/prod/bootstrap/tests",
    "infrastructure-controllers-tests":"providers/hetzner/infrastructure/controllers/tests",
    "infrastructure-tests":"providers/hetzner/infrastructure/tests",
    "apps-tests":$path
  } and
  all(.[];
    (.metadata.name | sub("-tests$"; "")) as $layer |
    .metadata.namespace == "flux-system" and
    (.spec | .sourceRef == {"kind":"OCIRepository","name":"flux-system"}
      and .wait == true and .prune == true
      and .dependsOn == [{"name":$layer}]))' >/dev/null
yq -N -o=json '
  select(.apiVersion == "kustomize.toolkit.fluxcd.io/v1" and (.metadata.name | test("-tests$") | not))
' "$scratch/prod.yaml" | jq -es '
  length > 0 and all(.[]; all(.spec.dependsOn[]?; (.name | test("-tests$") | not)))
' >/dev/null
kubectl kustomize "k8s/$test_path" >"$scratch/apps.yaml"

yq -N -o=json 'select(.kind == "CronJob")' "$scratch/apps.yaml" |
  jq -es '
    length == 1 and
    (.[0].spec | .concurrencyPolicy == "Forbid" and .jobTemplate.spec.backoffLimit == 0
      and (.jobTemplate.spec.template.spec |
        .serviceAccountName == "platform-data-product-trigger" and .automountServiceAccountToken == false
        and ([.volumes[].projected.sources[].serviceAccountToken? | select(. != null)] ==
          [{"path":"token","expirationSeconds":600}])
        and .containers[0].volumeMounts == [{"name":"kubernetes-api","mountPath":"/var/run/flux-reader","readOnly":true}]))' >/dev/null
yq -N -o=json 'select(.kind == "Role")' "$scratch/apps.yaml" |
  jq -es '
    length == 1 and (.[0] | .metadata.namespace == "flux-system" and
      .rules == [{"apiGroups":["kustomize.toolkit.fluxcd.io"],"resources":["kustomizations"],
        "resourceNames":["apps-tests"],"verbs":["get"]}])' >/dev/null
test -z "$(yq -N 'select(.kind == "TestTrigger") | .metadata.name' "$scratch/apps.yaml")"

trigger_flags=$(yq -N -o=json 'select(.kind == "CronJob") | .spec.jobTemplate.spec.template.spec.containers[0].env' "$scratch/apps.yaml")
declaration=k8s/bases/infrastructure/controllers/khoist
domain=$(yq -er '.data.domain' k8s/clusters/prod/bootstrap/config-map.yaml)
releases=$(yq -r '.spec.values.demoProduct.ksailReleases.enabled // false' "$declaration/helm-release.yaml")
publisher=$(yq -r '([.spec.template.spec.containers[0].env[] | select(.name == "PUBLISHER_PREFLIGHT_ENABLED") | .value] | .[0]) // "false"' \
  "$declaration/deployment-publisher-review.yaml")
jq -e --arg domain "$domain" --arg releases "$releases" --arg publisher "$publisher" '
  from_entries | .PLATFORM_DOMAIN == $domain and .KSAIL_RELEASES == $releases and .PUBLISHER_REVIEW == $publisher
' <<<"$trigger_flags" >/dev/null

kubectl kustomize k8s/bases/apps/tests/data-product >"$scratch/manual.yaml"
test "$(yq -N 'select(.kind == "TestWorkflow") | .metadata.name' "$scratch/manual.yaml")" = platform-data-product-e2e
test -z "$(yq -N 'select(.kind == "CronJob") | .metadata.name' "$scratch/manual.yaml")"
for pipeline in ci cd; do
  test -z "$(yq -N '.jobs[] | select(.uses == "./.github/workflows/testkube.yaml") | .uses' ".github/workflows/$pipeline.yaml")"
done

yq -N -er '.data["data-product-http.sh"] | select(tag == "!!str" and length > 0)' \
  k8s/bases/apps/tests/data-product/config-map.yaml >"$scratch/data-product-http.sh"
# This also validates the executable form of the ConfigMap mounted by Testkube.
bash -n "$scratch/data-product-http.sh"
shellcheck "$scratch/data-product-http.sh"
cron_args='.spec.jobTemplate.spec.template.spec.containers[0].args[0]'
yq -N -er "select(.kind == \"CronJob\") | $cron_args" "$scratch/apps.yaml" >"$scratch/submit.sh"
shellcheck --shell sh "$scratch/submit.sh"
printf 'PASS: four Flux test stages, one automatic production trigger, and an isolated Actions entry point\n'
