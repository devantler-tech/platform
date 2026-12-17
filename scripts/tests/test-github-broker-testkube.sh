#!/usr/bin/env bash
set -euo pipefail

cd "$(dirname "${BASH_SOURCE[0]}")/../.."
workflow=.github/workflows/github-broker-smoke.yaml
suite=k8s/bases/infrastructure/tests/github-broker

if [[ $(yq -N '.jobs.smoke.steps[] | select(.uses | test("^kubeshop/setup-testkube@[a-f0-9]{40}$")) | .name' "$workflow") != 'Set up the Testkube CLI' ]]; then
  printf '%s\n' 'The GitHub Broker smoke must run through the pinned Testkube setup action' >&2
  exit 1
fi

scratch=$(mktemp -d)
trap 'rm -rf "$scratch"' EXIT
kubectl kustomize "$suite" >"$scratch/manifests.yaml"
yq -N -o=json 'select(.kind == "TestWorkflow")' "$scratch/manifests.yaml" |
  jq -es '
    length == 1 and
    (.[0] | .metadata.name == "platform-github-broker-e2e"
      and .spec.pod.serviceAccountName == "github-broker-smoke"
      and [.spec.pod.volumes[].secret.secretName] == ["github-broker-smoke-oidc"]
      and (.spec.config | keys) == ["revision"]
      and [.spec.steps[].artifacts.paths[]?] == ["revision.txt", "github-broker-smoke.log"])
  ' >/dev/null
test -z "$(yq -N 'select(.kind == "Secret" or .kind == "CronJob" or .kind == "TestTrigger") | .metadata.name' "$scratch/manifests.yaml")"
yq -N -o=json 'select(.kind == "ServiceAccount")' "$scratch/manifests.yaml" |
  jq -es 'length == 1 and (.[0] | .metadata.name == "github-broker-smoke" and .automountServiceAccountToken == false)' >/dev/null

kubectl kustomize k8s/clusters/prod >"$scratch/prod.yaml"
yq -Nr 'select(.apiVersion == "kustomize.toolkit.fluxcd.io/v1" and .kind == "Kustomization" and
  .spec.sourceRef.kind == "OCIRepository" and .spec.sourceRef.name == "flux-system") | .spec.path' \
  "$scratch/prod.yaml" >"$scratch/prod-roots"
test -s "$scratch/prod-roots"
while read -r path; do
  kubectl kustomize "k8s/$path" >"$scratch/prod-layer.yaml"
  rendered_suite=$(yq -N '
    select((.metadata.namespace == "testkube" and
      (.metadata.name == "github-broker-smoke" or .metadata.name == "platform-github-broker-e2e")) or
      (.kind == "ConfigMap" and .data."github-broker-smoke.sh" != null)) | .metadata.name
  ' "$scratch/prod-layer.yaml")
  if [[ -n "$rendered_suite" ]]; then
    printf 'The hosted broker suite unexpectedly renders in production layer %s\n' "$path" >&2
    exit 1
  fi
done <"$scratch/prod-roots"

yq -N -o=json '.' "$workflow" |
  jq -e '
    (.on | keys) == ["schedule", "workflow_dispatch"]
    and [.on.schedule[].cron] == ["17 5 * * *"]
    and .on.workflow_dispatch == null
    and (.jobs | keys) == ["smoke"]
    and .jobs.smoke.permissions == {"contents":"read","id-token":"write"}
    and .jobs.smoke.if == "github.repository == '\''devantler-tech/platform'\'' && github.ref == '\''refs/heads/main'\''"
    and ([.jobs.smoke.steps[].run? | select(. != null)] | any(contains("run-github-broker-e2e.sh")))
    and ([.jobs.smoke.steps[] | select(.run == "kind delete cluster --name platform-testkube") | .if] == ["always()"])
  ' >/dev/null

probe=k8s/bases/infrastructure/tests/github-broker/github-broker-smoke.sh
GITHUB_BROKER_SMOKE_POLICY_PATH=$(yq -Nr '
  select(.kind == "TestWorkflow") | .spec.container.env[] |
  select(.name == "GITHUB_BROKER_SMOKE_POLICY_PATH") | .value
' "$scratch/manifests.yaml")
export GITHUB_BROKER_SMOKE_POLICY_PATH
bash -n "$probe"
shellcheck "$probe" tests/testkube/run-github-broker-e2e.sh

mkdir "$scratch/bin"
cat >"$scratch/bin/curl" <<'STUB'
#!/usr/bin/env bash
set -euo pipefail

method=GET
headers=0
while (($# > 1)); do
  case "$1" in
    --output) body=$2; shift ;;
    --request) method=$2; shift ;;
    --header) headers=$((headers + 1)); shift ;;
    --connect-timeout | --max-time | --write-out) shift ;;
    --silent | --show-error) ;;
    *) exit 2 ;;
  esac
  shift
done

: >"$body"
code=200
case "$method $1" in
  'GET '*/contents/*)
    printf '%s' '{"path":".github/chainguard/github-broker-smoke.sts.yaml"}' >"$body"
    ;;
  'GET '*/installation/repositories)
    if [[ "$MOCK_MODE" == excessive-scope ]]; then
      printf '%s' '{"total_count":2,"repositories":[{"full_name":"devantler-tech/platform"}]}' >"$body"
    else
      printf '%s' '{"total_count":1,"repositories":[{"full_name":"devantler-tech/platform"}]}' >"$body"
    fi
    ;;
  'GET '*/actions/secrets/public-key) code=403 ;;
  'DELETE '*/installation/token)
    printf 'revoked\n' >>"$MOCK_RECEIPTS"
    code=204
    ;;
  'GET '*identity=github-broker-smoke-unmatched)
    printf '%s' '{"message":"unable to find trust policy for fixture"}' >"$body"
    code=404
    ;;
  'GET '*identity=github-broker-smoke)
    if ((headers == 2)); then
      code=404
    else
      case "$(<"$MOCK_RECEIPTS")" in
        revoked) code=404 ;;
        '') printf '%s' '{"token":"fixture-installation-token"}' >"$body" ;;
        *) exit 2 ;;
      esac
    fi
    ;;
  *) exit 2 ;;
esac
printf '%s' "$code"
STUB
chmod +x "$scratch/bin/curl"
printf 'fixture.header.signature\n' >"$scratch/oidc"
export MOCK_RECEIPTS="$scratch/revocations"
: >"$MOCK_RECEIPTS"
PATH="$scratch/bin:$PATH" MOCK_MODE=success bash "$probe" "$scratch/oidc" >"$scratch/pass"
for verdict in scope=policy refusal=unmatched refusal=shape; do
  grep -Fxq "GITHUB_BROKER_SMOKE=PASS $verdict" "$scratch/pass"
done
test "$(cat "$MOCK_RECEIPTS")" = revoked

: >"$MOCK_RECEIPTS"
if PATH="$scratch/bin:$PATH" MOCK_MODE=excessive-scope bash "$probe" "$scratch/oidc" >"$scratch/fail" 2>&1; then
  printf '%s\n' 'The smoke accepted a token that covers more than one repository' >&2
  exit 1
fi
grep -Fxq 'GITHUB_BROKER_SMOKE=FAIL check=repository-scope' "$scratch/fail"
test "$(cat "$MOCK_RECEIPTS")" = revoked
if grep -Fq -e fixture-installation-token -e fixture.header.signature "$scratch/pass" "$scratch/fail"; then
  printf '%s\n' 'The smoke wrote a credential to its report' >&2
  exit 1
fi
printf '%s\n' 'PASS: GitHub Broker identity, isolated Testkube custody, and one Actions trigger'
