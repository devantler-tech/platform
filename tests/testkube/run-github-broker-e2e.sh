#!/usr/bin/env bash
set -euo pipefail

[[ "$GITHUB_REPOSITORY" == devantler-tech/platform &&
  "$GITHUB_WORKFLOW_REF" == devantler-tech/platform/.github/workflows/github-broker-smoke.yaml@refs/heads/main &&
  "$RUNNER_ENVIRONMENT" == github-hosted &&
  "$KUBE_CONTEXT" == kind-platform-testkube ]]
test "$(git rev-parse --verify HEAD)" = "$GITHUB_SHA"

results="$RUNNER_TEMP/testkube-results/github-broker"
mkdir -p "$results"
bash tests/testkube/install-runner.sh "$KUBE_CONTEXT"
kube=(kubectl --kubeconfig "$KUBECONFIG" --context "$KUBE_CONTEXT" --namespace testkube --request-timeout=10s)
"${kube[@]}" label namespace testkube \
  pod-security.kubernetes.io/enforce=restricted pod-security.kubernetes.io/enforce-version=latest --overwrite
"${kube[@]}" create configmap github-broker-smoke \
  --from-file=k8s/bases/infrastructure/tests/github-broker/github-broker-smoke.sh
"${kube[@]}" apply -k k8s/bases/infrastructure/tests/github-broker

umask 077
scratch=$(mktemp -d)
secret_created=false
cleanup() {
  local status=$?
  if [[ "$secret_created" == true ]]; then
    "${kube[@]}" delete secret github-broker-smoke-oidc --ignore-not-found || status=1
  fi
  rm -rf "$scratch"
  exit "$status"
}
trap cleanup EXIT

# Request the same broker-audience identity as the native smoke. Keep both
# credentials out of Testkube configuration, parameters and collected output.
printf 'Authorization: Bearer %s\n' "$ACTIONS_ID_TOKEN_REQUEST_TOKEN" >"$scratch/request-header"
curl --silent --show-error --fail --max-time 10 --get \
  --header "@$scratch/request-header" --data-urlencode 'audience=sts.platform.devantler.tech' \
  "$ACTIONS_ID_TOKEN_REQUEST_URL" |
  jq -er '.value | strings | select(test("^[A-Za-z0-9_-]+\\.[A-Za-z0-9_-]+\\.[A-Za-z0-9_-]+$"))' >"$scratch/oidc"
secret_created=true
"${kube[@]}" create secret generic github-broker-smoke-oidc --from-file="oidc=$scratch/oidc"
rm -f "$scratch/request-header" "$scratch/oidc"

testkube run testworkflow platform-github-broker-e2e --namespace testkube --watch \
  --tag "git-sha=$GITHUB_SHA" --config "revision=$GITHUB_SHA" \
  --download-artifacts --download-dir "$results"

revision=$(find "$results" -name revision.txt -type f -print -quit)
report=$(find "$results" -name github-broker-smoke.log -type f -print -quit)
test -n "$revision"
test "$(cat "$revision")" = "$GITHUB_SHA"
test -n "$report"
for verdict in scope=policy refusal=unmatched refusal=shape; do
  grep -Fxq "GITHUB_BROKER_SMOKE=PASS $verdict" "$report"
done
