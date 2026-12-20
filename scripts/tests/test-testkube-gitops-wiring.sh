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
kubectl kustomize k8s/providers/hetzner/infrastructure/operations >"$scratch/runner.yaml"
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
yq -N -o=json 'select(.kind == "Kustomization" and .metadata.name == "infrastructure-operations")' "$scratch/prod.yaml" |
  jq -es '
    length == 1 and
    (.[0].spec | .dependsOn == [{"name":"infrastructure"}]
      and .path == "providers/hetzner/infrastructure/operations" and .wait == false)
  ' >/dev/null
yq -N -o=json 'select(.kind == "Kustomization" and .metadata.name == "apps")' "$scratch/prod.yaml" |
  jq -es '
    length == 1 and
    (.[0].spec | .dependsOn == [{"name":"infrastructure-tenants"}] and .path == "providers/hetzner/apps" and .wait == true)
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
  printf '%s\n' 'The Testkube HelmRelease must be managed by infrastructure-operations' >&2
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

test "$(yq -N 'select(.kind == "TestWorkflow") | .metadata.name' "$scratch/apps.yaml")" = platform-data-product-e2e
test -z "$(yq -N 'select(.kind == "CronJob" or .kind == "TestTrigger" or .metadata.name == "platform-data-product-trigger") | .metadata.name' "$scratch/apps.yaml")"
deploy_probe=$(yq -er '.runs.steps[] | select(.name == "Verify the deployed data product UI release") | .run' \
  .github/actions/deploy-prod/action.yml)
[[ "$deploy_probe" == *'./scripts/verify-data-product-rollout.sh'* &&
  "$deploy_probe" == *"--deployment-id \"\${GITHUB_RUN_ID}-\${GITHUB_RUN_ATTEMPT}-\${GITHUB_JOB}\""* ]]
test "$(yq -N -r '.runs.steps[].run | select(. == "bash scripts/check-platform-operations.sh wait")' \
  .github/actions/deploy-prod/action.yml)" = 'bash scripts/check-platform-operations.sh wait'

# Kubernetes omits a literal empty EnvVar from the serialized value field.
# Exercise the deployed readiness check with that representation.
(
  export operations_fixture="$scratch"
  yq -N 'select(.kind == "HelmRelease" and .metadata.name == "testkube")' \
    "$scratch/runner.yaml" >"$scratch/expected-operations.yaml"
  printf '%s\n' '---' >>"$scratch/expected-operations.yaml"
  yq -N 'select(.kind == "Job" and .metadata.name == "agent-schedules") |
    .spec.template.spec.containers[0].env += [{"name":"EMPTY_LITERAL_FIXTURE","value":""}]' \
    "$scratch/runner.yaml" >>"$scratch/expected-operations.yaml"
  yq -N -o=json 'select(.kind == "HelmRelease")' "$scratch/expected-operations.yaml" |
    jq '.metadata.labels["kustomize.toolkit.fluxcd.io/name"] = "infrastructure-operations" |
      .metadata.labels["kustomize.toolkit.fluxcd.io/namespace"] = "flux-system" |
      .metadata.generation = 1 |
      .status.conditions = [{type:"Ready",status:"True",observedGeneration:1}]' >"$scratch/live-release.json"
  yq -N -o=json 'select(.kind == "Job")' "$scratch/expected-operations.yaml" |
    jq '.metadata.labels["kustomize.toolkit.fluxcd.io/name"] = "infrastructure-operations" |
      .metadata.labels["kustomize.toolkit.fluxcd.io/namespace"] = "flux-system" |
      del(.spec.template.spec.containers[].env[] | select(.value == "") | .value) |
      .status.conditions = [{type:"Complete",status:"True"}]' >"$scratch/live-schedule.json"
  mkdir "$scratch/bin"
  cat >"$scratch/bin/operations-kubectl" <<'BASH'
#!/usr/bin/env bash
shift 3 # Context and request timeout flags.
case "$*" in
  'kustomize '*) cat "$operations_fixture/expected-operations.yaml" ;;
  '-n testkube get helmrelease.helm.toolkit.fluxcd.io testkube '*)
    cat "$operations_fixture/live-release.json" ;;
  '-n agentic-engineer get job.batch agent-schedules '*)
    cat "$operations_fixture/live-schedule.json" ;;
  *) exit 1 ;;
esac
BASH
  # Stop after the first unsuccessful readiness check.
  printf '#!/usr/bin/env bash\nexit 90\n' >"$scratch/bin/sleep"
  chmod +x "$scratch/bin/operations-kubectl" "$scratch/bin/sleep"
  export PATH="$scratch/bin:$PATH" KUBECTL="$scratch/bin/operations-kubectl"
  bash scripts/check-platform-operations.sh wait

  jq '(.spec.template.spec.containers[].env[] | select(.name == "EMPTY_LITERAL_FIXTURE")).valueFrom =
      {fieldRef:{fieldPath:"metadata.name"}}' "$scratch/live-schedule.json" >"$scratch/redirected-value.json"
  mv "$scratch/redirected-value.json" "$scratch/live-schedule.json"
  result=0
  bash scripts/check-platform-operations.sh wait || result=$?
  test "$result" -eq 90
)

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
printf 'PASS: four Flux test stages, one automatic production trigger, and an isolated Actions entry point\n'
