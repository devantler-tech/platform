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

test "$(yq -N 'select(.kind == "TestWorkflow") | .metadata.name' "$scratch/apps.yaml")" = platform-data-product-e2e
test -z "$(yq -N 'select(.kind == "CronJob" or .kind == "TestTrigger" or .metadata.name == "platform-data-product-trigger") | .metadata.name' "$scratch/apps.yaml")"
deploy_probe=$(yq -er '.runs.steps[] | select(.name == "🧪 Run the production data product test") | .run' \
  .github/actions/deploy-prod/action.yml)
[[ "$deploy_probe" == *'scripts/run-production-data-product-test.sh'* &&
  "$deploy_probe" == *"\"\${GITHUB_RUN_ID}-\${GITHUB_RUN_ATTEMPT}-\${GITHUB_JOB}\""* ]]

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

# Ask the script's own fetch for one page. The answers are "<curl exit>:<HTTP
# status>", one per request. $1 is the seconds left for a retry. Prints "<fetch exit>
# <requests> <counted retries> <recorded cause>".
# Call it in a command substitution: it replaces curl and may exit.
public_fetch() {
  local retry_seconds=$1 script=$scratch/data-product-http.sh case_dir status=0
  shift
  case_dir=$(mktemp -d "$scratch/fetch.XXXXXX")
  local scratch=$case_dir
  printf '%s\n' "$@" >"$scratch/answers"
  : >"$scratch/requests"
  # shellcheck source=/dev/null
  source "$script"
  # The sourced fetch reads these variables and calls these functions.
  # shellcheck disable=SC2034
  fetch_seconds=9
  # shellcheck disable=SC2034,SC2317,SC2329
  remaining() { if [[ -s "$scratch/requests" ]]; then left=$retry_seconds; else left=60; fi; }
  # shellcheck disable=SC2317,SC2329
  fail() {
    report 9
    exit 9
  }
  # shellcheck disable=SC2317,SC2329
  curl() {
    echo request >>"$scratch/requests"
    local answer
    answer=$(sed -n "$(wc -l <"$scratch/requests" | tr -d ' ')p" "$scratch/answers")
    printf '%s' "${answer#*:}"
    return "${answer%%:*}"
  }
  fetch https://example.invalid/ page || status=$?
  report "$status"
}
report() {
  touch "$scratch/public-retries" "$scratch/public-failure"
  printf '%s %s %s %s\n' "$1" "$(grep -c . "$scratch/requests")" "$(grep -c . "$scratch/public-retries")" \
    "$(cat "$scratch/public-failure")"
}
expect_fetch() {
  local want=$1 got
  shift
  got=$(public_fetch "$@") || true
  [[ "$got" == "$want" ]] || {
    printf 'FAIL: public fetch with answers "%s": expected "%s", got "%s"\n' "$*" "$want" "$got" >&2
    exit 1
  }
}
# A lost connection is retried once, and a success on the retry still counts it.
for lost in 7:000 28:000 52:000 56:000 0:520 0:521 0:522 0:523 0:524; do
  expect_fetch '0 2 1 ' 60 "$lost" 0:200
done
# A second loss is refused with its numeric cause.
expect_fetch '1 2 1 page transport_failed 000 56' 60 56:000 56:000 0:200
expect_fetch '1 2 1 page request_timeout 000 28' 60 28:000 28:000 0:200
expect_fetch '1 2 1 page http_status 520 0' 60 0:520 0:520 0:200
# Without time for the retry, the first cause is still named.
expect_fetch '9 1 1 page transport_failed 000 56' 1 56:000 0:200
# Everything else is refused at once, also with its cause.
expect_fetch '1 1 0 page dns_failed 000 6' 60 6:000 0:200
expect_fetch '1 1 0 page tls_failed 000 35' 60 35:000 0:200
expect_fetch '1 1 0 page tls_failed 000 60' 60 60:000 0:200
expect_fetch '1 1 0 page http_status 404 0' 60 0:404 0:200
expect_fetch '1 1 0 page http_status 503 0' 60 0:503 0:200
expect_fetch '0 1 0 ' 60 0:200
printf 'PASS: four Flux test stages, one automatic production trigger, and an isolated Actions entry point\n'
