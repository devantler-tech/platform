#!/usr/bin/env bash
set -euo pipefail

test "$GITHUB_REPOSITORY" = devantler-tech/platform
test "$(git rev-parse --verify HEAD)" = "$GITHUB_SHA"
declaration=k8s/bases/infrastructure/controllers/khoist
domain=$(yq -er '.data.domain | select(tag == "!!str")' k8s/clusters/prod/bootstrap/config-map.yaml)
test "$domain" = platform.devantler.tech
releases=$(yq -o=json '.spec.values.demoProduct.ksailReleases.enabled // false' "$declaration/helm-release.yaml" |
  jq -ers 'if length == 1 and (.[0] | type == "boolean") then .[0] | tostring else error("invalid release flag") end')
publisher=$(yq -o=json '.spec.template.spec.containers[0].env' "$declaration/deployment-publisher-review.yaml" |
  jq -ers 'if length == 1 and (.[0] | type == "array") then .[0] else error("invalid publisher environment") end |
    [ .[] | select(.name == "PUBLISHER_PREFLIGHT_ENABLED") |
      if .valueFrom == null and (.value | type == "string") then .value else error("invalid publisher flag") end ] |
    if . == [] or . == ["false"] then "false" elif . == ["true"] then "true" else error("ambiguous publisher flag") end')

results="$RUNNER_TEMP/testkube-results/data-product-e2e"
mkdir -p "$results"

bash tests/testkube/install-runner.sh "$KUBE_CONTEXT" 2>&1 | tee "$results/runner.log"
kubectl --kubeconfig "$KUBECONFIG" --context "$KUBE_CONTEXT" label namespace testkube \
  pod-security.kubernetes.io/enforce=restricted pod-security.kubernetes.io/enforce-version=latest --overwrite
kubectl --kubeconfig "$KUBECONFIG" --context "$KUBE_CONTEXT" --namespace testkube \
  apply -k k8s/bases/apps/tests/data-product

testkube run testworkflow platform-data-product-e2e --namespace testkube --watch --tag "git-sha=$GITHUB_SHA" \
  --config "revision=$GITHUB_SHA" --config "domain=$domain" \
  --config "ksailReleases=$releases" --config "publisherReview=$publisher" \
  --download-artifacts --download-dir "$results" 2>&1 | tee "$results/console.log"

revision=$(find "$results" -name revision.txt -type f -print -quit)
report=$(find "$results" -name data-product-http.log -type f -print -quit)
test -n "$revision"
test "$(cat "$revision")" = "$GITHUB_SHA"
test -n "$report"
grep -Fx "PASS: public Harbour observations, KSail releases (enabled=$releases), and Publisher Review (enabled=$publisher)" "$report"
