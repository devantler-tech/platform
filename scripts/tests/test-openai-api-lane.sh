#!/usr/bin/env bash
# Verify that the production agent catalog renders the API credit route and its
# credential reference without binding the provider to an Agent or schedule yet.
set -euo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
catalog="${root}/k8s/providers/hetzner/infrastructure/agents"
rendered="$(mktemp)"
trap 'rm -f -- "${rendered}"' EXIT
kubectl kustomize "${catalog}" >"${rendered}"

if ! yq -N -o=json -I=0 '.' "${rendered}" | jq -se '
  def records($kind):
    [.[] | select(.kind == $kind and .metadata.namespace == "agentic-engineer"
      and .metadata.name == "openai-api")];
  (records("ModelConfig") | length == 1) and
  (records("ModelConfig")[0].spec == {
    provider: "OpenAI",
    model: "gpt-6.2-sol",
    apiKeySecret: "openai-api",
    apiKeySecretKey: "OPENAI_API_KEY",
    openAI: {apiFormat: "responses", reasoningEffort: "low", maxCompletionTokens: 256}
  }) and
  (records("ExternalSecret") | length == 1) and
  (records("ExternalSecret")[0].spec | .secretStoreRef == {kind: "ClusterSecretStore", name: "openbao"}
    and .target.name == "openai-api"
    and .data == [{secretKey: "OPENAI_API_KEY", remoteRef: {key: "apps/kagent/openai-api", property: "api-key"}}]
    and (has("dataFrom") | not)) and
  (records("Secret") | length == 0) and
  (all(.[] | select(.kind == "AgentTemplate"); .spec.modelConfig.name != "openai-api"))
' >/dev/null; then
  printf 'FAIL: production must render one unbound OpenAI API model and its exact OpenBao key reference\n' >&2
  exit 1
fi

policy="${root}/k8s/bases/infrastructure/openbao/config/job.yaml"
rules="$(sed -n '/bao policy write app-kagent-readonly/,/^[[:space:]]*POLICY$/{
  /bao policy write app-kagent-readonly/d
  /^[[:space:]]*POLICY$/d
  s/^[[:space:]]*//
  p
}' "${policy}")"
expected="$(
  cat <<'POLICY'
path "secret/data/apps/kagent/anthropic-federation" {
capabilities = ["read"]
}
path "secret/data/apps/kagent/claude-sign-in" {
capabilities = ["read"]
}
path "secret/data/apps/kagent/openai-api" {
capabilities = ["read"]
}
POLICY
)"
if [[ "${rules}" != "${expected}" ]]; then
  printf 'FAIL: the kagent OpenBao policy must grant read access to exactly the three configured records\n' >&2
  exit 1
fi
printf 'OpenAI API provider binding: PASS\n'
