#!/usr/bin/env bash
set -euo pipefail

test "$GITHUB_REPOSITORY" = devantler-tech/platform
test "$(git rev-parse --verify HEAD)" = "$GITHUB_SHA"
deployment_digest=${DATA_PRODUCT_DEPLOY_DIGEST:-}
[[ -z "$deployment_digest" || "$deployment_digest" =~ ^sha256:[0-9a-f]{64}$ ]]
declaration=k8s/bases/apps/data-product-controller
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

# A later deployment can publish while this separate runner is being prepared
# or while it is probing. Preserve both observations with the execution.
check_current_deployment() {
  [[ -n "$deployment_digest" ]] || return 0
  local current_digest
  current_digest=$(timeout --kill-after=5s 20s docker buildx imagetools inspect \
    ghcr.io/devantler-tech/platform/manifests:latest --format '{{.Manifest.Digest}}')
  [[ "$current_digest" =~ ^sha256:[0-9a-f]{64}$ ]]
  printf '%s: expected %s, published %s\n' "$1" "$deployment_digest" "$current_digest" >>"$results/deployment.txt"
  if [[ "$current_digest" != "$deployment_digest" ]]; then
    printf 'A newer production publication superseded this end-to-end run (%s).\n' "$1" |
      tee -a "$results/deployment.txt" >>"${GITHUB_STEP_SUMMARY:-/dev/null}"
    echo "::notice title=Testkube result superseded::The verified deployment was no longer current $1."
    exit 0
  fi
}

bash tests/testkube/install-runner.sh "$KUBE_CONTEXT" 2>&1 | tee "$results/runner.log"
kubectl --kubeconfig "$KUBECONFIG" --context "$KUBE_CONTEXT" --namespace testkube \
  apply -k k8s/clusters/prod/tests

check_current_deployment before-testing
result=0
testkube run testworkflow platform-data-product-e2e --namespace testkube --watch --tag "git-sha=$GITHUB_SHA" \
  --config "revision=$GITHUB_SHA" --config "domain=$domain" \
  --config "ksailReleases=$releases" --config "publisherReview=$publisher" \
  --download-artifacts --download-dir "$results" 2>&1 | tee "$results/console.log" || result=$?
check_current_deployment after-testing
((result == 0)) || exit "$result"

revision=$(find "$results" -name revision.txt -type f -print -quit)
report=$(find "$results" -name data-product-http.log -type f -print -quit)
test -n "$revision"
test "$(cat "$revision")" = "$GITHUB_SHA"
test -n "$report"
grep -Fx "PASS: public Harbour observations, KSail releases (enabled=$releases), and Publisher Review (enabled=$publisher)" "$report"
